package request

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cxykevin/alkaid0/config"
	cfgStruct "github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/library/chancall"
	"github.com/cxykevin/alkaid0/provider/request/agents/actions"
	"github.com/cxykevin/alkaid0/provider/request/structs"
	"github.com/cxykevin/alkaid0/stats"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/ui/state"
	u "github.com/cxykevin/alkaid0/utils"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

var (
	testConsumerOnce sync.Once
)

// initAgentsConsumer 初始化 agents 消费者（用于测试）
func initAgentsConsumer() {
	testConsumerOnce.Do(func() {
		// 注册一个简单的 agents 消费者用于测试
		actions.Call = chancall.Register(actions.ConsumerName, func(obj any) (any, error) {
			// 只处理 Deactivate 操作以支持测试
			if deactivate, ok := obj.(actions.Deactivate); ok {
				session := deactivate.Session
				session.CurrentActivatePath = ""
				session.CurrentAgentID = ""
				session.CurrentAgentConfig = cfgStruct.AgentConfig{}
				return nil, nil
			}
			// 将其他操作的处理留空（测试中不需要）
			return nil, nil
		})
	})
}

// setupTestDB 设置测试数据库
func setupTestDB(t *testing.T) *gorm.DB {
	// 初始化 agents 消费者
	initAgentsConsumer()

	// 隔离全局 token 用量统计，避免测试向真实配置目录写入 usage.json
	stats.ResetForTest()
	stats.SetFilePath(filepath.Join(t.TempDir(), "usage.json"))

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}

	// 迁移所有需要的表（StreamChunk 是流式响应的崩溃恢复日志，SendRequest 会写它）
	if err := db.AutoMigrate(
		&storageStructs.Chats{},
		&storageStructs.Messages{},
		&storageStructs.SubAgents{},
		&storageStructs.Traces{},
		&storageStructs.ReferFiles{},
		&storageStructs.StreamChunk{},
	); err != nil {
		t.Fatalf("Failed to migrate: %v", err)
	}

	return db
}

// TestUserAddMsg_Basic 测试基本的消息添加
func TestUserAddMsg_Basic(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建一个聊天会话
	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 设置会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "",
	}

	// 添加消息
	err := UserAddMsg(session, "Hello, world!", nil)
	if err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}

	// 验证消息已添加
	var messages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Find(&messages)

	if len(messages) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(messages))
	}

	if messages[0].Delta != "Hello, world!" {
		t.Errorf("Expected message 'Hello, world!', got '%s'", messages[0].Delta)
	}

	if messages[0].Type != storageStructs.MessagesRoleUser {
		t.Errorf("Expected message type User, got %d", messages[0].Type)
	}
}

// TestUserAddMsgWithID_ReturnsID 验证 UserAddMsgWithID 返回持久化消息的 DB ID
func TestUserAddMsgWithID_ReturnsID(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	chat := storageStructs.Chats{ID: 1, LastModelID: 1}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	session := &storageStructs.Chats{ID: 1, DB: db, CurrentAgentID: ""}

	msgID, err := UserAddMsgWithID(session, "Hello v2", nil)
	if err != nil {
		t.Fatalf("UserAddMsgWithID failed: %v", err)
	}
	if msgID == 0 {
		t.Fatal("UserAddMsgWithID 应返回非 0 的消息 ID")
	}

	var msg storageStructs.Messages
	if err := db.First(&msg, msgID).Error; err != nil {
		t.Fatalf("无法按返回 ID 查询消息: %v", err)
	}
	if msg.ID != msgID {
		t.Errorf("DB 消息 ID 不匹配: got %d, want %d", msg.ID, msgID)
	}
	if msg.Delta != "Hello v2" {
		t.Errorf("消息内容不匹配: got %q", msg.Delta)
	}

	// UserAddMsg 包装应同样落库且无重复
	if err := UserAddMsg(session, "second", nil); err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}
	var count int64
	db.Model(&storageStructs.Messages{}).Where("chat_id = ?", 1).Count(&count)
	if count != 2 {
		t.Errorf("应有 2 条消息，got %d", count)
	}
}

// TestUserAddMsgWithIDRawSkipsPreprocess 验证 Raw 变体跳过提示词预处理：
// 含代码块的消息原文入库、不产生分类段与临时对象；
// 对照组（UserAddMsgWithID，预处理开启）会被分类器改写，证明用例环境真实生效。
func TestUserAddMsgWithIDRawSkipsPreprocess(t *testing.T) {
	// 固定配置：零值配置中 DisablePromptPreprocess=false（预处理开启）
	restoreCfg := config.GlobalConfigSwap(cfgStruct.Config{})
	t.Cleanup(restoreCfg)

	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()
	if err := db.AutoMigrate(&storageStructs.ClassifySegment{}); err != nil {
		t.Fatalf("migrate ClassifySegment: %v", err)
	}

	chat := storageStructs.Chats{ID: 1, LastModelID: 1}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}
	session := &storageStructs.Chats{ID: 1, DB: db, CurrentAgentID: ""}

	msg := "请解释这段代码：\n```go\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n```"

	// 对照组：默认路径经分类器转换——代码段保留并追加 [path:@temp/prompt/code-*]
	normalID, err := UserAddMsgWithID(session, msg, nil)
	if err != nil {
		t.Fatalf("UserAddMsgWithID failed: %v", err)
	}
	var normal storageStructs.Messages
	if err := db.First(&normal, normalID).Error; err != nil {
		t.Fatalf("query control message: %v", err)
	}
	if normal.Delta == msg || !strings.Contains(normal.Delta, "[path:@temp/prompt/code-") {
		t.Fatalf("对照组：预处理未生效（后续断言将失去意义），delta=%q", normal.Delta)
	}
	var normalSegCount int64
	db.Model(&storageStructs.ClassifySegment{}).Where("message_id = ?", normalID).Count(&normalSegCount)
	if normalSegCount == 0 {
		t.Fatal("对照组：分类器应写入分类段")
	}
	var refCountAfterControl int64
	db.Model(&storageStructs.ReferFiles{}).Where("chat_id = ?", session.ID).Count(&refCountAfterControl)
	if refCountAfterControl == 0 {
		t.Fatal("对照组：分类器应写入临时对象（ReferFiles）")
	}

	// Raw 路径：原文入库、无分类段、不写临时对象
	rawID, err := UserAddMsgWithIDRaw(session, msg, nil)
	if err != nil {
		t.Fatalf("UserAddMsgWithIDRaw failed: %v", err)
	}
	var raw storageStructs.Messages
	if err := db.First(&raw, rawID).Error; err != nil {
		t.Fatalf("query raw message: %v", err)
	}
	if raw.Delta != msg {
		t.Errorf("Raw 应原样入库:\ngot  %q\nwant %q", raw.Delta, msg)
	}
	var rawSegCount int64
	db.Model(&storageStructs.ClassifySegment{}).Where("message_id = ?", rawID).Count(&rawSegCount)
	if rawSegCount != 0 {
		t.Errorf("Raw 不应写入分类段, got %d", rawSegCount)
	}
	var refCountAfterRaw int64
	db.Model(&storageStructs.ReferFiles{}).Where("chat_id = ?", session.ID).Count(&refCountAfterRaw)
	if refCountAfterRaw != refCountAfterControl {
		t.Errorf("Raw 不应写入临时对象: control=%d raw=%d", refCountAfterControl, refCountAfterRaw)
	}
}

// TestUserAddMsg_WithRefers 测试带引用的消息添加
// 注意：由于 GORM 的 gob 序列化问题，这个测试被简化
func TestUserAddMsg_WithRefers(t *testing.T) {
	// t.Skip("Skipping test due to GORM gob serialization issues with MessagesReferList")

	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建一个聊天会话
	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 设置会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "",
	}

	// 创建引用列表
	refers := &storageStructs.MessagesReferList{
		{
			FilePath:     "/test/file.go",
			FileType:     storageStructs.MessagesReferTypeFile,
			FileFromLine: 10,
			FileToLine:   20,
			Origin:       []byte("test content"),
		},
	}

	// 添加消息
	err := UserAddMsg(session, "Check this file", refers)
	if err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}

	// 验证消息已添加
	var messages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Find(&messages)

	if len(messages) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(messages))
	}

	if messages[0].Delta != "Check this file" {
		t.Errorf("Expected message 'Check this file', got '%s'", messages[0].Delta)
	}

	if len(messages[0].Refers) != 1 {
		t.Errorf("Expected 1 refer, got %d", len(messages[0].Refers))
	}

	if messages[0].Refers[0].FilePath != "/test/file.go" {
		t.Errorf("Expected file path '/test/file.go', got '%s'", messages[0].Refers[0].FilePath)
	}
}

// TestUserAddMsg_NilRefers 测试 nil 引用
func TestUserAddMsg_NilRefers(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建一个聊天会话
	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 设置会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "",
	}

	// 添加消息，传入 nil refers
	err := UserAddMsg(session, "Message without refers", nil)
	if err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}

	// 验证消息已添加
	var messages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Find(&messages)

	if len(messages) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(messages))
	}

	if len(messages[0].Refers) != 0 {
		t.Errorf("Expected 0 refers, got %d", len(messages[0].Refers))
	}
}

// TestUserAddMsg_MultipleMessages 测试添加多条消息
func TestUserAddMsg_MultipleMessages(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建一个聊天会话
	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 设置会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "",
	}

	// 添加多条消息
	messages := []string{"First message", "Second message", "Third message"}
	for _, msg := range messages {
		err := UserAddMsg(session, msg, nil)
		if err != nil {
			t.Fatalf("UserAddMsg failed: %v", err)
		}
	}

	// 验证所有消息已添加
	var dbMessages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Order("id ASC").Find(&dbMessages)

	if len(dbMessages) != 3 {
		t.Fatalf("Expected 3 messages, got %d", len(dbMessages))
	}

	for i, msg := range messages {
		if dbMessages[i].Delta != msg {
			t.Errorf("Message %d: expected '%s', got '%s'", i, msg, dbMessages[i].Delta)
		}
	}
}

// TestUserAddMsg_EmptyMessage 测试空消息
func TestUserAddMsg_EmptyMessage(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建一个聊天会话
	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 设置会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "",
	}

	// 添加空消息
	err := UserAddMsg(session, "", nil)
	if err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}

	// 验证消息已添加
	var messages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Find(&messages)

	if len(messages) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(messages))
	}

	if messages[0].Delta != "" {
		t.Errorf("Expected empty message, got '%s'", messages[0].Delta)
	}
}

// TestUserAddMsg_InvalidChatID 测试无效的聊天ID
func TestUserAddMsg_InvalidChatID(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 不创建聊天会话，直接使用不存在的ID
	session := &storageStructs.Chats{
		ID:             999, // 不存在的ID
		DB:             db,
		CurrentAgentID: "",
	}

	// 尝试添加消息（由于外键约束，这应该会失败）
	// 但是 GORM 默认不强制外键约束在 SQLite 中
	// 所以这个测试可能会成功，取决于数据库配置
	err := UserAddMsg(session, "Test message", nil)

	// SQLite 默认不强制外键，所以这可能不会失败
	// 我们只是验证函数能够处理这种情况
	if err != nil {
		t.Logf("Expected behavior: error when chat doesn't exist: %v", err)
	}
}

// TestUserAddMsg_WithCurrentAgent 测试当有当前代理时的行为
func TestUserAddMsg_WithCurrentAgent(t *testing.T) {

	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建一个聊天会话
	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 创建一个子代理
	subAgent := storageStructs.SubAgents{
		ID:       "test-agent",
		AgentID:  "test-agent-id",
		BindPath: "/test/path",
		Deleted:  false,
	}
	if err := db.Create(&subAgent).Error; err != nil {
		t.Fatalf("Failed to create sub agent: %v", err)
	}

	// 设置会话，带有当前代理
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "test-agent",
		CurrentAgentConfig: cfgStruct.AgentConfig{
			AgentName: "Test Agent",
		},
	}

	// DeactivateAgent 将通过 chancall 调用
	err := UserAddMsg(session, "Message with agent", nil)

	if err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}

	// 验证消息已添加
	var messages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Find(&messages)

	if len(messages) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(messages))
	}
}

// TestCanAutoApprove 测试自动审批和拒绝逻辑
func TestCanAutoApprove(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 设置基础环境
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "test-agent",
		NowAgent:       "test-agent",
		CurrentAgentConfig: cfgStruct.AgentConfig{
			AutoApprove: "ToolCall.Name == \"approve_me\"",
			AutoReject:  "ToolCall.Name == \"reject_me\"",
		},
	}
	msg := &storageStructs.Messages{}

	// 1. 测试拒绝规则触发
	callsReject := []ToolCall{
		{Name: "reject_me", ID: "1"},
	}
	approved, reason, err := CanAutoApprove(session, callsReject, msg)
	if err != nil {
		t.Fatalf("CanAutoApprove failed: %v", err)
	}
	if approved {
		t.Error("Expected rejected for 'reject_me', but got approved")
	}
	_ = reason

	// 2. 测试审批规则触发
	callsApprove := []ToolCall{
		{Name: "approve_me", ID: "2"},
	}
	approved, reason, err = CanAutoApprove(session, callsApprove, msg)
	if err != nil {
		t.Fatalf("CanAutoApprove failed: %v", err)
	}
	if !approved {
		t.Error("Expected approved for 'approve_me', but got rejected")
	}

	// 3. 测试混合调用（一个审批，一个拒绝）-> 应该拒绝
	callsMixed := []ToolCall{
		{Name: "approve_me", ID: "3"},
		{Name: "reject_me", ID: "4"},
	}
	approved, reason, err = CanAutoApprove(session, callsMixed, msg)
	if err != nil {
		t.Fatalf("CanAutoApprove failed: %v", err)
	}
	if approved {
		t.Error("Expected rejected for mixed calls containing 'reject_me', but got approved")
	}

	// 4. 测试未命中任何规则 -> 应该拒绝
	callsNone := []ToolCall{
		{Name: "unknown_tool", ID: "5"},
	}
	approved, reason, err = CanAutoApprove(session, callsNone, msg)
	if err != nil {
		t.Fatalf("CanAutoApprove failed: %v", err)
	}
	if approved {
		t.Error("Expected rejected for unknown tool, but got approved")
	}

	// 5. 测试参数检查 (hasParam, param)
	session.CurrentAgentConfig.AutoApprove = "hasParam(ToolCall, \"safe\") && param(ToolCall, \"safe\") == true"
	safeVal := any(true)
	callsParam := []ToolCall{
		{
			Name: "any_tool",
			ID:   "6",
			Parameters: map[string]*any{
				"safe": &safeVal,
			},
		},
	}
	approved, reason, err = CanAutoApprove(session, callsParam, msg)
	if err != nil {
		t.Fatalf("CanAutoApprove failed with params: %v", err)
	}
	if !approved {
		t.Error("Expected approved for tool with safe=true parameter")
	}
}

// TestStringDefault 测试 stringDefault 辅助函数
func TestStringDefault(t *testing.T) {
	// 测试 nil 指针
	if result := stringDefault(nil); result != "" {
		t.Errorf("Expected empty string for nil, got '%s'", result)
	}

	// 测试非 nil 指针
	str := "test string"
	if result := stringDefault(&str); result != "test string" {
		t.Errorf("Expected 'test string', got '%s'", result)
	}

	// 测试空字符串指针
	emptyStr := ""
	if result := stringDefault(&emptyStr); result != "" {
		t.Errorf("Expected empty string, got '%s'", result)
	}
}

// TestSendRequest_ModelNotFound 测试模型不存在的情况
func TestSendRequest_ModelNotFound(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 创建聊天会话
	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 999, // 不存在的模型ID
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 设置会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		LastModelID:    999,
		CurrentAgentID: "",
	}

	// 尝试发送请求
	_, err := SendRequest(context.Background(), session, func(delta, thinking string, _ uint64, _ structs.Usage, _ *string) error {
		return nil
	})

	// 应该返回 "model not found" 错误
	if err == nil {
		t.Fatal("Expected error for non-existent model, got nil")
	}

	if err.Error() != "model not found" {
		t.Errorf("Expected 'model not found' error, got: %v", err)
	}
}

// TestEvaluateApprovalRules_AgentLevel 测试 agent 级别规则
func TestEvaluateApprovalRules_AgentLevel(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "test-agent",
		NowAgent:       "test-agent",
		CurrentAgentConfig: cfgStruct.AgentConfig{
			AutoApprove: "ToolCall.Name == \"approve_me\"",
			AutoReject:  "ToolCall.Name == \"reject_me\"",
		},
	}

	// 1. 拒绝规则触发
	result, _ := EvaluateApprovalRules(session, []ToolCall{{Name: "reject_me", ID: "1"}})
	if result.Decision != DecisionRejected {
		t.Errorf("Expected DecisionRejected, got %v", result.Decision)
	}
	if result.Reason == "" {
		t.Error("Expected non-empty reason for reject")
	}

	// 2. 审批规则触发
	result, _ = EvaluateApprovalRules(session, []ToolCall{{Name: "approve_me", ID: "2"}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved, got %v", result.Decision)
	}

	// 3. 混合调用 — 拒绝优先
	result, _ = EvaluateApprovalRules(session, []ToolCall{
		{Name: "approve_me", ID: "3"},
		{Name: "reject_me", ID: "4"},
	})
	if result.Decision != DecisionRejected {
		t.Errorf("Expected DecisionRejected for mixed calls, got %v", result.Decision)
	}

	// 4. 无规则命中
	result, _ = EvaluateApprovalRules(session, []ToolCall{{Name: "unknown_tool", ID: "5"}})
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual for unknown tool, got %v", result.Decision)
	}
}

// TestEvaluateApprovalRules_EmptyConfig 测试零值配置（无 AutoApprove/AutoReject）
func TestEvaluateApprovalRules_EmptyConfig(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &storageStructs.Chats{
		ID:                 1,
		DB:                 db,
		CurrentAgentConfig: cfgStruct.AgentConfig{}, // 零值
	}

	// 无任何规则 → DecisionManual
	result, _ := EvaluateApprovalRules(session, []ToolCall{{Name: "edit", ID: "1"}})
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual with empty config, got %v", result.Decision)
	}
}

// TestEvaluateApprovalRules_GlobalDefaults 测试全局默认值生效
func TestEvaluateApprovalRules_GlobalDefaults(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 保存原始配置
	oldCfg := config.GlobalConfig.Agent.DefaultAutoApprove
	oldReject := config.GlobalConfig.Agent.DefaultAutoReject
	oldIgnore := config.GlobalConfig.Agent.IgnoreDefaultRules
	defer func() {
		config.GlobalConfig.Agent.DefaultAutoApprove = oldCfg
		config.GlobalConfig.Agent.DefaultAutoReject = oldReject
		config.GlobalConfig.Agent.IgnoreDefaultRules = oldIgnore
	}()

	config.GlobalConfig.Agent.DefaultAutoApprove = "true"
	config.GlobalConfig.Agent.DefaultAutoReject = ""
	config.GlobalConfig.Agent.IgnoreDefaultRules = true

	session := &storageStructs.Chats{
		ID:                 1,
		DB:                 db,
		CurrentAgentConfig: cfgStruct.AgentConfig{}, // 零值，应回退到全局默认
	}

	// 全局 AutoApprove="true" → 所有工具应自动批准
	result, _ := EvaluateApprovalRules(session, []ToolCall{{Name: "any_tool", ID: "1"}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved with DefaultAutoApprove=true, got %v", result.Decision)
	}
}

// TestEvaluateApprovalRules_RejectPriority 测试拒绝优先于审批
func TestEvaluateApprovalRules_RejectPriority(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "test-agent",
		NowAgent:       "test-agent",
		CurrentAgentConfig: cfgStruct.AgentConfig{
			AutoApprove: "true", // 全部批准
			AutoReject:  "true", // 全部拒绝（应优先）
		},
	}

	// 拒绝规则应优先于审批规则
	result, _ := EvaluateApprovalRules(session, []ToolCall{{Name: "conflict_tool", ID: "1"}})
	if result.Decision != DecisionRejected {
		t.Errorf("Expected DecisionRejected (reject priority), got %v", result.Decision)
	}
}

// TestEvaluateApprovalRules_BuiltinRules 测试内置规则
func TestEvaluateApprovalRules_BuiltinRules(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	// 保存并设置配置：使用内置规则
	oldIgnore := config.GlobalConfig.Agent.IgnoreDefaultRules
	oldApprove := config.GlobalConfig.Agent.DefaultAutoApprove
	oldReject := config.GlobalConfig.Agent.DefaultAutoReject
	defer func() {
		config.GlobalConfig.Agent.IgnoreDefaultRules = oldIgnore
		config.GlobalConfig.Agent.DefaultAutoApprove = oldApprove
		config.GlobalConfig.Agent.DefaultAutoReject = oldReject
	}()

	config.GlobalConfig.Agent.IgnoreDefaultRules = false // 启用内置规则
	config.GlobalConfig.Agent.DefaultAutoApprove = ""
	config.GlobalConfig.Agent.DefaultAutoReject = ""

	session := &storageStructs.Chats{
		ID:                 1,
		DB:                 db,
		CurrentAgentConfig: cfgStruct.AgentConfig{},
	}

	// 内置 approve 规则应批准 scope 工具
	result, _ := EvaluateApprovalRules(session, []ToolCall{{Name: "scope", ID: "1"}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved for scope (builtin rule), got %v", result.Decision)
	}

	// 内置 approve 规则应批准 agent 工具
	result, _ = EvaluateApprovalRules(session, []ToolCall{{Name: "agent", ID: "2"}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved for agent (builtin rule), got %v", result.Decision)
	}

	// 内置 approve 规则应批准 read 工具
	result, _ = EvaluateApprovalRules(session, []ToolCall{{Name: "read", ID: "3"}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved for read (builtin rule), got %v", result.Decision)
	}

	// 内置 approve 规则应批准 edit @task（虚拟任务对象）
	taskPath := any("@task")
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "edit", ID: "4",
		Parameters: map[string]*any{"path": &taskPath},
	}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved for edit @task (builtin rule), got %v", result.Decision)
	}

	// 内置 approve 规则应批准 edit @memory / @memory/global（虚拟 memory 对象）
	for i, memPath := range []string{"@memory", "@memory/global"} {
		mp := any(memPath)
		result, _ = EvaluateApprovalRules(session, []ToolCall{{
			Name: "edit", ID: fmt.Sprintf("mem_%d", i),
			Parameters: map[string]*any{"path": &mp},
		}})
		if result.Decision != DecisionApproved {
			t.Errorf("Expected DecisionApproved for edit %s (builtin rule), got %v", memPath, result.Decision)
		}
	}

	// 内置 approve 规则不应批准普通文件编辑
	normalPath := any("main.go")
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "edit", ID: "5",
		Parameters: map[string]*any{"path": &normalPath},
	}})
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual for normal file edit, got %v", result.Decision)
	}

	// 内置 approve 规则应批准 fetch GET（只自动批准 GET）
	getMethod := any("GET")
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "fetch", ID: "6",
		Parameters: map[string]*any{"method": &getMethod},
	}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved for fetch GET (builtin rule), got %v", result.Decision)
	}

	// 内置 approve 规则不应批准 fetch POST
	postMethod := any("POST")
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "fetch", ID: "7",
		Parameters: map[string]*any{"method": &postMethod},
	}})
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual for fetch POST, got %v", result.Decision)
	}

	// 内置 approve 规则应批准 run sleep 类型
	sleepType := any("sleep")
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "run", ID: "8",
		Parameters: map[string]*any{"type": &sleepType},
	}})
	if result.Decision != DecisionApproved {
		t.Errorf("Expected DecisionApproved for run sleep (builtin rule), got %v", result.Decision)
	}

	// 内置 approve 规则不应批准 run shell 类型
	shellType := any("shell")
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "run", ID: "9",
		Parameters: map[string]*any{"type": &shellType},
	}})
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual for run shell, got %v", result.Decision)
	}
}

// TestEvaluateApprovalRules_BuiltinReject 测试内置拒绝规则（敏感文件路径）
func TestEvaluateApprovalRules_BuiltinReject(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	oldIgnore := config.GlobalConfig.Agent.IgnoreDefaultRules
	defer func() { config.GlobalConfig.Agent.IgnoreDefaultRules = oldIgnore }()
	config.GlobalConfig.Agent.IgnoreDefaultRules = false

	envPath := "/project/.env"
	envVal := any(envPath)

	session := &storageStructs.Chats{
		ID: 1, DB: db,
		CurrentAgentConfig: cfgStruct.AgentConfig{},
	}

	// 编辑 .env → 应被内置拒绝规则匹配
	result, _ := EvaluateApprovalRules(session, []ToolCall{{
		Name: "edit", ID: "1",
		Parameters: map[string]*any{"path": &envVal},
	}})
	if result.Decision != DecisionRejected {
		t.Errorf("Expected DecisionRejected for edit .env, got %v", result.Decision)
	}

	// 收紧后：直接编辑 .alkaid0/ 下文件（含 MEMORY.md）应被内置拒绝规则匹配
	alkaid0Path := "/project/.alkaid0/MEMORY.md"
	alkVal := any(alkaid0Path)
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "edit", ID: "2",
		Parameters: map[string]*any{"path": &alkVal},
	}})
	if result.Decision != DecisionRejected {
		t.Errorf("Expected DecisionRejected for edit .alkaid0/MEMORY.md, got %v", result.Decision)
	}

	// 通过 @memory 虚拟对象编辑不应被拒绝
	memPath := any("@memory")
	result, _ = EvaluateApprovalRules(session, []ToolCall{{
		Name: "edit", ID: "3",
		Parameters: map[string]*any{"path": &memPath},
	}})
	if result.Decision == DecisionRejected {
		t.Errorf("Expected edit @memory NOT rejected, got %v", result.Decision)
	}
}

// TestEvaluateApprovalRules_BuiltinReject_PathVariants 回归测试：内置拒绝规则必须真正生效。
//
// 背景：旧 pattern 把扩展名分支也包进了 (^|/) 分组，并且只认 "/" 作为分隔符，于是
//   - "certs/server.pem"（点号前不是分隔符）匹配不上 → 私钥可被静默读取；
//   - "deploy\.env"、".ssh\config"（Windows 反斜杠）匹配不上 → 凭据可被静默读取。
//
// 由于 read 的自动批准是既定设计，黑名单是这里唯一的防线，必须覆盖这些写法。
func TestEvaluateApprovalRules_BuiltinReject_PathVariants(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	oldIgnore := config.GlobalConfig.Agent.IgnoreDefaultRules
	defer func() { config.GlobalConfig.Agent.IgnoreDefaultRules = oldIgnore }()
	config.GlobalConfig.Agent.IgnoreDefaultRules = false

	session := &storageStructs.Chats{
		ID: 1, DB: db,
		CurrentAgentConfig: cfgStruct.AgentConfig{},
	}

	decide := func(name, path string) ApprovalDecision {
		v := any(path)
		res, err := EvaluateApprovalRules(session, []ToolCall{{
			Name: name, ID: path,
			Parameters: map[string]*any{"path": &v},
		}})
		if err != nil {
			t.Fatalf("EvaluateApprovalRules(%s %q) error: %v", name, path, err)
		}
		return res.Decision
	}

	// 必须被拒绝：密钥/凭据文件的各种书写方式
	mustReject := []string{
		"certs/server.pem",     // 旧规则漏掉的典型私钥路径
		"/etc/ssl/server.pem",  // 无会话模式下的绝对路径
		"keys/private.key",     // .key 扩展名
		"config/app.p12",       // 其他密钥容器扩展名
		"store.keystore",       //
		"deploy\\.env",         // Windows 反斜杠 + .env
		"sub\\.env",            //
		".ssh\\config",         // 反斜杠目录
		".aws\\credentials",    //
		".alkaid0\\config.db",  // 会话数据库
		"x/.alkaid0/MEMORY.md", //
		"id_rsa",               // 私钥文件名
		"a/id_rsa",             //
		"CERTS\\SERVER.PEM",    // Windows 大小写不敏感
		"project/.env.local",   //
	}
	for _, p := range mustReject {
		if got := decide("read", p); got != DecisionRejected {
			t.Errorf("read %q must be rejected, got decision %v", p, got)
		}
		if got := decide("edit", p); got != DecisionRejected {
			t.Errorf("edit %q must be rejected, got decision %v", p, got)
		}
	}

	// 不能误伤：普通源码/文档路径与虚拟对象
	mustNotReject := []string{
		"src/main.go",
		"docs/readme.md",
		"a/b/c.txt",
		"notes/monkey.md", // 含 "key" 但不是 .key 扩展名
		"@memory",
		"@task",
	}
	for _, p := range mustNotReject {
		if got := decide("read", p); got == DecisionRejected {
			t.Errorf("read %q must NOT be rejected", p)
		}
	}
}

// TestEvaluateApprovalRules_BuiltinReject_Alkaid0Scratch .alkaid0 下的临时目录
// （temp / temps）对 AI 开放读写，不能被内置拒绝规则自动打回；
// 其余 .alkaid0 内容（含同前缀的 templates、嵌套目录里的 .alkaid0）继续拒绝。
func TestEvaluateApprovalRules_BuiltinReject_Alkaid0Scratch(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	oldIgnore := config.GlobalConfig.Agent.IgnoreDefaultRules
	defer func() { config.GlobalConfig.Agent.IgnoreDefaultRules = oldIgnore }()
	config.GlobalConfig.Agent.IgnoreDefaultRules = false

	session := &storageStructs.Chats{
		ID: 1, DB: db,
		CurrentAgentConfig: cfgStruct.AgentConfig{},
	}
	decide := func(name, path string) ApprovalDecision {
		v := any(path)
		res, err := EvaluateApprovalRules(session, []ToolCall{{
			Name: name, ID: path,
			Parameters: map[string]*any{"path": &v},
		}})
		if err != nil {
			t.Fatalf("EvaluateApprovalRules(%s %q) error: %v", name, path, err)
		}
		return res.Decision
	}

	allowed := []string{
		".alkaid0/temp/out.log",
		".alkaid0/temps/out.log",
		"./.alkaid0/temp/out.log",
		`.alkaid0\temp\out.log`,
		".alkaid0/temp",
	}
	for _, p := range allowed {
		for _, name := range []string{"read", "edit"} {
			if got := decide(name, p); got == DecisionRejected {
				t.Errorf("%s %q 不应被内置拒绝规则打回，实际 %v", name, p, got)
			}
		}
	}

	denied := []string{
		".alkaid0/templates/x.txt", // 同前缀但不是临时目录
		".alkaid0/tempdata/x.txt",
		".alkaid0/db.sqlite",
		"sub/.alkaid0/temp/x.log", // 嵌套目录里的 .alkaid0 不是工作区临时目录
	}
	for _, p := range denied {
		for _, name := range []string{"read", "edit"} {
			if got := decide(name, p); got != DecisionRejected {
				t.Errorf("%s %q 必须被拒绝，实际 %v", name, p, got)
			}
		}
	}
}

// TestEvaluateApprovalRules_NilSession 测试空会话
func TestEvaluateApprovalRules_NilSession(t *testing.T) {
	result, _ := EvaluateApprovalRules(nil, []ToolCall{{Name: "test", ID: "1"}})
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual for nil session, got %v", result.Decision)
	}

	result, _ = EvaluateApprovalRules(&storageStructs.Chats{}, nil)
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual for nil tools, got %v", result.Decision)
	}

	result, _ = EvaluateApprovalRules(&storageStructs.Chats{}, []ToolCall{})
	if result.Decision != DecisionManual {
		t.Errorf("Expected DecisionManual for empty tools, got %v", result.Decision)
	}
}

// TestMergeAutoRuleExpr 测试 mergeAutoRuleExpr 的各种边界情况
func TestMergeAutoRuleExpr(t *testing.T) {
	tests := []struct {
		name     string
		user     string
		builtin  string
		expected string
	}{
		{"both empty", "", "", ""},
		{"user only", "true", "", "true"},
		{"builtin only", "", "x == 1", "x == 1"},
		{"both non-empty", "a", "b", "truthy(a) || truthy(b)"},
		{"with surrounding spaces", "  true  ", "  x  ", "truthy(true) || truthy(x)"},
		{"user true string", "true", "x == 1", "truthy(true) || truthy(x == 1)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeAutoRuleExpr(tt.user, tt.builtin)
			if got != tt.expected {
				t.Errorf("mergeAutoRuleExpr(%q, %q) = %q, want %q",
					tt.user, tt.builtin, got, tt.expected)
			}
		})
	}
}

// TestUserAddMsg_WaitApprove 测试 WaitApprove 状态下用户输入是否同时作为拒绝和正常消息处理
func TestUserAddMsg_WaitApprove(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 创建处于 WaitApprove 状态的会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "",
		State:          state.StateWaitApprove,
	}

	// 在 WaitApprove 状态下发送用户消息
	userInput := "继续吧，但别改配置文件"
	err := UserAddMsg(session, userInput, nil)
	if err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}

	// 验证生成了 2 条消息：1 条拒绝 + 1 条用户正常消息
	var messages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Order("id ASC").Find(&messages)

	if len(messages) != 2 {
		t.Fatalf("Expected 2 messages (reject + user), got %d", len(messages))
	}

	// 第 1 条应该是拒绝通信消息
	if messages[0].Type != storageStructs.MessagesRoleCommunicate {
		t.Errorf("Expected first message type Communicate, got %d", messages[0].Type)
	}

	// 第 2 条应该是用户正常消息
	if messages[1].Type != storageStructs.MessagesRoleUser {
		t.Errorf("Expected second message type User, got %d", messages[1].Type)
	}

	// 状态应该回到 Idle
	if session.State != state.StateIdle {
		t.Errorf("Expected state Idle after reject, got %v", session.State)
	}
}

// TestUserAddMsg_WaitApprove_AgentActive 测试有活跃子代理时 WaitApprove 状态的处理
func TestUserAddMsg_WaitApprove_AgentActive(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	chat := storageStructs.Chats{
		ID:          1,
		LastModelID: 1,
	}
	if err := db.Create(&chat).Error; err != nil {
		t.Fatalf("Failed to create chat: %v", err)
	}

	// 创建处于 WaitApprove 且有子代理的会话
	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "test-agent",
		NowAgent:       "test-agent",
		State:          state.StateWaitApprove,
	}

	err := UserAddMsg(session, "停下", nil)
	if err != nil {
		t.Fatalf("UserAddMsg failed: %v", err)
	}

	// 验证生成了 1 条拒绝消息（用户输入作为拒绝）
	var messages []storageStructs.Messages
	db.Where("chat_id = ?", 1).Order("id ASC").Find(&messages)
	if len(messages) < 1 {
		t.Fatalf("Expected at least 1 message, got %d", len(messages))
	}

	// 状态回到 Idle
	if session.State != state.StateIdle {
		t.Errorf("Expected state Idle, got %v", session.State)
	}
}

// TestEvaluateApprovalRules_ErrorPropagation 测试错误不会被静默吞咽
func TestEvaluateApprovalRules_DeactivateAgentAlwaysApproved(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "explore-agent",
		NowAgent:       "explore-agent",
		CurrentAgentConfig: cfgStruct.AgentConfig{
			AutoApprove: "false",
			AutoReject:  "true",
		},
	}

	result, err := EvaluateApprovalRules(session, []ToolCall{{Name: "deactivate_agent", ID: "1"}})
	if err != nil {
		t.Fatalf("EvaluateApprovalRules failed: %v", err)
	}
	if result.Decision != DecisionApproved {
		t.Fatalf("deactivate_agent should always be approved, got %v", result.Decision)
	}
}

func TestEvaluateApprovalRules_DeactivateAgentExemptFromMixedRules(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "explore-agent",
		NowAgent:       "explore-agent",
		CurrentAgentConfig: cfgStruct.AgentConfig{
			AutoApprove: `ToolCall.Name == "safe_tool"`,
			AutoReject:  `ToolCall.Name == "safe_tool"`,
		},
	}

	result, err := EvaluateApprovalRules(session, []ToolCall{
		{Name: "deactivate_agent", ID: "1"},
		{Name: "safe_tool", ID: "2"},
	})
	if err != nil {
		t.Fatalf("EvaluateApprovalRules failed: %v", err)
	}
	if result.Decision != DecisionRejected {
		t.Fatalf("non-exempt tool should still be rejected, got %v", result.Decision)
	}
}

func TestEvaluateApprovalRules_ErrorPropagation(t *testing.T) {
	db := setupTestDB(t)
	defer u.Unwrap(db.DB()).Close()

	session := &storageStructs.Chats{
		ID:             1,
		DB:             db,
		CurrentAgentID: "test-agent",
		NowAgent:       "test-agent",
		CurrentAgentConfig: cfgStruct.AgentConfig{
			AutoReject: "invalid syntax {{{",
		},
	}

	_, err := EvaluateApprovalRules(session, []ToolCall{{Name: "any", ID: "1"}})
	if err == nil {
		t.Error("Expected error for malformed reject expression, got nil")
	}
	t.Logf("Got expected error: %v", err)
}
