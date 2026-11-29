package funcs

import (
	"context"
	"fmt"
	"slices"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/log"
	"github.com/cxykevin/alkaid0/provider/request"
	"github.com/cxykevin/alkaid0/provider/request/agents"
	reqStructs "github.com/cxykevin/alkaid0/provider/request/structs"
	"github.com/cxykevin/alkaid0/storage"
	"github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/tools/actions"
	"github.com/cxykevin/alkaid0/tools/toolobj"
	"github.com/cxykevin/alkaid0/ui/state"
	"gorm.io/gorm"
)

var logger = log.New("funcs")

// GetChats 获取所有可见聊天，按最后活动时间倒序（UpdatedAt DESC，同时间按 ID DESC）。
// UpdatedAt 为零值（历史数据未记录时间）视为最旧，排在末尾。
func GetChats(db *gorm.DB) ([]*structs.Chats, error) {
	chats := []*structs.Chats{}
	err := db.Where("hidden = ?", false).Find(&chats).Error
	if err != nil {
		return chats, err
	}

	slices.SortFunc(chats, func(a, b *structs.Chats) int {
		if at, bt := a.UpdatedAt, b.UpdatedAt; !at.Equal(bt) {
			if at.Before(bt) {
				return 1
			}
			return -1
		}
		return int(b.ID) - int(a.ID)
	})
	return chats, nil
}

// QueryChat 获取聊天
func QueryChat(db *gorm.DB, id uint32) (*structs.Chats, error) {
	chats := &structs.Chats{}
	err := db.Where("id = ?", id).First(chats).Error
	return chats, err
}

// DeleteChat 删除聊天。
//
// 设计语义：只删除会话表（chats）记录，不清理消息等子表数据——聊天记录保留在
// 库中（消息树、终端历史、文件跟踪、工作流等行成为孤儿数据但保持完整），供
// 恢复/审计。为支撑该语义，子表对 chats 的外键约束已在 storage/migrate 的
// 一次性迁移（MigrateRemoveChatForeignKeys）中移除，全新库不再生成
// （见 storage/structs/*.go 中的「设计注记」）。
//
// 该语义下删除是单条 DELETE、无需事务；删除失败（如迁移未执行、外键仍存在）
// 会向上报错，由调用方决定如何处理。
func DeleteChat(db *gorm.DB, chat *structs.Chats) error {
	return db.Delete(&structs.Chats{}, chat.ID).Error
}

// CreateChat 创建聊天
func CreateChat(db *gorm.DB, hidden ...bool) (uint32, error) {
	newChat := &structs.Chats{}
	if len(hidden) > 0 {
		newChat.Hidden = hidden[0]
	}
	tx := db.Create(newChat)
	if tx.Error != nil {
		return 0, tx.Error
	}
	return newChat.ID, nil
}

// InitChat 加载聊天
func InitChat(db *gorm.DB, chat *structs.Chats) (*structs.Chats, error) {
	chat.DB = db
	chat.ToolCallingContext = make(map[string]any)
	chat.ToolCallingType = make(map[string]string)
	chat.TemporyDataOfSession = make(map[string]any)
	actions.Load(chat)
	storage.GlobalConfig.LastChatID = chat.ID
	// 持久化最近聊天 ID（此前从未落库）
	if err := storage.SaveGlobalConfigs(db); err != nil {
		logger.Warn("save global configs: %v", err)
	}
	err := agents.Load(chat)
	if err != nil {
		return nil, err
	}
	// 会话 role（agent tag）与子代理配置分开加载：role 只作用于主 agent，
	// 子代理激活时优先使用子代理配置，停用后自动回落到这里解析出的 role。
	agents.LoadRole(chat)
	return chat, nil
}

// GetModelName 获取模型名称（全局配置包装）。
func GetModelName(modelID uint32, defaultName string) string {
	return GetModelNameFor("", modelID, defaultName)
}

// GetModelNameFor 按工作区生效配置获取模型名称。
func GetModelNameFor(root string, modelID uint32, defaultName string) string {
	if modelID == 0 {
		return defaultName
	}
	if modelInfo, ok := config.For(root).Model.Models[int32(modelID)]; ok {
		return modelInfo.ModelName
	}
	return defaultName
}

// PendingToolCall 待审批工具调用
// 最近一次带 ToolCallingJSONString 的消息即待审批内容
func PendingToolCall(session *structs.Chats) ([]ToolCall, *structs.Messages, uint64, error) {
	if session.GetState() != state.StateWaitApprove {
		return nil, nil, 0, nil
	}
	var msg structs.Messages
	err := structs.OnActiveBranch(session.DB, session.ID).Where("tool_calling_json_string != ''").Order("id DESC").First(&msg).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil, msg.ID, nil
		}
		return nil, nil, msg.ID, err
	}
	session.SetCurrentMessageID(msg.ID)
	if session.TemporyDataOfRequest == nil {
		session.TemporyDataOfRequest = make(map[string]any)
	}
	if err := request.ApplyToolOnHooks(session, msg.ToolCallingJSONString); err != nil {
		return nil, nil, msg.ID, err
	}
	tools, err := request.ParseToolsFromJSON(msg.ToolCallingJSONString)
	if err != nil {
		return nil, nil, msg.ID, err
	}
	return tools, &msg, msg.ID, nil
}

// AutoHandleMainSessionPendingTools 处理主会话的待审批工具。
// 返回: (autoHandled, approved, pendingTools, msgID, error)
func AutoHandleMainSessionPendingTools(session *structs.Chats) (bool, bool, []ToolCall, uint64, error) {
	if session.GetState() != state.StateWaitApprove {
		return false, false, nil, 0, nil
	}
	tools, msg, msgID, err := PendingToolCall(session)
	if err != nil || msg == nil || len(tools) == 0 {
		return false, false, tools, msgID, err
	}
	result, evalErr := request.EvaluateApprovalRules(session, tools)
	if evalErr != nil {
		return false, false, tools, msgID, evalErr
	}
	switch result.Decision {
	case request.DecisionApproved:
		_, err = request.ExecuteToolCalls(session, msg.ToolCallingJSONString)
		return true, true, nil, msgID, err
	case request.DecisionRejected:
		err = request.RejectToolCallsNoDeactivate(session, result.Reason, nil)
		return true, false, nil, msgID, err
	case request.DecisionManual:
		return false, false, tools, msgID, nil
	default:
		return false, false, tools, msgID, nil
	}
}

// AutoHandleSubAgentPendingTools 处理子代理会话的待审批工具。
// 子代理从不将待审批工具暴露给用户——未命中规则的调用自动拒绝（安全限制）。
// 返回: (autoHandled, approved, error)
func AutoHandleSubAgentPendingTools(session *structs.Chats) (bool, bool, error) {
	if session.GetState() != state.StateWaitApprove {
		return false, false, nil
	}
	tools, msg, msgID, err := PendingToolCall(session)
	if err != nil || msg == nil || len(tools) == 0 {
		return false, false, err
	}
	_ = msgID
	result, evalErr := request.EvaluateApprovalRules(session, tools)
	if evalErr != nil {
		return false, false, evalErr
	}
	switch result.Decision {
	case request.DecisionApproved:
		_, err = request.ExecuteToolCalls(session, msg.ToolCallingJSONString)
		return true, true, err
	case request.DecisionRejected:
		// RejectToolCallsNoDeactivate 写入拒绝消息 + 设状态为 Idle
		// 不额外调 SubAgentReject——handleWaitApprove 在返回后统一处理
		err = request.RejectToolCallsNoDeactivate(session, result.Reason, nil)
		return true, false, err
	case request.DecisionManual:
		// 子代理：无规则命中时自动拒绝
		err = request.RejectToolCallsNoDeactivate(session, "sub-agent tool call auto-rejected: no approval rule matched", nil)
		return true, false, err
	default:
		return true, false, nil
	}
}

// AutoHandlePendingToolCalls 自动处理待审批工具调用。
// 根据是否有活跃子代理分派到对应的处理函数。
// Deprecated: 直接使用 AutoHandleMainSessionPendingTools 或 AutoHandleSubAgentPendingTools
func AutoHandlePendingToolCalls(session *structs.Chats) (bool, bool, []ToolCall, uint64, error) {
	if session.GetState() != state.StateWaitApprove {
		return false, false, nil, 0, nil
	}
	if session.CurrentAgentID != "" || session.NowAgent != "" {
		handled, approved, err := AutoHandleSubAgentPendingTools(session)
		return handled, approved, nil, 0, err
	}
	return AutoHandleMainSessionPendingTools(session)
}

// ApproveToolCalls 允许执行待审批工具调用
func ApproveToolCalls(session *structs.Chats) (uint64, error) {
	if session.GetState() != state.StateWaitApprove {
		return 0, nil
	}
	var msg structs.Messages
	err := structs.OnActiveBranch(session.DB, session.ID).Where("tool_calling_json_string != ''").Order("id DESC").First(&msg).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return msg.ID, nil
		}
		return msg.ID, err
	}
	if session.TemporyDataOfRequest == nil {
		session.TemporyDataOfRequest = make(map[string]any)
	}
	session.SetCurrentMessageID(msg.ID)
	_, err = request.ExecuteToolCalls(session, msg.ToolCallingJSONString)
	return msg.ID, err
}

// ToolCall 工具调用
// 仅用于待审批展示
type ToolCall = request.ToolCall

// ModelList 模型列表
type ModelList struct {
	ID     int32
	Config cfgStructs.ModelConfig
}

// GetModels 获取所有可见模型（全局配置包装）。
func GetModels() []ModelList {
	return GetModelsFor("")
}

// GetModelsFor 按工作区生效配置获取所有可见模型（跳过 Hide 的模型）。
func GetModelsFor(root string) []ModelList {
	models := config.For(root).Model.Models
	modelsObj := make([]ModelList, 0, len(models))
	for id, model := range models {
		if model.Hide {
			continue
		}
		modelsObj = append(modelsObj, ModelList{ID: id, Config: model})
	}
	slices.SortFunc(modelsObj, func(a, b ModelList) int {
		return int(a.ID) - int(b.ID)
	})
	return modelsObj
}

// GetModelInfo 获取模型信息（全局配置包装）。
func GetModelInfo(modelID int32) (cfgStructs.ModelConfig, error) {
	return GetModelInfoFor("", modelID)
}

// GetModelInfoFor 按工作区生效配置获取模型信息。
func GetModelInfoFor(root string, modelID int32) (cfgStructs.ModelConfig, error) {
	modelInfo, ok := config.For(root).Model.Models[modelID]
	if !ok {
		return cfgStructs.ModelConfig{}, fmt.Errorf("model %d not found", modelID)
	}
	return modelInfo, nil
}

// SelectModel 选择模型
// 仅更新 last_model_id 单列。Save(session) 会让 GORM 反射遍历整个 Chats 对象
// （含 contextHolder、State 等），若与 loop goroutine 并发修改会话字段会触发数据竞争。
func SelectModel(session *structs.Chats, modelID int32) error {
	session.LastModelID = uint32(modelID)
	return session.DB.Model(&structs.Chats{}).Where("id = ?", session.ID).
		Update("last_model_id", session.LastModelID).Error
}

// SummarySession 汇总会话
func SummarySession(ctx context.Context, session *structs.Chats) (string, error) {
	return request.SummarySession(ctx, session)
}

// GetHistory 获取历史消息
func GetHistory(session *structs.Chats) ([]structs.Messages, error) {
	chatMsgs := []structs.Messages{}
	err := structs.OnActiveBranch(session.DB, session.ID).Order("id ASC").Find(&chatMsgs).Error
	return chatMsgs, err
}

// AgentTagsList 代理标签列表
type AgentTagsList struct {
	ID    string
	Agent cfgStructs.AgentConfig
}

// GetAgentTags 获取代理标签列表（全局配置包装）。
func GetAgentTags() []AgentTagsList {
	return GetAgentTagsFor("")
}

// GetAgentTagsFor 按工作区生效配置获取代理标签列表。
func GetAgentTagsFor(root string) []AgentTagsList {
	agents := config.For(root).Agent.Agents
	agentsObj := make([]AgentTagsList, len(agents))
	idx := 0
	for i, agent := range agents {
		agentsObj[idx] = AgentTagsList{ID: i, Agent: agent}
		idx++
	}
	slices.SortFunc(agentsObj, func(a, b AgentTagsList) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return agentsObj
}

// GetAgents 获取代理实例
func GetAgents(session *structs.Chats) ([]structs.SubAgents, error) {
	return agents.ListAgents(session.DB)
}

// AddAgent 添加代理
func AddAgent(session *structs.Chats, agentCode string, agentID string, path string) error {
	return agents.AddAgent(session, agentCode, agentID, path)
}

// ActivateAgent 激活代理
func ActivateAgent(session *structs.Chats, agentCode string, prompt string) error {
	return agents.ActivateAgent(session, agentCode, prompt)
}

// DeactivateAgent 停用代理
func DeactivateAgent(session *structs.Chats, agentID string) error {
	return agents.DeactivateAgent(session, agentID)
}

// Scopes 作用域
type Scopes struct {
	ID     string
	Prompt string
}

// GetScopes 获取作用域
func GetScopes() []Scopes {
	obj := make([]Scopes, len(toolobj.Scopes))
	idx := 0
	for k, scope := range toolobj.Scopes {
		obj[idx] = Scopes{ID: k, Prompt: scope}
		idx++
	}
	slices.SortFunc(obj, func(a, b Scopes) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return obj
}

// EnableScope 启用作用域
func EnableScope(session *structs.Chats, scope string) error {
	return actions.EnableScope(session, scope)
}

// DisableScope 禁用作用域
func DisableScope(session *structs.Chats, scope string) error {
	return actions.DisableScope(session, scope)
}

// UserAddMsg 用户添加消息
func UserAddMsg(session *structs.Chats, msg string, refers *structs.MessagesReferList) error {
	return request.UserAddMsg(session, msg, refers)
}

// UserAddMsgWithID 同 UserAddMsg，但返回持久化的用户消息 DB ID（用于 ACP v2 messageId）
func UserAddMsgWithID(session *structs.Chats, msg string, refers *structs.MessagesReferList) (uint64, error) {
	return request.UserAddMsgWithID(session, msg, refers)
}

// UserAddMsgWithIDRaw 同 UserAddMsgWithID，但跳过提示词预处理（消息原文入库）
func UserAddMsgWithIDRaw(session *structs.Chats, msg string, refers *structs.MessagesReferList) (uint64, error) {
	return request.UserAddMsgWithIDRaw(session, msg, refers)
}

// SubAgentReject 子代理拒绝
func SubAgentReject(session *structs.Chats) error {
	return request.SubAgentReject(session)
}

// SendRequest 发送请求
func SendRequest(ctx context.Context, session *structs.Chats, callback func(string, string, uint64, reqStructs.Usage, *string) error) (bool, error) {
	return request.SendRequest(ctx, session, callback)
}
