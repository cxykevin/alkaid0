package agents

import (
	"testing"

	"github.com/cxykevin/alkaid0/storage/structs"
)

// TestResetToMainAgent 续接被中断的 goal 回合时把会话切回主 agent：
// 清运行时激活状态、丢掉残留的打回标记，并落库清空 now_agent（否则重启后仍是子代理）。
func TestResetToMainAgent(t *testing.T) {
	db := setupTestDB(t)
	session := setupTestSession(t, db)
	if err := AddAgent(session, "slave-1", "tag-coder", "sub"); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	// 模拟崩溃现场：now_agent 已落库、运行时字段还指向子代理。
	if err := db.Model(&structs.Chats{}).Where("id = ?", session.ID).
		Update("now_agent", "slave-1").Error; err != nil {
		t.Fatalf("seed now_agent: %v", err)
	}
	session.NowAgent = "slave-1"
	session.CurrentAgentID = "slave-1"
	session.CurrentActivatePath = "sub"
	session.TemporyDataOfSession = map[string]any{structs.TempKeyGoalCheckRejected: "stale"}

	if err := ResetToMainAgent(session); err != nil {
		t.Fatalf("ResetToMainAgent: %v", err)
	}
	if session.NowAgent != "" || session.CurrentAgentID != "" || session.CurrentActivatePath != "" {
		t.Fatalf("runtime state not cleared: now=%q agent=%q path=%q",
			session.NowAgent, session.CurrentAgentID, session.CurrentActivatePath)
	}
	if _, ok := session.TemporyDataOfSession[structs.TempKeyGoalCheckRejected]; ok {
		t.Fatal("stale goal-check rejection marker must be dropped")
	}
	var persisted string
	if err := db.Model(&structs.Chats{}).Where("id = ?", session.ID).
		Pluck("now_agent", &persisted).Error; err != nil {
		t.Fatalf("query now_agent: %v", err)
	}
	if persisted != "" {
		t.Fatalf("persisted now_agent = %q, want empty", persisted)
	}
}

// TestDeactivateInternalAgentSkipsDeactivationPath 内部校验代理（goal-check）被 ESC /
// 新用户输入打断时只清状态：不写"用户停用了子代理"的回传消息，也不触发总结请求。
func TestDeactivateInternalAgentSkipsDeactivationPath(t *testing.T) {
	db := setupTestDB(t)
	session := setupTestSession(t, db)
	session.NowAgent = GoalCheckInstanceID
	session.CurrentAgentID = GoalCheckInstanceID
	session.TemporyDataOfSession = map[string]any{structs.TempKeyGoalCheckRejected: "stale"}

	if err := DeactivateAgent(session, "<| user stopped subagent |>"); err != nil {
		t.Fatalf("DeactivateAgent: %v", err)
	}
	if session.NowAgent != "" || session.CurrentAgentID != "" {
		t.Fatalf("internal agent not cleared: now=%q agent=%q", session.NowAgent, session.CurrentAgentID)
	}
	var count int64
	if err := db.Model(&structs.Messages{}).
		Where("chat_id = ? AND delta = ?", session.ID, "<| user stopped subagent |>").
		Count(&count).Error; err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if count != 0 {
		t.Fatalf("internal agent deactivation must not write a subagent hand-off message, got %d", count)
	}
}
