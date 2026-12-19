package request

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
	libjson "github.com/cxykevin/alkaid0/library/json"
	"github.com/cxykevin/alkaid0/prompts"
	"github.com/cxykevin/alkaid0/provider/mask"
	"github.com/cxykevin/alkaid0/provider/request/agents/actions"
	"github.com/cxykevin/alkaid0/provider/request/build"
	"github.com/cxykevin/alkaid0/provider/request/classifier"
	"github.com/cxykevin/alkaid0/provider/request/structs"
	"github.com/cxykevin/alkaid0/provider/response"
	"github.com/cxykevin/alkaid0/stats"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/tools"
	"github.com/cxykevin/alkaid0/ui/state"
	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"gorm.io/gorm"
)

// UserAddMsg 处理用户发送的消息，更新数据库并处理子代理和审批状态
// 当 session 处于 WaitApprove 状态时，用户消息会被同时作为拒绝原因（写入
// Communicate 消息）和正常用户消息（写入 MessagesRoleUser）处理，确保输入不丢失。
func UserAddMsg(session *storageStructs.Chats, msg string, refers *storageStructs.MessagesReferList) error {
	_, err := UserAddMsgWithID(session, msg, refers)
	return err
}

// UserAddMsgWithID 同 UserAddMsg，但返回持久化的用户消息 DB ID（用于 ACP v2 messageId）。
func UserAddMsgWithID(session *storageStructs.Chats, msg string, refers *storageStructs.MessagesReferList) (uint64, error) {
	return userAddMsgWithID(session, msg, refers, false)
}

// UserAddMsgWithIDRaw 同 UserAddMsgWithID，但跳过提示词预处理（prompt 分类器）：
// 消息原文入库，不做 code/log 段抽取。用于 /s 短语等要求「入库和回显都是短语
// 原始内容」的场景。
func UserAddMsgWithIDRaw(session *storageStructs.Chats, msg string, refers *storageStructs.MessagesReferList) (uint64, error) {
	return userAddMsgWithID(session, msg, refers, true)
}

// userAddMsgWithID 是 UserAddMsgWithID / UserAddMsgWithIDRaw 的共同实现；
// skipPreprocess 为 true 时跳过提示词预处理，msg 原文入库。
func userAddMsgWithID(session *storageStructs.Chats, msg string, refers *storageStructs.MessagesReferList, skipPreprocess bool) (uint64, error) {
	logger.Info("UserAddMsg: chatID=%d, msgLen=%d", session.ID, len(msg))
	db := session.DB
	chatID := session.ID
	var refer storageStructs.MessagesReferList
	if refers == nil {
		refer = storageStructs.MessagesReferList{}
	} else {
		refer = *refers
	}

	// 第 1 步：处理 WaitApprove 状态 — 先写入拒绝消息，再继续处理用户输入
	if session.GetState() == state.StateWaitApprove {
		logger.Info("UserAddMsg: state=WaitApprove, rejecting pending tools and processing user input")
		reason, err := prompts.Render(prompts.UserRejectTemplate, msg)
		if err != nil {
			return 0, err
		}
		if err := storageStructs.AppendMessage(db, &storageStructs.Messages{
			ChatID: chatID,
			Delta:  reason,
			Refers: refer,
			Type:   storageStructs.MessagesRoleCommunicate,
		}); err != nil {
			return 0, err
		}
		// 单列更新 state，避免整行 Save 覆盖标题 goroutine 刚写入的 ai_title
		if err := session.SaveState(state.StateIdle); err != nil {
			return 0, err
		}
		// NOTE: 不 return — 继续执行后续逻辑，将用户输入作为正常消息插入
	}

	// 第 2 步：停用子代理（如果有）
	if session.CurrentAgentID != "" {
		err := actions.DeactivateAgent(session, "<| user stopped subagent |>")
		if err != nil {
			return 0, err
		}
	}

	// 分类并转换消息（prompt/code/log 三段分类；skipPreprocess 时保持原文）
	var transformedMsg string
	var segInfos []classifier.SegmentInfo
	if skipPreprocess {
		transformedMsg = msg
	} else if !config.For(session.Root).Agent.DisablePromptPreprocess {
		var err error
		transformedMsg, segInfos, err = classifier.ClassifyAndTransform(session, msg)
		if err != nil {
			logger.Warn("classifier transform failed (falling back to original): %v", err)
			transformedMsg = msg
		}
	} else {
		transformedMsg = msg
	}

	// 插入
	msgRecord := storageStructs.Messages{
		ChatID: chatID,
		Delta:  transformedMsg,
		Refers: refer,
		Type:   storageStructs.MessagesRoleUser,
	}
	if err := storageStructs.AppendMessage(db, &msgRecord); err != nil {
		return 0, err
	}

	// 存储分类标签
	for _, si := range segInfos {
		if err := db.Create(&storageStructs.ClassifySegment{
			ChatID:    chatID,
			MessageID: msgRecord.ID,
			Label:     si.Label,
			Text:      si.Text,
			TempPath:  si.TempPath,
		}).Error; err != nil {
			logger.Warn("failed to store classify segment: %v", err)
		}
	}

	return msgRecord.ID, nil
}

// SubAgentReject 处理子代理被拒绝时的状态回退
func SubAgentReject(session *storageStructs.Chats) error {
	logger.Info("SubAgentReject: chatID=%d", session.ID)
	db := session.DB
	chatID := session.ID
	var refer storageStructs.MessagesReferList

	if session.GetState() == state.StateWaitApprove {
		reason := "<| tool call automatically rejected due to lack of explicit approval |>"
		if err := storageStructs.AppendMessage(db, &storageStructs.Messages{
			ChatID:  chatID,
			Delta:   reason,
			Refers:  refer,
			Type:    storageStructs.MessagesRoleCommunicate,
			AgentID: &session.CurrentAgentID,
		}); err != nil {
			return err
		}
		return session.SaveState(state.StateIdle)
	}
	return nil
}

func stringDefault(str *string) string {
	if str == nil {
		return ""
	}
	return *str
}

// // toolCallExprEnv 定义了自动审批/拒绝规则表达式的执行环境。
// // 规则可以通过访问 ToolCalls（所有调用）、ToolCall（当前调用）和 Agent 配置来做出决策。
// type toolCallExprEnv struct {
// 	ToolCalls []ToolCall
// 	ToolCall  ToolCall
// 	Agent     cfgStructs.AgentConfig
// }

// mergeAutoRuleExpr 将用户定义的规则与系统内置规则合并。
// 使用 truthy() 包装两侧表达式确保类型安全——用户可能写入 "true"（字符串）
// 或其他非布尔类型的表达式，直接与内置规则用 || 连接会导致 expr-lang 类型错误。
// truthy() 函数会在 expr 环境中注册，委托给 Go 的 exprTruthy。
func mergeAutoRuleExpr(userExpr string, builtinExpr string) string {
	userExpr = strings.TrimSpace(userExpr)
	builtinExpr = strings.TrimSpace(builtinExpr)
	if userExpr == "" {
		return builtinExpr
	}
	if builtinExpr == "" {
		return userExpr
	}
	return "truthy(" + userExpr + ") || truthy(" + builtinExpr + ")"
}

// isRuleExemptTool 判断是否跳过自动审批/拒绝规则的工具。
// deactivate_agent 是生命周期收尾操作，必须能够在任意 Agent 规则下执行，
// 否则 Agent 自身的宽泛 AutoReject 可能阻止它退出。
func isRuleExemptTool(name string) bool {
	return name == "deactivate_agent"
}

func allRuleExemptTools(toolCalls []ToolCall) bool {
	if len(toolCalls) == 0 {
		return false
	}
	for _, call := range toolCalls {
		if !isRuleExemptTool(call.Name) {
			return false
		}
	}
	return true
}

func hasParam(call ToolCall, key string) bool {
	if call.Parameters == nil {
		return false
	}
	_, ok := call.Parameters[key]
	return ok
}

func param(call ToolCall, key string) any {
	if call.Parameters == nil {
		return nil
	}
	value, ok := call.Parameters[key]
	if !ok || value == nil {
		return nil
	}
	return *value
}

func exprTruthy(value any) bool {
	if value == nil {
		return false
	}
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v != ""
	case int:
		return v != 0
	case int8:
		return v != 0
	case int16:
		return v != 0
	case int32:
		return v != 0
	case int64:
		return v != 0
	case uint:
		return v != 0
	case uint8:
		return v != 0
	case uint16:
		return v != 0
	case uint32:
		return v != 0
	case uint64:
		return v != 0
	case float32:
		return v != 0
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case *any:
		if v == nil {
			return false
		}
		return exprTruthy(*v)
	case []*any:
		return len(v) > 0
	case map[string]*any:
		return len(v) > 0
	default:
		return true
	}
}

// ToolCall 工具调用
type ToolCall struct {
	Name       string          `json:"name"`
	ID         string          `json:"id"`
	Parameters map[string]*any `json:"parameters"`
}

// AsMap 将 ToolCall 转换为 map[string]any
func (t ToolCall) AsMap() map[string]any {
	return map[string]any{
		"Name":       t.Name,
		"ID":         t.ID,
		"Parameters": t.Parameters,
	}
}

// ApprovalDecision 审批决策类型，消除旧有 (bool, string) 返回值的三重歧义。
type ApprovalDecision uint8

const (
	// DecisionManual 表示无任何规则匹配，需用户手动审批
	DecisionManual ApprovalDecision = iota
	// DecisionApproved 表示所有工具调用均命中自动审批规则
	DecisionApproved
	// DecisionRejected 表示至少一个工具调用命中了自动拒绝规则
	DecisionRejected
)

// ApprovalResult 是 EvaluateApprovalRules 的结构化返回值。
// Reason 仅在 Decision == DecisionRejected 时有意义。
type ApprovalResult struct {
	Decision ApprovalDecision
	Reason   string
}

// approvalWorkdir 返回自动审批/拒绝规则中 Workdir 变量的值：会话根目录
// （客户端 cwd）叠加当前激活子代理的绑定路径。与 edit/tree 等工具解析相对路径
// 的方式保持一致（session.Root + session.CurrentActivatePath），使规则可以按
// 真实工作目录（如 regex('^/tmp', Workdir)）做判断。
func approvalWorkdir(session *storageStructs.Chats) string {
	if session == nil {
		return ""
	}
	workdir := session.Root
	if session.CurrentActivatePath != "" {
		workdir = filepath.Join(workdir, session.CurrentActivatePath)
	}
	if workdir == "" {
		return ""
	}
	return filepath.Clean(workdir)
}

// EvaluateApprovalRules 评估配置的自动审批/拒绝规则，返回明确决策。
// 评估顺序（安全优先）：
//  1. 编译用户+内置合并规则
//  2. 先检查拒绝规则——任一匹配即整体拒绝
//  3. 无审批规则时返回 DecisionManual
//  4. 检查审批规则——所有工具必须全部命中
//
// 配置优先级：Agent 级别 > 全局默认 > 内置规则（受 IgnoreDefaultRules 控制）
// 编译/运行时错误通过第二个返回值传播，不会被静默吞咽。
func EvaluateApprovalRules(session *storageStructs.Chats, toolCalls []ToolCall) (ApprovalResult, error) {
	if session == nil || len(toolCalls) == 0 {
		return ApprovalResult{Decision: DecisionManual}, nil
	}

	// deactivate_agent 是生命周期收尾操作，不能被当前 Agent 的拒绝规则阻断。
	// 整批调用只有在全部为该工具时才可直接放行；混合调用仍需对其他工具执行规则。
	if allRuleExemptTools(toolCalls) {
		logger.Info("EvaluateRules: all tool calls are rule-exempt -> DecisionApproved")
		return ApprovalResult{Decision: DecisionApproved}, nil
	}
	ruleToolCalls := make([]ToolCall, 0, len(toolCalls))
	for _, call := range toolCalls {
		if !isRuleExemptTool(call.Name) {
			ruleToolCalls = append(ruleToolCalls, call)
		}
	}

	// 先读取 Agent 级别的配置，作为最高优先级：活跃子代理 > 会话 role。
	// role 的对应规则为空时按"主 agent 的批准设置"处理——继续回退全局默认，
	// 再叠加内置规则；不做"空规则 = 全部拒绝"这种语义变化。
	agentCfg := session.EffectiveAgentConfig()
	autoApprove := strings.TrimSpace(agentCfg.AutoApprove)
	autoReject := strings.TrimSpace(agentCfg.AutoReject)
	if session.HasActiveAgent() || session.Role != "" {
		logger.Debug("EvaluateRules: active agent=%q role=%q, AutoApprove=%q, AutoReject=%q",
			session.CurrentAgentID, session.Role, autoApprove, autoReject)
	}

	// 配置优先级：活跃 Agent 配置 > 全局默认配置。
	// 主会话没有活跃 Agent 时始终从全局规则开始。
	if autoApprove == "" {
		autoApprove = strings.TrimSpace(config.For(session.Root).Agent.DefaultAutoApprove)
		logger.Debug("EvaluateRules: using DefaultAutoApprove=%q", autoApprove)
	}
	if autoReject == "" {
		autoReject = strings.TrimSpace(config.For(session.Root).Agent.DefaultAutoReject)
		logger.Debug("EvaluateRules: using DefaultAutoReject=%q", autoReject)
	}

	// 系统内置的默认规则
	useBuiltin := !config.For(session.Root).Agent.IgnoreDefaultRules
	builtinAutoApprove := ""
	builtinAutoReject := ""
	if useBuiltin {
		builtinAutoApprove = strings.TrimSpace(builtinAutoApproveExpr)
		builtinAutoReject = strings.TrimSpace(builtinAutoRejectExpr)
	}

	logger.Debug("EvaluateRules: builtin approve=%q, reject=%q (useBuiltin=%v)",
		builtinAutoApprove, builtinAutoReject, useBuiltin)

	// 用户规则与内置规则使用逻辑或合并
	autoApprove = mergeAutoRuleExpr(autoApprove, builtinAutoApprove)
	autoReject = mergeAutoRuleExpr(autoReject, builtinAutoReject)

	logger.Debug("EvaluateRules: merged approve expr=%q", autoApprove)
	logger.Debug("EvaluateRules: merged reject expr=%q", autoReject)

	var approveProgram *vm.Program
	var rejectProgram *vm.Program
	var err error

	if autoReject != "" {
		rejectProgram, err = compileExpr(autoReject)
		if err != nil {
			logger.Error("EvaluateRules: compile reject rule error: %v", err)
			return ApprovalResult{}, err
		}
	}
	if autoApprove != "" {
		approveProgram, err = compileExpr(autoApprove)
		if err != nil {
			logger.Error("EvaluateRules: compile approve rule error: %v", err)
			return ApprovalResult{}, err
		}
	}

	// 将需要规则评估的工具调用转为 map 形式供表达式引擎求值
	callsMap := make([]map[string]any, len(ruleToolCalls))
	for i, c := range ruleToolCalls {
		callsMap[i] = c.AsMap()
	}
	// Workdir 是规则可用的当前工作目录（会话根目录 + 当前子代理绑定路径）。
	workdir := approvalWorkdir(session)

	// 第 1 层：拒绝检查（安全优先）
	if rejectProgram != nil {
		for _, call := range ruleToolCalls {
			result, runErr := expr.Run(rejectProgram, map[string]any{
				"ToolCalls": callsMap,
				"ToolCall":  call.AsMap(),
				"Agent":     agentCfg,
				"Workdir":   workdir,
			})
			if runErr != nil {
				logger.Error("EvaluateRules: run reject expr error: %v", runErr)
				return ApprovalResult{}, runErr
			}
			if exprTruthy(result) {
				reason := "auto-rejected by reject rule for tool: " + call.Name
				logger.Info("EvaluateRules: %s", reason)
				return ApprovalResult{Decision: DecisionRejected, Reason: reason}, nil
			}
		}
	}

	// 第 2 层：审批规则缺失检查
	if approveProgram == nil {
		logger.Debug("EvaluateRules: no approve rules configured → DecisionManual")
		return ApprovalResult{Decision: DecisionManual}, nil
	}

	// 第 3 层：全量审批检查
	for _, call := range ruleToolCalls {
		result, runErr := expr.Run(approveProgram, map[string]any{
			"ToolCalls": callsMap,
			"ToolCall":  call.AsMap(),
			"Agent":     agentCfg,
			"Workdir":   workdir,
		})
		if runErr != nil {
			logger.Error("EvaluateRules: run approve expr error: %v", runErr)
			return ApprovalResult{}, runErr
		}
		if !exprTruthy(result) {
			logger.Info("EvaluateRules: approve NOT matched for tool: %s → DecisionManual", call.Name)
			return ApprovalResult{Decision: DecisionManual}, nil
		}
	}

	logger.Info("EvaluateRules: all tool calls approved")
	return ApprovalResult{Decision: DecisionApproved}, nil
}

// CanAutoApprove 根据配置的表达式规则判断一组工具调用是否可以自动执行。
// 三层决策逻辑：
//  1. 拒绝检查：任一工具命中拒绝规则则整体驳回（安全优先）
//  2. 审批检查：无规则默认不自动执行（防默许危险操作）
//  3. 全量检查：所有工具都必须触发审批规则
//
// 配置优先级：Agent 级别 > 全局默认 > 系统内置规则（IgnoreDefaultRules=false 时启用）
//
// Deprecated: 使用 EvaluateApprovalRules 替代
func CanAutoApprove(session *storageStructs.Chats, toolCalls []ToolCall, msg *storageStructs.Messages) (bool, string, error) {
	if session == nil || msg == nil || len(toolCalls) == 0 {
		return false, "", nil
	}
	result, err := EvaluateApprovalRules(session, toolCalls)
	if err != nil {
		return false, "", err
	}
	switch result.Decision {
	case DecisionApproved:
		return true, "", nil
	case DecisionRejected:
		return false, result.Reason, nil
	case DecisionManual:
		return false, "", nil
	default:
		return false, "", nil
	}
}

// compileExpr 编译表达式字符串为可执行程序，并注入规则引擎使用的自定义函数。
// 注入函数说明：
//
//	truthy(value)       - 将任意值转为布尔值（委托给 Go 的 exprTruthy）
//	regex(pattern, text)  - 检测参数中是否匹配自定义正则
//	contains(s, sub)     - 关键字匹配，用于检查参数内容（如文件路径关键字）
//	hasParam(call, key)  - 检查工具调用是否存在指定参数名
//	param(call, key)     - 获取工具调用的指定参数值，支持链式调用
//
// ToolCalls 是全集（所有待审批工具），ToolCall 是当前待评估的工具，
// Agent 包含当前 Agent 的上下文配置，Workdir 是当前工作目录
// （会话根目录 + 当前子代理绑定路径）。这些作为表达式求值环境变量注入。
func compileExpr(program string) (*vm.Program, error) {
	return expr.Compile(program, expr.Env(map[string]any{
		"ToolCalls": []map[string]any{},
		"ToolCall":  map[string]any{},
		"Agent":     cfgStructs.AgentConfig{},
		"Workdir":   "",
	}), expr.Function("truthy", func(params ...any) (any, error) {
		if len(params) == 0 {
			return false, nil
		}
		return exprTruthy(params[0]), nil
	}), expr.Function("regex", func(params ...any) (any, error) {
		if len(params) != 2 {
			return false, nil
		}
		pattern, ok := params[0].(string)
		if !ok {
			return false, nil
		}
		text, ok := params[1].(string)
		if !ok {
			return false, nil
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return false, err
		}
		return re.MatchString(text), nil
	}), expr.Function("contains", func(params ...any) (any, error) {
		if len(params) != 2 {
			return false, nil
		}
		s, ok := params[0].(string)
		if !ok {
			return false, nil
		}
		sub, ok := params[1].(string)
		if !ok {
			return false, nil
		}
		return strings.Contains(s, sub), nil
	}), expr.Function("hasParam", func(params ...any) (any, error) {
		if len(params) != 2 {
			return false, nil
		}
		var call ToolCall
		if m, ok := params[0].(map[string]any); ok {
			if name, ok := m["Name"].(string); ok {
				call.Name = name
			}
			if id, ok := m["ID"].(string); ok {
				call.ID = id
			}
			if params, ok := m["Parameters"].(map[string]*any); ok {
				call.Parameters = params
			}
		} else if c, ok := params[0].(ToolCall); ok {
			call = c
		} else {
			return false, nil
		}
		key, ok := params[1].(string)
		if !ok {
			return false, nil
		}
		return hasParam(call, key), nil
	}), expr.Function("param", func(params ...any) (any, error) {
		if len(params) != 2 {
			return nil, nil
		}
		var call ToolCall
		if m, ok := params[0].(map[string]any); ok {
			if name, ok := m["Name"].(string); ok {
				call.Name = name
			}
			if id, ok := m["ID"].(string); ok {
				call.ID = id
			}
			if params, ok := m["Parameters"].(map[string]*any); ok {
				call.Parameters = params
			}
		} else if c, ok := params[0].(ToolCall); ok {
			call = c
		} else {
			return nil, nil
		}
		key, ok := params[1].(string)
		if !ok {
			return nil, nil
		}
		return param(call, key), nil
	}))
}

// ParseToolsFromJSON 解析工具调用 JSON 字符串为 ToolCall 结构体切片。
// 支持完整 map 和 ObjectSlot（流式解析未完成状态）两种对象形式，
// 以及完整数组和 ArraySlot 两种容器形式。空 payload 返回空切片而非错误。
func ParseToolsFromJSON(payload string) ([]ToolCall, error) {
	if payload == "" {
		return nil, nil
	}
	parser := libjson.New()
	if err := parser.AddToken(payload); err != nil {
		return nil, err
	}
	if err := parser.DoneToken(); err != nil {
		return nil, err
	}
	if parser.FullCallingObject == nil {
		return nil, errors.New("invalid tools json: empty")
	}

	root := *parser.FullCallingObject
	var arrayItems []*any
	switch typed := root.(type) {
	case []*any:
		arrayItems = typed
	case libjson.ArraySlot:
		arrayItems = []*any(typed)
	default:
		return nil, errors.New("invalid tools json: expected array")
	}

	tools := make([]ToolCall, 0, len(arrayItems))
	for _, item := range arrayItems {
		if item == nil {
			tools = append(tools, ToolCall{})
			continue
		}
		obj, ok := (*item).(map[string]*any)
		if !ok {
			if slot, okSlot := (*item).(libjson.ObjectSlot); okSlot {
				obj = map[string]*any(slot)
			} else {
				return nil, errors.New("invalid tools json: tool object")
			}
		}

		var tool ToolCall
		if namePtr, ok := obj["name"]; ok && namePtr != nil {
			if name, okName := (*namePtr).(string); okName {
				tool.Name = name
			}
		}
		if idPtr, ok := obj["id"]; ok && idPtr != nil {
			if id, okID := (*idPtr).(string); okID {
				tool.ID = id
			}
		}
		if paramsPtr, ok := obj["parameters"]; ok && paramsPtr != nil {
			switch params := (*paramsPtr).(type) {
			case map[string]*any:
				tool.Parameters = params
			case libjson.ObjectSlot:
				tool.Parameters = map[string]*any(params)
			}
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// RejectToolCallsNoDeactivate 自动拒绝工具调用（不退出 subagent）
func RejectToolCallsNoDeactivate(session *storageStructs.Chats, reason string, refers *storageStructs.MessagesReferList) error {
	if session.GetState() != state.StateWaitApprove {
		return nil
	}
	if session.DB == nil {
		return errors.New("db not initialized")
	}
	logger.Info("RejectToolCallsNoDeactivate: chatID=%d, reason=%q", session.ID, reason)
	refer := storageStructs.MessagesReferList{}
	if refers != nil {
		refer = *refers
	}
	finalReason, err := prompts.Render(prompts.UserRejectTemplate, reason)
	if err != nil {
		return err
	}
	if err := storageStructs.AppendMessage(session.DB, &storageStructs.Messages{
		ChatID: session.ID,
		Delta:  finalReason,
		Refers: refer,
		Type:   storageStructs.MessagesRoleCommunicate,
	}); err != nil {
		return err
	}
	return session.SaveState(state.StateIdle)
}

// ErrIncompleteToolCalls 模型声明了工具调用（finish_reason=tool_calls/function_call），
// 但流式响应里没有任何可解析的完整工具调用。属于可重试的运行时异常。
var ErrIncompleteToolCalls = errors.New("model declared tool calls but no complete tool call was parsed")

// ErrPendingToolCallChanged 审批时指定的消息已不是当前待审批的工具调用
// （用户批准的消息与将要执行的消息不一致）。调用方必须放弃执行。
var ErrPendingToolCallChanged = errors.New("pending tool call changed")

// PendingToolCallMessageID 返回当前待审批工具调用所在 assistant 消息的 DB ID；
// 没有待审批消息时返回 (0, nil)。这是"审批身份"的权威来源——消息 ID，
// 而不是模糊的"chat 内最新一条带 tool_calling_json_string 的消息"。
func PendingToolCallMessageID(session *storageStructs.Chats) (uint64, error) {
	if session == nil || session.DB == nil {
		return 0, errors.New("db not initialized")
	}
	var msg storageStructs.Messages
	err := storageStructs.OnActiveBranch(session.DB, session.ID).
		Where("tool_calling_json_string != ''").
		Order("id DESC").First(&msg).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return msg.ID, nil
}

// ApproveToolCallsByID 执行指定消息（msgID）的待审批工具调用。
//
// P1-18/F2 审批身份绑定：ui/funcs.ApproveToolCalls 按 "chat 内最新一条带
// tool_calling_json_string 的消息" 执行，不校验用户实际批准的是哪一条；若该批准
// 在队列中排队期间第二个 prompt 产生了新的待审批工具调用，旧批准会执行新工具
// （用户从未同意）。这里在执行前用 msgID 做最后一道校验：msgID != 0 时必须等于
// 当前最新待审批消息，否则不执行任何工具并返回 ErrPendingToolCallChanged。
// msgID == 0 表示未携带身份（旧调用方），保持原有语义。
func ApproveToolCallsByID(session *storageStructs.Chats, msgID uint64) (uint64, error) {
	if session == nil || session.DB == nil {
		return 0, errors.New("db not initialized")
	}
	if session.GetState() != state.StateWaitApprove {
		return 0, nil
	}
	latestID, err := PendingToolCallMessageID(session)
	if err != nil {
		return 0, err
	}
	if msgID != 0 && latestID != msgID {
		logger.Warn("approve rejected: stale approve for chat %d (approved msg %d, pending msg %d)",
			session.ID, msgID, latestID)
		return 0, ErrPendingToolCallChanged
	}
	if latestID == 0 {
		return 0, nil
	}
	var msg storageStructs.Messages
	if err := storageStructs.OnActiveBranch(session.DB, session.ID).
		Where("id = ? AND tool_calling_json_string != ''", latestID).
		First(&msg).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, err
	}
	if session.TemporyDataOfRequest == nil {
		session.TemporyDataOfRequest = make(map[string]any)
	}
	session.SetCurrentMessageID(msg.ID)
	_, err = ExecuteToolCalls(session, msg.ToolCallingJSONString)
	return msg.ID, err
}

// ApplyToolOnHooks 应用工具调用，遍历所有已解析的工具调用并执行对应的 OnHook 回调
func ApplyToolOnHooks(session *storageStructs.Chats, toolCallingJSON string) error {
	if toolCallingJSON == "" {
		return nil
	}
	toolCalls, err := ParseToolsFromJSON(toolCallingJSON)
	if err != nil {
		return err
	}
	for _, call := range toolCalls {
		session.CurrentToolID = fmt.Sprintf("call_%d_%d_%s", session.ID, session.GetCurrentMessageID(), call.ID)
		if err := tools.ExecToolOnHook(session, call.Name, call.Parameters, call.ID); err != nil {
			return err
		}
	}
	return nil
}

// toolCallLoopThreshold 相同工具调用循环触发阈值：连续 N 次完全一致
// （name + 参数）的工具调用判定为循环，注入纠正消息打断而非继续执行。
//
// 阈值 16（用户 2026-10-25 定）：同样的 read 可能因为「首次给大纲、再次给全文」
// 而需要连续调用；工具参数微调（分页、行号、tail 行数）也常常是正常试探。
// 3 次过于激进，会在模型合理重读时误判。
const toolCallLoopThreshold = 16

// toolCallLoopMaxHistory 循环检测回溯的带工具调用 assistant 消息条数上限。
// 必须 >= toolCallLoopThreshold-1，否则永远凑不够连续次数、检测形同虚设。
const toolCallLoopMaxHistory = 20

// shellNumRe 归一化命令中的数字 token，覆盖改 tail -n 行数 / 超时秒数等微调重试。
var shellNumRe = regexp.MustCompile(`\d+`)

// normalizeShellCommand 归一化 shell 命令用于循环签名：数字 token 统一替换为 #，
// 连续空白压缩为单空格。使"同一测试命令仅 tail -n 行数不同"的重复调用签名一致
// （AI 陷入循环时常通过改 tail -n 等数字绕过精确匹配）。
func normalizeShellCommand(cmd string) string {
	s := shellNumRe.ReplaceAllString(cmd, "#")
	return strings.Join(strings.Fields(s), " ")
}

// extractToolCallString 从参数指针提取字符串值（nil / 非字符串返回 ""）。
func extractToolCallString(p *any) string {
	if p == nil {
		return ""
	}
	if s, ok := (*p).(string); ok {
		return s
	}
	return ""
}

// toolCallSignature 计算工具调用的稳定签名（name + 规范化参数），用于循环检测。
//   - run 工具：仅用「归一化后的 command」作签名——reason/type/sandbox/timeout 等
//     每次都会变化的噪音参数不参与比较，shell 命令做数字归一化。这样 AI 反复运行
//     同一测试命令、只改 reason 文案或 tail -n 行数时，签名仍一致，可被识别为循环。
//     wait 的 command 是后台 runid（唯一标识）、sleep 的 command 是秒数，均用精确值
//     避免不同后台任务/不同等待秒数被误判。
//   - 其他工具：参数 map 按键排序序列化（stdjson 对 map 自动排序键），精确匹配。
//     序列化失败返回 ""（该调用不参与循环判定，保守不误伤）。
func toolCallSignature(t ToolCall) string {
	if t.Name == "run" {
		runType := extractToolCallString(t.Parameters["type"])
		cmd := extractToolCallString(t.Parameters["command"])
		switch runType {
		case "wait", "sleep":
			return "run:" + runType + "|" + cmd
		default: // shell
			return "run|" + normalizeShellCommand(cmd)
		}
	}
	params, err := stdjson.Marshal(t.Parameters)
	if err != nil {
		return ""
	}
	return t.Name + "|" + string(params)
}

// sameToolCalls 判断两次工具调用列表是否完全一致（数量相同且逐个 name+参数相同）。
func sameToolCalls(a, b []ToolCall) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if toolCallSignature(a[i]) != toolCallSignature(b[i]) {
			return false
		}
	}
	return true
}

// detectToolCallLoop 检测相同工具调用循环：本次调用与最近连续
// toolCallLoopThreshold-1 条带工具调用的 assistant 消息完全一致时判定循环。
// 命中返回本次被命中的调用列表（供注入警告配对），否则返回 nil。
// 任何查询/解析异常都保守返回 nil（不打断正常多轮工具调用）。
func detectToolCallLoop(session *storageStructs.Chats, toolCallingJSON string) []ToolCall {
	tools, err := ParseToolsFromJSON(toolCallingJSON)
	if err != nil || len(tools) == 0 || session.DB == nil {
		return nil
	}
	// 生命周期工具（activate_agent / deactivate_agent）不参与循环检测：它们的结果
	// 每次都会改变会话状态（切换/清理当前代理），不是"重复且无进展"的调用。
	// 尤其 deactivate_agent 是 goal-check 打回的唯一通道——被跳过执行会留下
	// 无法清除的校验代理，loop 会不断重启校验轮（goal 会话不受 MaxCallCount
	// 限制，表现为永久卡死）。
	for _, t := range tools {
		if isAgentLifecycleTool(t.Name) {
			return nil
		}
	}
	var msgs []storageStructs.Messages
	if err := storageStructs.OnActiveBranch(session.DB, session.ID).
		Where("type = ? AND tool_calling_json_string != ''", storageStructs.MessagesRoleAgent).
		Order("id DESC").Limit(toolCallLoopMaxHistory).Find(&msgs).Error; err != nil {
		return nil
	}
	count := 0
	for _, m := range msgs {
		prev, err := ParseToolsFromJSON(m.ToolCallingJSONString)
		if err != nil || len(prev) == 0 || !sameToolCalls(tools, prev) {
			break
		}
		count++
		if count >= toolCallLoopThreshold-1 {
			break
		}
	}
	if count < toolCallLoopThreshold-1 {
		return nil
	}
	return tools
}

// injectToolCallLoopWarning 写入 role:tool 循环警告消息（格式与 Solver 工具结果一致，
// 保证 build 回放时与 assistant 的 tool_call 正确配对）。警告表明该工具调用已连续重复
// 执行且结果未变，引导模型停止重复、改用其他策略。该消息落库，模型在下一轮可见。
func injectToolCallLoopWarning(session *storageStructs.Chats, calls []ToolCall) error {
	if session.DB == nil {
		return errors.New("db not initialized")
	}
	items := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		items = append(items, map[string]any{
			"name": c.Name,
			"id":   c.ID,
			"return": fmt.Sprintf(
				`{"success":false,"error":"[System] Tool call loop detected: you have called %s with the same arguments %d times consecutively and the result has not changed. Stop repeating this call and take a different approach instead."}`,
				c.Name, toolCallLoopThreshold),
		})
	}
	buf, err := stdjson.Marshal(items)
	if err != nil {
		return err
	}
	return storageStructs.AppendMessage(session.DB, &storageStructs.Messages{
		ChatID:  session.ID,
		Delta:   string(buf),
		Type:    storageStructs.MessagesRoleTool,
		AgentID: &session.CurrentAgentID,
	})
}

// ExecuteToolCalls 执行工具调用并持久化结果。
// 流程：设置状态为 ToolCalling → 逐工具执行 OnHook → 通过 Solver 解析并保存工具响应 → 恢复 Idle 状态。
// 任一环节失败都会回滚到 Idle 并返回错误。
func ExecuteToolCalls(session *storageStructs.Chats, toolCallingJSON string) (ok bool, err error) {
	if toolCallingJSON == "" {
		return true, nil
	}
	if session.DB == nil {
		return true, errors.New("db not initialized")
	}
	// 错误返回时状态必然回到 Idle（P1-18/F3）：此前 JSON 反序列化等早期 return
	// 会把会话永久留在 WaitApprove/ToolCalling，客户端状态机卡死、后续请求无法开始。
	defer func() {
		if err == nil {
			return
		}
		switch session.GetState() {
		case state.StateWaitApprove, state.StateToolCalling:
			if saveErr := session.SaveState(state.StateIdle); saveErr != nil {
				logger.Warn("failed to reset state after tool execution error: %v", saveErr)
			}
		}
	}()
	// activate_agent / deactivate_agent 必须独占一次响应：它们切换共享的会话
	// 生命周期状态，与其它调用（包括另一个生命周期调用）同批执行时，激活/停用
	// 顺序与子代理回传内容都不确定。这里不执行任何工具，只把英文纠正提示作为
	// role:tool 结果写回，模型下一轮会看到并改为单独调用或使用 workflow。
	if parallelCalls, lifecycleTool, err := detectParallelAgentLifecycle(toolCallingJSON); err != nil {
		return true, err
	} else if len(parallelCalls) > 0 {
		if err := injectParallelAgentLifecycleError(session, parallelCalls, lifecycleTool); err != nil {
			return true, err
		}
		logger.Warn("chat %d mixed %s with %d other tool call(s), rejecting the batch",
			session.ID, lifecycleTool, len(parallelCalls)-1)
		if saveErr := session.SaveState(state.StateIdle); saveErr != nil {
			return true, saveErr
		}
		return true, nil
	}
	// 相同工具调用循环检测：AI 已连续多次以相同参数调用同一工具且结果未变时，
	// 注入纠正消息打断（不执行工具），避免无限循环重试。此机制优先于一切执行逻辑，
	// 任何非循环的正常工具调用不受影响。
	if loopCalls := detectToolCallLoop(session, toolCallingJSON); len(loopCalls) > 0 {
		if err := injectToolCallLoopWarning(session, loopCalls); err != nil {
			return true, err
		}
		logger.Warn("tool call loop detected in chat %d: %d identical %s call(s), injecting loop warning and skipping execution",
			session.ID, len(loopCalls), loopCalls[0].Name)
		if saveErr := session.SaveState(state.StateIdle); saveErr != nil {
			return true, saveErr
		}
		return true, nil
	}
	if saveErr := session.SaveState(state.StateToolCalling); saveErr != nil {
		return true, saveErr
	}
	if err := ApplyToolOnHooks(session, toolCallingJSON); err != nil {
		return true, err
	}

	// 执行前把每个工具调用的最终展示内容作为 pending 状态广播出去。
	// 背景：流式阶段的状态包按 100ms 限流，最后一个预览可能被跳过；SendRequest 进入
	// WaitApprove 前还会 ClearToolCalling 清掉它。自动审批直接执行时，客户端在最后一个
	// 工具调用开始执行前收不到它的状态包，只能等执行完凭空出现 completed。
	// 这里用 peek（不消费最终条目）先补一条 status=pending 的状态包，执行完成后
	// TakeFinalToolCallingWithIDs 仍能照常广播 completed。
	if pendingCtx, pendingTyp, _, _ := session.SnapshotFinalToolCallingWithIDs(); len(pendingCtx) != 0 {
		for id, val := range pendingCtx {
			session.PushToolCallPending(id, pendingTyp[id], val)
		}
	}

	solver := response.NewSolver(session.DB, session)
	var calls []struct {
		Name       string          `json:"name"`
		ID         string          `json:"id"`
		Parameters map[string]*any `json:"parameters"`
	}
	if err := stdjson.Unmarshal([]byte(toolCallingJSON), &calls); err != nil {
		return true, err
	}
	// 每个调用必须带各自独立的 Index：NativeToolCallAccumulator 以 index 为键维护
	// 单次调用的流式状态（nativeCallState）。若全部沿用零值 index，一轮中的多个调用会
	// 塌缩到同一个 state——首个调用 finalized 之后，后续调用在 AddDelta 里命中
	// "已 finalize" 分支被静默丢弃：既不执行 PostHook 也不产生 role:tool 结果。
	// 表现即"同一轮发起多个工具调用时只有第一个生效"（如并行读取多个文件只成功一个），
	// 且 assistant 的 tool_calls 缺少配对结果，严格校验的 Provider 会直接 400。
	for i, call := range calls {
		parameters := call.Parameters
		if parameters == nil {
			parameters = make(map[string]*any)
		}
		arguments, err := stdjson.Marshal(parameters)
		if err != nil {
			return true, err
		}
		if err := solver.AddNativeToolCallDelta([]structs.StreamToolCall{{
			Index: i,
			ID:    call.ID,
			Function: &structs.StreamToolCallFunc{
				Name:      call.Name,
				Arguments: string(arguments),
			},
		}}); err != nil {
			return true, err
		}
	}
	ok, _, _, err = solver.DoneToken()
	if saveErr := session.SaveState(state.StateIdle); saveErr != nil {
		return ok, saveErr
	}
	return ok, err
}

// toolCallTerminatedPlaceholder 与 build.toolCallTerminatedMsg 语义相同的占位结果文本。
// splitMultiToolCalls 拆分多工具调用历史时，若某调用缺失对应结果则补占位，
// 保证拆分出的每条 assistant 都有响应。
const toolCallTerminatedPlaceholder = "[Tool call terminated] This call was cancelled before execution and did not run."

// toolResultContinuePrompt 工具结果回放后请求若以 role:"tool" 消息结尾时，
// SendRequest 追加的收尾 user 消息内容（受模型级 EnableTrailingUserMessage 开关控制）。
// 30881 转换代理 / DeepSeek 兼容端点要求请求以 user 消息结尾（否则 400
// "The content[].thinking in the thinking mode must be passed back to the API"，
// 文案误导，实为结尾消息类型校验）。该消息仅存在于本次请求，不写入数据库。
const toolResultContinuePrompt = "[Tool call results are complete. Please continue with the next step.]"

// emptyAssistantToolCallContent 拆分多工具调用历史时，拆分出的后续 assistant 消息
// 使用该占位正文。Anthropic 校验拒绝空 text content block，故不能留空串；此占位
// 同时向模型表明该消息仅承载工具调用结构。
const emptyAssistantToolCallContent = "[tool call]"

// splitMultiToolCalls 把"一个 assistant 携带多个 tool_calls + 多条 role:tool 结果"的历史
// 重排为"逐条 assistant(单 tool_call) + 紧邻对应结果"的形式。
//
// 背景：部分 OpenAI→Anthropic 转换代理会把每条 role:tool 消息逐条转换为独立的
// user(tool_result) 消息。Anthropic 校验要求每条 tool_use 块必须在紧邻的下一条消息中
// 找到对应 tool_result——因此 assistant 一次携带多个 tool_calls 时，除第一个外其余
// tool_use 都会在校验中缺失，报错形如：
//
//	"`tool_use` ids were found without `tool_result` blocks immediately after: call_xx_..."
//
// 拆分后每条 assistant 只带一个 tool_call，其后紧邻该调用的结果（真实结果按 id 匹配，
// 缺失则补终止占位），任意转换策略（逐条/合并）均可正确配对，同时顺带修复了
// 占位结果排在真实结果之前导致的顺序错乱。
func splitMultiToolCalls(messages []structs.Message) []structs.Message {
	out := make([]structs.Message, 0, len(messages))
	for i := 0; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role != structs.RoleAssistant || len(msg.ToolCalls) <= 1 {
			out = append(out, msg)
			continue
		}
		// 收集该 assistant 之后连续的 role:tool 结果消息（占位/真实均在内）
		j := i + 1
		var tools []structs.Message
		for j < len(messages) && messages[j].Role == structs.RoleTool {
			tools = append(tools, messages[j])
			j++
		}
		consumed := make([]bool, len(tools))
		for k, tc := range msg.ToolCalls {
			m := msg
			m.ToolCalls = []structs.StreamToolCall{tc}
			if k > 0 {
				// 后续拆分出的 assistant 不重复正文，只保留 tool_call 结构；
				// 正文用非空占位（Anthropic 校验拒绝空 text block，不能用空串）。
				// 注意：不能清空 ReasoningContent——thinking 模式下拆分出的每条 assistant 都必须
				// 携带 reasoning_content（OpenAI）/ content[].thinking 块（Anthropic），否则转换代理
				// 报 400 "The content[].thinking in the thinking mode must be passed back to the API"。
				// 若原始消息未开启 thinking（ReasoningContent 为 nil），拆分后保持 nil 即可。
				m.Content = emptyAssistantToolCallContent
			}
			out = append(out, m)
			// 为该调用按 id 匹配对应结果（不依赖原始顺序，规避占位错位）
			found := false
			for ti, tm := range tools {
				if consumed[ti] || tm.ToolCallID == "" {
					continue
				}
				if tm.ToolCallID == tc.ID {
					out = append(out, tm)
					consumed[ti] = true
					found = true
					break
				}
			}
			if !found {
				out = append(out, structs.Message{
					Role:       structs.RoleTool,
					Content:    toolCallTerminatedPlaceholder,
					ToolCallID: tc.ID,
				})
			}
		}
		i = j - 1 // 跳过已处理的 tool 结果
	}
	return out
}

// solverDoneToken 调用响应解析器的收尾方法（DoneToken）。抽成包级变量以便测试
// 注入收尾错误，覆盖"收尾失败时未 flush 的尾部仍必须先落库"的路径。
var solverDoneToken = func(s *response.Solver) (bool, string, string, error) {
	return s.DoneToken()
}

// SendRequest 发送 LLM 请求并处理流式响应。
// 流程：设置状态 → 构建请求体 → 发送请求 → 流式解析 → 持久化 → 处理工具调用。
// token 使用阈值刷写策略（每 256 字符批量写库）平衡实时性与 I/O 性能。
// 返回的 bool 值表示是否还有后续工具调用需要处理。
func SendRequest(ctx context.Context, session *storageStructs.Chats, callback func(string, string, uint64, structs.Usage, *string) error) (finish bool, err error) {
	session.SetState(state.StateWaiting)
	session.TemporyDataOfRequest = make(map[string]any)
	session.SetToolState(0)
	db := session.DB

	// P1-18/F3：错误返回时状态必须回到 Idle。
	// 此前 model-not-found、占位行 Create 失败、build.Build 失败、请求错误/取消等
	// 直接 return 会把 State 永久留在 Waiting/GeneratingPrompt/Requesting/Reciving，
	// 客户端状态机卡死（例如 background 会话释放会一直判定"仍在处理"而拒绝释放）。
	// 只在"进行中"状态上复位，不覆盖 WaitApprove（有待审批工具，见下方有意设置）
	// 与 ToolCalling（工具执行中，由 ExecuteToolCalls 管理）。ToolState 一并复位。
	defer func() {
		if err == nil {
			return
		}
		switch session.GetState() {
		case state.StateWaiting, state.StateGeneratingPrompt, state.StateRequesting, state.StateReciving:
			session.SetToolState(0)
			if saveErr := session.SaveState(state.StateIdle); saveErr != nil {
				logger.Warn("failed to reset session state to idle after request error: %v", saveErr)
			}
		}
	}()

	// 确定使用的模型 ID：优先使用子代理配置的模型，否则使用会话最后选择的模型
	modelID := session.EffectiveModelID()
	modelCfg, ok := config.For(session.Root).Model.Models[int32(modelID)]
	if !ok {
		return true, errors.New("model not found")
	}
	logger.Info("SendRequest: using model %s (ID: %d)", modelCfg.ModelName, modelID)

	// var agentConfig *cfgStruct.AgentConfig = nil
	// if agentID != "" {
	// 	agentConfig, err = getAgentConfig(agentID)
	// 	if err != nil {
	// 		return nil, err
	// 	}
	// }

	// 统一使用原生 tool_calls 解析器；原生调用增量通过 Delta.ToolCalls 回放。
	solver := response.NewSolver(db, session)
	agent := session.CurrentAgentID
	// 在数据库中创建一条空的 Messages 记录作为本次请求的占位符
	// 后续流式响应内容会逐步更新该记录的各个字段
	reqObj := storageStructs.Messages{
		ChatID:        session.ID,
		AgentID:       &agent,
		Delta:         "",
		ThinkingDelta: "",
		Type:          storageStructs.MessagesRoleAgent,
		ModelID:       modelID,
		ModelName:     modelCfg.ModelName,
	}
	if err := storageStructs.AppendMessage(db, &reqObj); err != nil {
		return true, err
	}

	// session.CurrentMessageID 用于后续工具调用关联到本次消息
	session.SetCurrentMessageID(reqObj.ID)

	var gDelta strings.Builder
	var gThinkingDelta strings.Builder
	msgID := reqObj.ID
	// tokenFlushThreshold 定义了把流式增量落进追加日志的阈值（256 字符）。
	// 每收到一个 token 就写库会造成严重 I/O 瓶颈，累积到阈值再写一次可以摊薄
	// 事务开销，同时保证进程被异常 kill 时最多只丢最后不足阈值的一小段。
	//
	// 内容列不再随流式过程反复整列 UPDATE：那样每次都要整行重写，长度 n 的响应
	// 总写入量是 O(n²/阈值)（700 KiB 响应约 1 GB 级行重写 + 同量 WAL）。现在：
	//   - 正文/思考在内存里用 strings.Builder 累积（零拷贝增长，随时可用）；
	//   - 每满阈值只把**新增片段**插一行 stream_chunks（写入量与增量成正比）；
	//   - 收尾时在一个事务里写入最终内容并删掉日志；
	//   - 被强杀时残留的日志由 storage.InitDB 在下次打开数据库时合并回消息行，
	//     因此被 kill 的会话仍然带着最后收到的 history。
	const tokenFlushThreshold = 256
	journal := storageStructs.NewStreamJournal(db, msgID, tokenFlushThreshold)
	defer journal.Close()

	// Usage 信息
	var promptUsage uint32
	var completionUsage uint32
	var totalUsage uint32
	var cachedUsage uint32

	var finishReason string
	// phase 本轮响应的消息阶段（GPT/Codex 系 API 的 phase 字段，如 commentary / final_answer）。
	// 由流式增量捕获、原样落库；是否随历史回放由模型级 EnablePhase 控制（见 build 层）。
	var phase string

	// pushFinalUsage 向客户端推送当前累积的最终 usage（幂等，失败仅告警）。
	// 流式过程每 chunk 已带 usage 推送，此函数供流结束后的最终兜底，
	// 覆盖纯 usage 帧、WaitApprove、取消与错误等不再走常规最终 callback 的路径，
	// 保证每次请求完毕客户端都能收到一次完整的 usage_update。
	pushFinalUsage := func() {
		if err := callback("", "", msgID, structs.Usage{
			PromptTokens:     promptUsage,
			CompletionTokens: completionUsage,
			TotalTokens:      totalUsage,
			CachedTokens:     cachedUsage,
		}, &session.CurrentAgentID); err != nil {
			logger.Warn("push final usage: %v", err)
		}
	}

	// 全局 token 用量统计与最终 usage 推送：defer + 标志位保证所有 return 路径
	// 至多累计一次并至多推送一次最终 usage，
	// 并跳过模型不存在/构建失败等不应计数的路径。
	var usageRecorded bool
	defer func() {
		if usageRecorded {
			stats.AddUsage(modelID, modelCfg.ModelName, promptUsage, completionUsage, cachedUsage)
			pushFinalUsage()
		}
	}()

	// solveFunc 是 SimpleOpenAIRequest 的回调函数，每次收到流式响应体时调用。
	// 内部处理：增量解析 token → 累积内容 → 达到阈值时写库 → 实时推送到 UI
	solveFunc := func(body structs.ChatCompletionResponse) error {
		if session.GetState() == state.StateRequesting {
			session.SetState(state.StateReciving)
		}
		// 先累积 token 用量：OpenAI/DeepSeek 在流末尾发送 choices 为空的纯 usage 帧，
		// 必须在 choices==0 提前返回之前处理，否则用量统计恒为 0、自动压缩永不触发。
		if body.Usage != nil {
			promptUsage = max(promptUsage, body.Usage.PromptTokens)
			completionUsage = max(completionUsage, body.Usage.CompletionTokens)
			totalUsage = max(totalUsage, body.Usage.TotalTokens)
			// 兜底：部分 OpenAI 兼容代理不返回 total_tokens，用 prompt+completion 补全，
			// 避免客户端 usage_update 的 used 恒为 0、自动压缩判断失效。
			totalUsage = max(totalUsage, promptUsage+completionUsage)
			cachedUsage = max(cachedUsage, body.Usage.CachedTokens)
			cachedUsage = max(cachedUsage, body.Usage.DeepseekCachedToken)
			// OpenAI 标准嵌套（OpenRouter/CCR 等网关透传 Anthropic usage 时填充）
			if body.Usage.PromptTokensDetails != nil {
				cachedUsage = max(cachedUsage, body.Usage.PromptTokensDetails.CachedTokens)
			}
			// CCR 等网关保留的 Anthropic 原生计费明细
			if body.Usage.BillingUsage != nil && body.Usage.BillingUsage.ClaudeUsage != nil {
				cachedUsage = max(cachedUsage, body.Usage.BillingUsage.ClaudeUsage.CacheReadInputTokens)
			}
		}
		if len(body.Choices) > 0 && body.Choices[0].FinishReason != "" {
			finishReason = body.Choices[0].FinishReason
		}
		if len(body.Choices) == 0 {
			return nil
		}
		// phase 捕获（GPT/Codex 系 API）：同一轮响应里取最后一次非空值——
		// 先以 commentary 叙述过程、最后以 final_answer 收尾时记 final_answer；
		// 只叙述就停下（提前收尾）时记 commentary。原样落库，回放时按模型开关回传。
		if p := body.Choices[0].Delta.Phase; p != "" {
			phase = p
		}
		// 原生 tool_calls 增量处理
		if len(body.Choices[0].Delta.ToolCalls) > 0 {
			if err := solver.AddNativeToolCallDelta(body.Choices[0].Delta.ToolCalls); err != nil {
				return err
			}
		}
		// 调用 solver 解析 token（仅正文与 <think>；工具调用由上面的原生增量通道处理）
		delta, thinkingDelta, err := solver.AddToken(body.Choices[0].Delta.Content, stringDefault(body.Choices[0].Delta.ReasoningContent))
		gDelta.WriteString(delta)
		gThinkingDelta.WriteString(thinkingDelta)
		if err != nil {
			return err
		}
		// 达到阈值时把**新增片段**追加进崩溃恢复日志（不重写内容列）
		if err := journal.Write(delta, thinkingDelta); err != nil {
			return err
		}
		// 回调函数将增量内容实时推送到 UI 界面（通过 Callback）
		if err := callback(delta, thinkingDelta, msgID, structs.Usage{
			PromptTokens:     promptUsage,
			CompletionTokens: completionUsage,
			TotalTokens:      totalUsage,
			CachedTokens:     cachedUsage,
		}, &session.CurrentAgentID); err != nil {
			return err
		}
		return nil
	}

	session.SetState(state.StateGeneratingPrompt)
	logger.Debug("SendRequest: generating prompt for chat %d", session.ID)
	// 快照本次请求携带的一次性 system 通知（build.Build 只读取、不消费）：
	// 请求成功后再清除；失败时保留，供调用方重试时重新构建进请求。
	pendingSystemPrompt := session.SystemPrompt
	obj, err := build.Build(db, session)
	if err != nil {
		// 构建失败时删除占位消息，避免空 assistant 消息残留 DB 污染后续上下文
		if delErr := storageStructs.DeleteMessage(db, msgID); delErr != nil {
			logger.Error("delete placeholder message %d: %v", msgID, delErr)
		}
		return true, err
	}

	// 留日志
	// 生成json
	var buf bytes.Buffer
	encoder := stdjson.NewEncoder(&buf)
	encoder.SetIndent("", "    ")
	encoder.SetEscapeHTML(false)
	err = encoder.Encode(obj)
	if err == nil {
		logger.Debug("[request body] %s", buf.String())
	}

	session.SetState(state.StateRequesting)

	// 历史回放兼容（可选）：拆分一个 assistant 携带多个 tool_calls 的消息为逐条
	// "单 tool_call + 对应结果"形式，保证 OpenAI→Anthropic 转换代理下每条 tool_use
	// 都能在紧邻下一条消息找到 tool_result（否则多工具调用历史会触发 400 校验错误）。
	// 默认关闭；仅对会逐条转换 role:tool 消息的代理开启（模型级 EnableToolCallingCompat）。
	if modelCfg.ProviderSpecificConfig.EnableToolCallingCompat {
		obj.Messages = splitMultiToolCalls(obj.Messages)
	}

	// 收尾消息兼容（可选）：请求不能以 role:"tool"（tool_result）消息结尾——工具执行后
	// 自动继续时历史最后一条通常是工具结果，部分 OpenAI→Anthropic 转换代理会拒绝此类
	// 请求并 400 "The content[].thinking in the thinking mode must be passed back to the API"
	// （文案误导，实为结尾消息类型校验——追加 user 收尾即通过，与 thinking 字段无关）。
	// 末尾补一条 user 消息触发模型继续；该消息仅存在于本次请求，不写入数据库。
	// 默认关闭；仅对会拒绝 tool_result 结尾的代理开启（模型级 EnableTrailingUserMessage）。
	if modelCfg.ProviderSpecificConfig.EnableTrailingUserMessage {
		if n := len(obj.Messages); n > 0 && obj.Messages[n-1].Role == structs.RoleTool {
			obj.Messages = append(obj.Messages, structs.Message{
				Role:    structs.RoleUser,
				Content: toolResultContinuePrompt,
			})
		}
	}

	// 创建安全 key 上下文引擎：请求出站脱敏 + 响应流式还原（未启用时返回 nil，零行为变化）
	eng := mask.NewEngineFor(session.DB, config.For(session.Root))

	// 向 LLM 发送请求，solveFunc 会在每个流式 chunk 到达时被调用
	requestErr := SimpleOpenAIRequest(ctx, modelCfg.ProviderURL, modelCfg.ProviderKey, modelCfg.ModelID, *obj, eng, solveFunc,
		RequestOptions{OpencodeSession: build.OpencodeSessionID(modelCfg, session.ID)})

	// 请求已发出：无论后续正常完成、工具调用预解析、用户取消或其他错误，都算一次真实对话调用——本次 token 花费计入总库
	// 还是 native/legacy 格式打回，都算一次真实对话调用——本次 token 花费计入总库
	// 并向客户端推送最终 usage。请求未真正发出的失败（连接失败/非200/marshal 失败）
	// 时 promptUsage 等全为 0，stats.AddUsage 内部忽略全 0，不会产生记录。
	usageRecorded = true

	// 一次性 system 通知已随请求成功送达 → 消费；请求失败则保留给重试。
	// 比较字符串而非直接清空，避免丢掉请求期间新排队的通知。
	if requestErr == nil && session.SystemPrompt == pendingSystemPrompt {
		session.SystemPrompt = ""
	}

	isCancel := requestErr != nil && errors.Is(requestErr, context.Canceled)

	// 取消时在 goroutine 中异步完成最后一批内容的持久化，然后立即返回
	// goroutine 中加 recover() + context.Done() 保护，防止 DB 已关闭时 panic
	if isCancel {
		// 取消时仍要异步完成最后一批内容的持久化。
		// 用 WaitGroup 等待写库完成后再返回，保证内容不因进程/DB 提前关闭而丢失；
		// goroutine 内加 recover 防护 DB 已关闭时可能出现的 panic。
		var wg sync.WaitGroup
		wg.Add(1)
		go func(msgID uint64, finalDelta, finalThinkingDelta, toolCallingJSON string,
			promptUsage, completionUsage, totalUsage, cachedUsage uint32, phase string) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("cancel persist goroutine recovered: %v", r)
				}
			}()
			_, delta, thinkingDelta, _ := solverDoneToken(solver)
			fd := finalDelta + delta
			ftd := finalThinkingDelta + thinkingDelta
			if fd == "" && ftd == "" && toolCallingJSON == "" {
				// 取消时一个字都没收到：删除空 assistant 占位行，
				// 否则 summary/历史回放会带上一条空 assistant 消息。
				if err := storageStructs.DeleteMessage(db, msgID); err != nil {
					logger.Error("cancel delete empty placeholder: %v", err)
				}
				return
			}
			// 收尾：一次写入最终内容并删掉追加日志（单事务）。旧实现要拿
			// 「最后一次刷写的长度」判断是否还有新内容，现在内容列只在收尾写一次，
			// 这个判断连同 lastFlush* 一起不需要了。
			if err := storageStructs.FinalizeStreamMessage(db, msgID, &storageStructs.StreamFinal{
				Delta:            fd,
				ThinkingDelta:    ftd,
				Phase:            phase,
				PromptTokens:     promptUsage,
				CompletionTokens: completionUsage,
				TotalTokens:      totalUsage,
				CachedTokens:     cachedUsage,
			}); err != nil {
				logger.Error("cancel persist final content: %v", err)
			}
			if toolCallingJSON != "" {
				if err := db.Model(&storageStructs.Messages{}).Where("id = ?", msgID).Update("tool_calling_json_string", toolCallingJSON).Error; err != nil {
					logger.Error("cancel persist tools origin: %v", err)
				}
			}
		}(msgID, gDelta.String(), gThinkingDelta.String(), solver.GetToolsOrigin(),
			promptUsage, completionUsage, totalUsage, cachedUsage, phase)
		wg.Wait()
		return true, requestErr
	}

	// 非取消路径（正常完成 或 其他错误）：同步持久化
	ok, delta, thinkingDelta, solverErr := solverDoneToken(solver)
	// 先把 DoneToken 返回的尾部增量并入累积缓冲，再判断收尾错误：
	// 未达刷写阈值的内容只能从这里落库，提前 return 会永久丢掉这段正文。
	gDelta.WriteString(delta)
	gThinkingDelta.WriteString(thinkingDelta)
	tools := solver.GetTools()
	// 处理响应：无内容且无工具调用时删除占位消息记录
	if gDelta.String() == "" && gThinkingDelta.String() == "" && len(tools) == 0 {
		// 空响应时删除占位消息，不保留无意义的记录
		if err := storageStructs.DeleteMessage(db, msgID); err != nil {
			return true, err
		}
	} else {
		// 收尾：一次写入最终内容并删掉追加日志（单事务）。内容列在流式过程中
		// 不再被反复整列刷新，所以这里必须无条件写入（包括「最终为空」的情况）。
		if err := storageStructs.FinalizeStreamMessage(db, msgID, &storageStructs.StreamFinal{
			Delta:            gDelta.String(),
			ThinkingDelta:    gThinkingDelta.String(),
			Phase:            phase,
			PromptTokens:     promptUsage,
			CompletionTokens: completionUsage,
			TotalTokens:      totalUsage,
			CachedTokens:     cachedUsage,
		}); err != nil {
			return true, err
		}
		// 保存工具调用的原始 JSON 字符串，用于后续审批和执行。
		// 收尾失败时工具调用可能不完整，保持原有的"不落库"语义。
		if solverErr == nil {
			if err := db.Model(&storageStructs.Messages{}).Where("id = ?", msgID).Update(
				"tool_calling_json_string", string(solver.GetToolsOrigin()),
			).Error; err != nil {
				return true, err
			}
		}
	}

	if solverErr != nil {
		return true, solverErr
	}

	// 请求发生其他错误时，内容已持久化完毕，只需将错误向上传递
	if requestErr != nil {
		return true, requestErr
	}

	// 协议已明确结束且没有工具调用时，不应依赖 solver 的内部状态继续请求。
	// solver 的 ok 仅表示解析器是否发现工具，不能替代 finish_reason。
	if len(tools) == 0 && finishReason != "" && finishReason != "tool_calls" && finishReason != "function_call" {
		// 对未知但非工具调用的结束原因也按终态处理，避免兼容层新增原因时静默续环。
		ok = true
	}
	if len(tools) == 0 && (finishReason == "tool_calls" || finishReason == "function_call") {
		return true, ErrIncompleteToolCalls
	}

	// 有工具调用时转入审批等待状态，暂停回复处理直到用户或自动规则做出决定
	if len(tools) > 0 {
		// 清空流式增量阶段可能被限流跳过的最后残留（最后一次 OnHook 写但未广播）。
		// 审批展示走 DB 的 tool_calling_json_string，审批通过后 ExecuteToolCalls 会重新写入。
		session.ClearToolCalling()
		// 有意保留的中间态：等待审批期间不得被 F3 的错误复位逻辑覆盖
		if saveErr := session.SaveState(state.StateWaitApprove); saveErr != nil {
			return true, saveErr
		}
		return true, nil
	}
	err = callback(delta, thinkingDelta, msgID, structs.Usage{
		PromptTokens:     promptUsage,
		CompletionTokens: completionUsage,
		TotalTokens:      totalUsage,
		CachedTokens:     cachedUsage,
	}, &session.CurrentAgentID)
	if err != nil {
		return true, err
	}

	// 正常完成且无工具调用：状态回到 Idle（此前没有任何路径复位，State 停在
	// Requesting/Reciving，客户端与 background 释放判定都读到错误的"仍在处理"）。
	if saveErr := session.SaveState(state.StateIdle); saveErr != nil {
		return ok, saveErr
	}

	logger.Debug("[tool body] %s", solver.GetToolsOrigin())
	return ok, nil
}

const (
	// parallelAgentActivationError is the correction returned to the model when
	// activate_agent is mixed with other tool calls in one response.
	parallelAgentActivationError = "ActivateAgent does not support parallel execution, use workflow instead of agent."
	// parallelAgentDeactivationError is the symmetric correction for
	// deactivate_agent.
	parallelAgentDeactivationError = "DeactivateAgent does not support parallel execution, use workflow instead of agent."
)

// parallelLifecycleError returns the correction for the lifecycle tool that was
// mixed with other calls.
func parallelLifecycleError(toolName string) string {
	if toolName == "deactivate_agent" {
		return parallelAgentDeactivationError
	}
	return parallelAgentActivationError
}

// isAgentLifecycleTool reports whether name is a subagent lifecycle tool.
func isAgentLifecycleTool(name string) bool {
	return name == "activate_agent" || name == "deactivate_agent"
}

// detectParallelAgentLifecycle reports whether a response mixes an agent
// lifecycle call (activate_agent or deactivate_agent) with any other tool call
// (including another lifecycle call). Lifecycle changes mutate the shared
// session state, so such a batch cannot be executed in order. It returns every
// call in the batch and the name of the first lifecycle call so the rejection
// can be paired with each assistant tool_call.
func detectParallelAgentLifecycle(payload string) ([]ToolCall, string, error) {
	calls, err := ParseToolsFromJSON(payload)
	if err != nil {
		return nil, "", err
	}
	if len(calls) < 2 {
		return nil, "", nil
	}
	for _, call := range calls {
		if isAgentLifecycleTool(call.Name) {
			return calls, call.Name, nil
		}
	}
	return nil, "", nil
}

// injectParallelAgentLifecycleError writes one role:tool failure result per call
// in the rejected batch. Every assistant tool_call needs a matching result
// (strict providers reject unpaired calls), and the message reaches the model on
// the next round so it can retry with a lone lifecycle call or a workflow.
func injectParallelAgentLifecycleError(session *storageStructs.Chats, calls []ToolCall, lifecycleTool string) error {
	if session.DB == nil {
		return errors.New("db not initialized")
	}
	ret, err := stdjson.Marshal(map[string]any{
		"success": false,
		"error":   parallelLifecycleError(lifecycleTool),
	})
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		items = append(items, map[string]any{
			"name":   call.Name,
			"id":     call.ID,
			"return": string(ret),
		})
	}
	buf, err := stdjson.Marshal(items)
	if err != nil {
		return err
	}
	return storageStructs.AppendMessage(session.DB, &storageStructs.Messages{
		ChatID:  session.ID,
		Delta:   string(buf),
		Type:    storageStructs.MessagesRoleTool,
		AgentID: &session.CurrentAgentID,
	})
}
