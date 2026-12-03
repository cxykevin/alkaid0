package build

import (
	"testing"

	cfgStruct "github.com/cxykevin/alkaid0/config/structs"
)

// TestOpencodeSessionID 验证 OpenCode Go 会话标识：开关关闭时不发送，
// 开启后按会话稳定、不同会话不同，且与模型其它字段无关。
func TestOpencodeSessionID(t *testing.T) {
	enabled := cfgStruct.ModelConfig{ProviderSpecificConfig: cfgStruct.ProviderSpecificConfig{
		EnableOpencodeSession: true,
	}}

	if got := OpencodeSessionID(cfgStruct.ModelConfig{}, 42); got != "" {
		t.Fatalf("disabled session id = %q, want empty", got)
	}
	if got := OpencodeSessionID(enabled, 42); got != "alkaid0-chat-42" {
		t.Fatalf("session id = %q, want alkaid0-chat-42", got)
	}
	if again := OpencodeSessionID(enabled, 42); again != "alkaid0-chat-42" {
		t.Fatalf("session id not stable: %q", again)
	}
	if other := OpencodeSessionID(enabled, 43); other == "alkaid0-chat-42" {
		t.Fatalf("different chats must get different session ids, got %q", other)
	}
	if got := OpencodeSessionID(enabled, 42); got == "" {
		t.Fatal("enabled session id must not be empty")
	}
}
