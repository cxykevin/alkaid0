package request

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/cxykevin/alkaid0/config"
	cfgStruct "github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/provider/request/structs"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	u "github.com/cxykevin/alkaid0/utils"
)

// TestSimpleOpenAIRequestOpencodeSessionHeader 验证请求选项只在显式给出会话标识时
// 才写入 x-opencode-session 头；不带选项的既有调用不发送该头。
func TestSimpleOpenAIRequestOpencodeSessionHeader(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get(OpencodeSessionHeader))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		sseChunk(w, structs.ChatCompletionResponse{
			ID: "chatcmpl-opencode", Model: "opencode-test",
			Choices: []structs.Choice{{Index: 0, Delta: structs.Message{Role: structs.RoleAssistant, Content: "hi"}}},
		})
		fmt.Fprintf(w, "data: %s\n\n", SSEDoneMarker)
	}))
	defer srv.Close()

	body := structs.ChatCompletionRequest{
		Messages: []structs.Message{{Role: structs.RoleUser, Content: "hi"}},
	}
	noop := func(structs.ChatCompletionResponse) error { return nil }

	if err := SimpleOpenAIRequest(context.Background(), srv.URL, "k", "m", body, nil, noop,
		RequestOptions{OpencodeSession: "alkaid0-chat-7"}); err != nil {
		t.Fatalf("request with session option: %v", err)
	}
	if err := SimpleOpenAIRequest(context.Background(), srv.URL, "k", "m", body, nil, noop); err != nil {
		t.Fatalf("request without options: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("requests received = %d, want 2", len(got))
	}
	if got[0] != "alkaid0-chat-7" {
		t.Fatalf("session header = %q, want alkaid0-chat-7", got[0])
	}
	if got[1] != "" {
		t.Fatalf("session header without option = %q, want empty", got[1])
	}
}

// TestSendRequestSendsOpencodeSessionHeader 验证模型级 EnableOpencodeSession 开关
// 在主对话请求链路上真正落成 x-opencode-session 头（值来自会话 ID）。
func TestSendRequestSendsOpencodeSessionHeader(t *testing.T) {
	headers := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case headers <- r.Header.Get(OpencodeSessionHeader):
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		sseChunk(w, structs.ChatCompletionResponse{
			ID: "chatcmpl-opencode", Model: "opencode-test",
			Choices: []structs.Choice{{Index: 0, Delta: structs.Message{Role: structs.RoleAssistant, Content: "hi"}}},
		})
		fmt.Fprintf(w, "data: %s\n\n", SSEDoneMarker)
	}))
	defer srv.Close()

	restore := config.GlobalConfigSwap(cfgStruct.Config{
		Model: cfgStruct.ModelsConfig{
			DefaultModelID: 1,
			Models: map[int32]cfgStruct.ModelConfig{
				1: {
					ModelName:   "opencode-test",
					ModelID:     "opencode-test",
					ProviderURL: srv.URL,
					ProviderKey: "mock-key",
					ProviderSpecificConfig: cfgStruct.ProviderSpecificConfig{
						EnableOpencodeSession: true,
					},
				},
			},
		},
		Agent: cfgStruct.AgentsConfig{GlobalPrompt: "You are a helpful assistant"},
	})
	defer restore()

	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	chat := storageStructs.Chats{ID: 9110, LastModelID: 1}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("create chat: %v", err)
	}
	if err := db.Create(&storageStructs.Messages{ChatID: chat.ID, Type: storageStructs.MessagesRoleUser, Delta: "hi"}).Error; err != nil {
		t.Fatalf("create user msg: %v", err)
	}

	session := &storageStructs.Chats{
		ID:             chat.ID,
		DB:             db,
		LastModelID:    1,
		CurrentAgentID: "",
		EnableScopes:   make(map[string]bool),
	}
	if _, err := SendRequest(context.Background(), session, noopCallback); err != nil {
		t.Fatalf("SendRequest: %v", err)
	}

	select {
	case header := <-headers:
		if header != "alkaid0-chat-9110" {
			t.Fatalf("session header = %q, want alkaid0-chat-9110", header)
		}
	default:
		t.Fatal("upstream did not receive a request")
	}
}
