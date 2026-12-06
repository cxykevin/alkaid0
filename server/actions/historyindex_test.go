package actions

import (
	"strings"
	"testing"

	"github.com/cxykevin/alkaid0/storage/structs"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupHistoryTurnDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&structs.Chats{}, &structs.Messages{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func addHistoryTestMessage(t *testing.T, db *gorm.DB, chatID uint32, role structs.MessagesRole, delta, thinking string, toolJSON string) uint64 {
	t.Helper()
	msg := structs.Messages{
		ChatID:                chatID,
		Type:                  role,
		Delta:                 delta,
		ThinkingDelta:         thinking,
		ToolCallingJSONString: toolJSON,
		Time:                  uint64(len(delta) + 1),
	}
	if err := db.Create(&msg).Error; err != nil {
		t.Fatalf("create message: %v", err)
	}
	return msg.ID
}

func TestCollectHistoryTurnsKeepsOnlyFinalAssistant(t *testing.T) {
	db := setupHistoryTurnDB(t)
	const chatID = 7

	user1 := addHistoryTestMessage(t, db, chatID, structs.MessagesRoleUser, "question one", "", "")
	addHistoryTestMessage(t, db, chatID, structs.MessagesRoleAgent, "intermediate", "thinking must be dropped", `[{"name":"run"}]`)
	final1 := addHistoryTestMessage(t, db, chatID, structs.MessagesRoleAgent, "final answer one", "more thinking", "")
	addHistoryTestMessage(t, db, chatID, structs.MessagesRoleTool, `[{"name":"run","return":"ok"}]`, "", "")

	user2 := addHistoryTestMessage(t, db, chatID, structs.MessagesRoleUser, "question two", "", "")
	final2 := addHistoryTestMessage(t, db, chatID, structs.MessagesRoleAgent, "final answer two", "", "")

	// 半轮：只有用户消息，没有 assistant 回复。
	addHistoryTestMessage(t, db, chatID, structs.MessagesRoleUser, "unanswered question", "", "")

	turns, err := collectHistoryTurns(db, chatID, 0)
	if err != nil {
		t.Fatalf("collectHistoryTurns: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("半轮不应入库，got %d turns: %+v", len(turns), turns)
	}

	if turns[0].UserMsgID != user1 || turns[0].AgentMsgID != final1 {
		t.Fatalf("第一轮应取 user=%d/最后 assistant=%d: %+v", user1, final1, turns[0])
	}
	if !strings.Contains(turns[0].Content, "question one") || !strings.Contains(turns[0].Content, "final answer one") {
		t.Fatalf("内容应包含用户输入与最后 assistant: %q", turns[0].Content)
	}
	if strings.Contains(turns[0].Content, "intermediate") || strings.Contains(turns[0].Content, "thinking") {
		t.Fatalf("中间 assistant / thinking 必须被裁掉: %q", turns[0].Content)
	}

	if turns[1].UserMsgID != user2 || turns[1].AgentMsgID != final2 {
		t.Fatalf("第二轮取错: %+v", turns[1])
	}

	// limit 只保留最近 N 轮
	turns, err = collectHistoryTurns(db, chatID, 1)
	if err != nil {
		t.Fatalf("collectHistoryTurns limit: %v", err)
	}
	if len(turns) != 1 || turns[0].UserMsgID != user2 {
		t.Fatalf("limit=1 应只保留最后一轮: %+v", turns)
	}
}

func TestCollectHistoryTurnsIgnoresOtherChats(t *testing.T) {
	db := setupHistoryTurnDB(t)

	addHistoryTestMessage(t, db, 1, structs.MessagesRoleUser, "chat one", "", "")
	addHistoryTestMessage(t, db, 1, structs.MessagesRoleAgent, "answer one", "", "")
	addHistoryTestMessage(t, db, 2, structs.MessagesRoleUser, "chat two", "", "")
	addHistoryTestMessage(t, db, 2, structs.MessagesRoleAgent, "answer two", "", "")

	turns, err := collectHistoryTurns(db, 1, 0)
	if err != nil {
		t.Fatalf("collectHistoryTurns: %v", err)
	}
	if len(turns) != 1 || !strings.Contains(turns[0].Content, "chat one") {
		t.Fatalf("只应取指定会话的轮次: %+v", turns)
	}
}
