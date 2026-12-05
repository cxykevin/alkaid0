package build

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/cxykevin/alkaid0/config"
	cfgStruct "github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/prompts"
	"github.com/cxykevin/alkaid0/provider/parser"
	reqStruct "github.com/cxykevin/alkaid0/provider/request/structs"
	"github.com/cxykevin/alkaid0/storage/structs"
	storageStructs "github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/tools/tools/trace"
	u "github.com/cxykevin/alkaid0/utils"
	"gorm.io/gorm"
)

const readPageSize = 20
const maxPage = 10

// maxReplayPage 历史回放与事件窗口的页数上限（readPageSize*maxReplayPage 条）。
//
// 这两个窗口必须"只增不减"：DeepSeek 等供应商的前缀缓存按请求前缀逐字节匹配，
// 窗口一旦向后滑动（丢掉最旧的消息），分歧点就落在历史第一条消息上——system 之后的
// 整段历史全部按未命中计费。实测（205 条消息、再追加一条）窗口滑动后首个差异下标=1，
// 可复用前缀只剩 system，命中率上限从 ~95% 跌到 ~20%。
//
// 上下文的真正上限是压缩阈值（CompressSize，由 usage 触发摘要），这里只需要一个
// 防病态的兜底值，因此给得足够大，让常规长会话根本碰不到它。
// 摘要与标题生成另有独立窗口（summaryWindowMessages 250 条 / titleWindowMessages 50 条）：
// 它们按需截断即可，不参与前缀稳定性。
const maxReplayPage = 100

// max_completion_tokens（最大输出 token 数）的默认值与允许区间。
// 下限来自网关对推理模型最小输出预算的要求，上限避免单次请求申请过大输出。
const (
	defaultCompletionTokens = 16384
	minCompletionTokens     = 4096
	maxCompletionTokens     = 32768
)

// completionTokenLimit 计算请求里的 max_completion_tokens：未配置（<=0）时用默认值，
// 并夹到 [minCompletionTokens, maxCompletionTokens]。
// 注意 TokenLimit 是**上下文上限**（输入+输出的总预算），不是输出上限，
// 两者互相独立，因此这里不读 TokenLimit。
func completionTokenLimit(configured int32) int {
	v := int(configured)
	if v <= 0 {
		v = defaultCompletionTokens
	}
	if v < minCompletionTokens {
		v = minCompletionTokens
	}
	if v > maxCompletionTokens {
		v = maxCompletionTokens
	}
	return v
}

// toolCallTerminatedMsg 工具调用被强行终止（无对应结果消息）时补发的占位结果内容。
// 保证 assistant 的每个 tool_call_id 都有 role:"tool" 响应，满足 OpenAI 兼容 API 校验，
// 同时让模型知道该调用未执行。
const toolCallTerminatedMsg = "[Tool call terminated] This call was cancelled before execution and did not run."

var msgRole = map[structs.MessagesRole]string{
	structs.MessagesRoleUser:        "user",
	structs.MessagesRoleAgent:       "assistant",
	structs.MessagesRoleTool:        "user",
	structs.MessagesRoleCommunicate: "user",
}

// RequestBody 构建请求
func RequestBody(chatID uint32, modelID int32, agentCode string, toolsList *[]*parser.ToolsDefine, db *gorm.DB, addSystemPrompt string, addUserPrompt string, agentCfg cfgStruct.AgentConfig, chatLn *storageStructs.Chats) (*reqStruct.ChatCompletionRequest, error) {
	// chatLn 通常是刚从库里读出的行，DB 是 gorm:"-" 的运行时字段（不会被 First 填充）。
	// 末尾落位的 trace 内容块要按 chatLn 回写注入锚点与旧端存档，缺了 DB 句柄会静默跳过，
	// 表现为块每轮都重新前移到末尾（前缀缓存白丢一轮）。这里补齐，不依赖调用方。
	if chatLn != nil && chatLn.DB == nil {
		chatLn.DB = db
	}
	cfg := config.For(chatLn.Root)
	modelConfig, err := GetModelConfigFor(cfg, modelID)
	if err != nil {
		return nil, err
	}

	response := &reqStruct.ChatCompletionRequest{}

	// 配置模型信息
	response.Model = modelConfig.ModelID
	response.Stream = true
	// 显式缓存路由键：同一会话 × 同一模型（含子代理）恒定，供 OpenAI 系网关把请求路由到同一缓存分片
	if modelConfig.ProviderSpecificConfig.EnablePromptCacheKey {
		response.PromptCacheKey = promptCacheKeyValue(chatID, modelID, agentCode)
	}
	if toolsList != nil {
		// 原生模式：工具定义通过 API tools 参数声明（而非注入提示词）
		tools := make([]reqStruct.Tool, 0, len(*toolsList))
		for _, td := range *toolsList {
			if td == nil {
				continue
			}
			schemaRaw, err := json.Marshal(ToolParametersToJSONSchema(td.Parameters))
			if err != nil {
				return nil, err
			}
			tools = append(tools, reqStruct.Tool{
				Type: "function",
				Function: reqStruct.ToolFunction{
					Name:        td.Name,
					Description: td.Description,
					Parameters:  schemaRaw,
				},
			})
		}
		response.Tools = tools
		response.ToolChoice = "auto"
	}
	if modelConfig.ProviderSpecificConfig.EnableUsage {
		response.StreamOptions = &reqStruct.ChatCompletionStreamOptions{
			IncludeUsage: true,
		}
	}
	// temperature=0 是合法的显式采样温度，仅 -1 表示"未设置"（此前 0 被一并忽略）
	if modelConfig.ProviderSpecificConfig.EnableTemperature && modelConfig.ModelTemperature != -1 {
		response.Temperature = &modelConfig.ModelTemperature
	}
	if modelConfig.ProviderSpecificConfig.EnableTopP && modelConfig.ModelTopP != -1 && modelConfig.ModelTopP != 0 {
		response.TopP = &modelConfig.ModelTopP
	}
	// max_completion_tokens：最大输出 token 数，取模型配置的 MaxCompletionTokens
	// 并夹到 [4096, 32768]。TokenLimit 是上下文上限，与输出上限无关，不参与计算。
	completionTokens := completionTokenLimit(modelConfig.MaxCompletionTokens)
	response.MaxCompletionTokens = &completionTokens
	if modelConfig.ProviderSpecificConfig.EnableDeepseekThinking {
		if modelConfig.EnableThinking {
			response.Thinking = &reqStruct.ChatCompletionThinkingType{
				Type: "enabled",
			}
		} else {
			response.Thinking = &reqStruct.ChatCompletionThinkingType{
				Type: "disabled",
			}
		}
	}
	if modelConfig.ProviderSpecificConfig.EnableReasoningEffort {
		reasoning := chatLn.ReasoningEffort
		if reasoning == "" {
			reasoning = "unset"
		}
		if reasoning != "unset" {
			response.ReasoningEffort = &reasoning
		}
	}

	// 预扫描：收集回放范围内
	//   toolCallIDs    — 所有 assistant 工具调用 id（用于工具结果配对，丢弃孤立幽灵结果）
	//   resultIDs      — 所有工具结果 id（用于判断哪些调用结果缺失、需补终止占位）
	// 回放是倒序查询 + PushFront，结果消息先于其 assistant 被处理，无法边扫边配，
	// 因此在主循环前先倒序分页扫描一次。截断点（Summary）之后的所有工具调用轮次
	// 全部完整回放 tool_calls 结构——同一条消息的渲染不再随轮次推移变化，
	// 前缀缓存才不被破坏。id 全局唯一、结果紧跟调用，不会误配。
	// 与主循环一致：遇到 summary（历史截断点）即停止。
	var toolCallIDs, resultIDs map[string]struct{}
	toolCallIDs = make(map[string]struct{})
	resultIDs = make(map[string]struct{})
scan:
	for offsetPage := range maxReplayPage {
		var obj []structs.Messages
		if agentCode == "" {
			if err := structs.OnActiveBranch(db, chatID).
				Where("`agent_id` = \"\" OR `agent_id` IS NULL").
				Order("id DESC").Offset(offsetPage * readPageSize).Limit(readPageSize).Find(&obj).Error; err != nil {
				return nil, err
			}
		} else {
			if err := structs.OnActiveBranch(db, chatID).
				Where("`agent_id` = ?", agentCode).
				Order("id DESC").Offset(offsetPage * readPageSize).Limit(readPageSize).Find(&obj).Error; err != nil {
				return nil, err
			}
		}
		if len(obj) == 0 {
			break
		}
		for _, v := range obj {
			if v.Summary != "" {
				break scan
			}
			if v.Type == structs.MessagesRoleTool {
				results, err := parseStoredToolResults(v.Delta)
				if err == nil {
					for _, r := range results {
						if r.ID != "" {
							resultIDs[r.ID] = struct{}{}
						}
					}
				}
			} else if v.Type == structs.MessagesRoleAgent && v.ToolCallingJSONString != "" {
				calls, err := parseStoredToolCalls(v.ToolCallingJSONString)
				if err == nil {
					for _, c := range calls {
						if c.ID != "" {
							toolCallIDs[c.ID] = struct{}{}
						}
					}
				}
			}
		}
	}

	// 生成 messages
	responseDeltaList := list.New()
	// 记录每条 DB 消息记录 push 后的链表元素，供事件内容块按锚点插入（见 insertEventContentBlocks）。
	dbIDToElement := make(map[uint64]*list.Element)
	// lastRenderedMsgID 本轮实际进入请求体的最后一条消息 id（末尾落位块的注入锚点）。
	// 注意 role:tool 结果消息不登记 dbIDToElement，因此这里取"已登记消息"的最大 id：
	// findEventAnchor 会从它走到其后最后一条 role:tool，正好是列表末尾。
	var lastRenderedMsgID uint64
	exitFlag := false
	for offsetPage := range maxReplayPage {
		var obj []structs.Messages
		if agentCode == "" {
			if err := structs.OnActiveBranch(db, chatID).
				Where("`agent_id` = \"\" OR `agent_id` IS NULL").
				Order("id DESC").Offset(offsetPage * readPageSize).Limit(readPageSize).Find(&obj).Error; err != nil {
				return nil, err
			}
		} else {
			if err := structs.OnActiveBranch(db, chatID).
				Where("`agent_id` = ?", agentCode).
				Order("id DESC").Offset(offsetPage * readPageSize).Limit(readPageSize).Find(&obj).Error; err != nil {
				return nil, err
			}
		}
		if len(obj) == 0 {
			break
		}
		for _, v := range obj {
			skipMsg := false
			msg := reqStruct.Message{
				Role:    msgRole[v.Type],
				Content: "",
			}
			// 工具结果行必须先按 role:"tool" 回放，不能进入下面的 Summary 分支：
			// 历史脏数据里 Summary 可能落在工具行上，若当摘要回放就会丢掉对应的
			// tool_call 结果，API 直接以
			// "assistant with tool_calls must be followed by tool messages" 拒绝。
			// summary.go 已不再把工具行选为压缩边界，这里是纵深防御。
			if v.Type == structs.MessagesRoleTool {
				// 原生模式：工具结果按 id 拆分为多条 role:"tool" 消息，严格配对——
				// 结果 id 必须命中全部回放轮次的 assistant 工具调用集合（丢弃孤立的
				// 幽灵结果）。被终止调用的占位结果由 assistant 分支补齐。
				// PushFront 正序：多条需倒序 push。
				results, err := parseStoredToolResults(v.Delta)
				if err == nil && len(results) > 0 {
					for _, r := range slices.Backward(results) {
						if _, ok := toolCallIDs[r.ID]; !ok {
							continue
						}
						responseDeltaList.PushFront(reqStruct.Message{
							Role:       reqStruct.RoleTool,
							Content:    r.Return,
							ToolCallID: r.ID,
						})
					}
				}
				// 结果消息已按 id 拆分推送（或解析失败/全部丢弃则不推送），跳过统一 push
				continue
			}
			if v.Summary != "" {
				rendered, err := prompts.Render(prompts.SummaryWrapTemplate, struct {
					Summary string
				}{Summary: v.Summary})
				if err != nil {
					return nil, err
				}
				msg.Content = rendered
				// 压缩完成后的摘要回放：截断点消息可能是 assistant（lastMsgID 由消息顺序决定）。
				// thinking 模式下每条 assistant 消息都必须携带 reasoning_content 字段，
				// 缺失即 400 "The content[].thinking in the thinking mode must be passed back to the API"。
				// 摘要不是模型的思考产物，用空串占位；user 角色不得带该字段。
				if modelConfig.EnableThinking && msg.Role == reqStruct.RoleAssistant {
					emptyThinking := ""
					msg.ReasoningContent = &emptyThinking
				}
				exitFlag = true
			} else {
				if v.Type == structs.MessagesRoleAgent {
					// assistant 历史消息回放原生 tool_calls —— content 保留文本 Delta，
					// 工具调用解析 ToolCallingJSONString 为 msg.ToolCalls（tool_call_id + function.name/arguments），
					// 与当前轮请求的 tools 参数/响应解析同一种格式。
					msg.Role = reqStruct.RoleAssistant
					// phase 原样回放（模型级 EnablePhase，GPT/Codex 系 API）：模型靠它区分
					// "过程叙述（commentary）"与"最终答复（final_answer）"，缺失会明显掉性能
					// （看不出上一轮是否已收尾，容易干一半就停）。落库时按收到的值原样保存，这里原样回传。
					if modelConfig.ProviderSpecificConfig.EnablePhase && v.Phase != "" {
						msg.Phase = v.Phase
					}
					thinkingWrap := ""
					if modelConfig.EnableThinking {
						// thinking 模式：历史中一旦出现工具调用，此后每条 assistant 消息都必须携带
						// reasoning_content 字段（OpenAI 兼容）/ content[].thinking 块（Anthropic 兼容），
						// 空内容也须保留字段占位（空串即可通过 DeepSeek 校验），否则转换代理端
						// 报 400 "The content[].thinking in the thinking mode must be passed back to the API"。
						thinkingString := v.ThinkingDelta
						msg.ReasoningContent = &thinkingString
					} else if v.ThinkingDelta != "" {
						thinkingWrap = v.ThinkingDelta
					}
					msg.Content = v.Delta
					if thinkingWrap != "" {
						msg.Content = "<think>\n" + thinkingWrap + "\n</think>\n" + v.Delta
					}
					if v.ToolCallingJSONString != "" {
						toolCalls, err := parseStoredToolCalls(v.ToolCallingJSONString)
						if err == nil && len(toolCalls) > 0 {
							// 截断点之后的所有工具调用轮次均完整回放（带 tool_calls + 结果/终止占位），
							// 同一条消息渲染确定，前缀缓存才不被破坏。
							msg.ToolCalls = toolCalls
							// 为被终止（无对应结果消息）的调用补发占位 role:"tool" 消息，
							// 保证 assistant 的每个 tool_call_id 都有响应，满足 API 校验
							// "assistant with tool_calls must be followed by tool messages"。
							// 倒序 PushFront：占位按 toolCalls 顺序排在 assistant 之后。
							for _, c := range slices.Backward(toolCalls) {
								if c.ID == "" {
									continue
								}
								if _, ok := resultIDs[c.ID]; !ok {
									responseDeltaList.PushFront(reqStruct.Message{
										Role:       reqStruct.RoleTool,
										Content:    toolCallTerminatedMsg,
										ToolCallID: c.ID,
									})
								}
							}
						}
						// 解析失败容错为普通文本消息（Content 已保留），不中断回放
					}
					// 降级后无文本内容（纯工具调用轮次）：跳过空 assistant 消息。
					// thinking 模式下 ThinkingDelta 为空时仅保留空 reasoning_content 占位，
					// 同样跳过；有真实思考内容（非空）的消息即使无正文也保留。
					if len(msg.ToolCalls) == 0 && msg.Content == "" && (msg.ReasoningContent == nil || *msg.ReasoningContent == "") {
						skipMsg = true
					}
				} else if v.Type == structs.MessagesRoleUser {
					prompt, refers, err := replayUserContent(v.Delta, v.Refers)
					if err != nil {
						return nil, err
					}
					rendered, err := prompts.Render(prompts.UserWrapTemplate, struct {
						Prompt string
						Refers structs.MessagesReferList
					}{
						Prompt: prompt,
						Refers: refers,
					})
					if err != nil {
						return nil, err
					}
					msg.Content = rendered
				} else if v.Type == structs.MessagesRoleCommunicate {
					renderAgentID := ""
					if v.AgentID != nil {
						renderAgentID = *v.AgentID
					}
					if renderAgentID == agentCode {
						if agentCode == "" {
							agentRendered, err := prompts.Render(prompts.AgentWrapTemplate, struct {
								Prompt string
							}{
								Prompt: v.Delta,
							})
							if err != nil {
								return nil, err
							}
							msg.Content = agentRendered
						} else {
							subAgentRendered, err := prompts.Render(prompts.SubagentWrapTemplate, struct {
								Prompt string
							}{
								Prompt: v.Delta,
							})
							if err != nil {
								return nil, err
							}
							msg.Content = subAgentRendered
						}
					}
				} else if v.ThinkingDelta != "" {
					thinkingWrap := ""
					if modelConfig.EnableThinking {
						thinkingString := v.ThinkingDelta
						msg.ReasoningContent = &thinkingString
					} else {
						thinkingWrap = v.ThinkingDelta
					}
					deltaRendered, err := prompts.Render(prompts.DeltaWrapTemplate, struct {
						Thinking  string
						Delta     string
						ToolsCall string
					}{
						Thinking:  thinkingWrap,
						Delta:     v.Delta,
						ToolsCall: v.ToolCallingJSONString,
					})
					if err != nil {
						return nil, err
					}
					msg.Content = deltaRendered
				} else {
					msg.Content = v.Delta
				}
			}
			if skipMsg {
				continue
			}
			dbIDToElement[v.ID] = responseDeltaList.PushFront(msg)
			if v.ID > lastRenderedMsgID {
				lastRenderedMsgID = v.ID
			}
			if exitFlag {
				break
			}
		}
		if exitFlag {
			break
		}
	}

	// 工具结果紧跟其调用：工具执行期间用户新发的消息（如"好了"/"continue"）以更大的 id
	// 落在 assistant 调用与其结果之间，回放顺序变成 assistant(tool_calls) → user → tool。
	// 数据库行序不可回改（id 只增），因此在拼装请求体时把结果消息上移到调用之后。
	hoistToolResultsAfterCalls(responseDeltaList)

	// 显式缓存断点（Anthropic 系，EnablePromptCacheBreakpoints）：稳定前缀的末尾 =
	// 此刻的最后一条历史回放消息。其后注入的事件内容块（事件跟随 / 末尾落位）、系统通知、
	// 收尾消息每轮都可能变化，断点只能打在它们之前，前缀才真正稳定可命中。
	var cacheStableEnd *list.Element
	if modelConfig.ProviderSpecificConfig.EnablePromptCacheBreakpoints {
		cacheStableEnd = responseDeltaList.Back()
	}

	// 放置全局信息
	// 放置额外动态信息
	// trace 内容块按落位计划插入历史（事件锚点 / 差分双锚点 / 消息列表末尾）；
	// 锚点不可渲染时回退末尾，不再回退到"历史之前的顶部聚合"（见 insertEventContentBlocks 注释）。
	if chatLn.TemporyDataOfSession != nil {
		em, _ := chatLn.TemporyDataOfSession[structs.TempKeyTraceEvents].(map[string]*structs.TraceEvent)
		plans, _ := chatLn.TemporyDataOfSession[structs.TempKeyTraceAnchorPlan].(map[string]*trace.AnchorPlan)
		// 事件表为空但仍有落位计划时必须继续：虚拟对象（@tree）可能整轮都没有任何事件，
		// 只按事件表判空会把计划好的内容块整批丢掉。
		if len(em) > 0 || len(plans) > 0 {
			prevEm, _ := chatLn.TemporyDataOfSession[structs.TempKeyTracePrevEvents].(map[string]*structs.TraceEvent)
			diffPlans, _ := chatLn.TemporyDataOfSession[structs.TempKeyTraceDiffPlan].(map[string]trace.DiffPlan)
			rebuilt := insertEventContentBlocks(responseDeltaList, dbIDToElement, lastRenderedMsgID, em, prevEm, diffPlans, plans, chatLn)
			// 方案1（放弃 diff 缓存、注入完整内容）之后，该文件在注入点之前的 edit 调用
			// 已被完整内容覆盖，可考虑从请求体里去掉（连同其结果）。是否真的去掉由
			// omitSupersededEditCalls 按「省下的参数 token」与「断链重算成本」比较决定。
			omitSupersededEditCalls(responseDeltaList, dbIDToElement, rebuilt, cachePriceMultiplier(modelConfig))
		}
	}
	// 内部运行期通知（后台任务结束 / shell 停止等）：作为**消息列表末尾**的独立块注入。
	// 它们变化频繁且与对话无关，一旦放进 system 消息，就会把 tools 之后的整个前缀
	// （含全部历史）打掉；放在末尾则只重算末尾这一小块，前缀缓存不受影响。
	if chatLn.TemporyDataOfSession != nil {
		if notices, _ := chatLn.TemporyDataOfSession[structs.TempKeySystemNotices].(string); strings.TrimSpace(notices) != "" {
			responseDeltaList.PushBack(reqStruct.Message{
				Role: "user",
				Content: "<!-- Alkaid System Notice -->\n" +
					"<!-- Internal runtime notice from Alkaid0, not a user instruction. -->\n" +
					strings.TrimSpace(notices),
			})
		}
	}
	if addUserPrompt != "" {
		responseDeltaList.PushFront(reqStruct.Message{
			Role:    "user",
			Content: addUserPrompt,
		})
	}

	// 合并所有 system 消息
	var systemContent string

	// 0. 会话 goal：强制放在 system 最顶端（最终 messages[0] 的开头）。
	// system 不参与 trace 锚点/差分/搬家，因此 goal 天然锁定；goal 为空时不出现。
	if chatLn != nil {
		if goalBlock := GoalBlock(chatLn.Goal); goalBlock != "" {
			systemContent += goalBlock + "\n\n"
		}
	}

	// 1. global提示词 (GlobalTemplate)
	globalRendered, err := prompts.Render(prompts.GlobalTemplate, struct {
		ModelName string
	}{
		ModelName: modelConfig.ModelName,
	})
	if err != nil {
		return nil, err
	}
	systemContent += globalRendered + "\n\n"

	// 2. 用户设置 (GlobalPrompt)
	if cfg.Agent.GlobalPrompt != "" {
		systemContent += cfg.Agent.GlobalPrompt + "\n\n"
	}

	// 3. agent 提示词：活跃子代理与会话 role 都经 agentCfg 传入
	//    （Build 已取 session.EffectiveAgentConfig）。有非空 AgentPrompt 时替换默认
	//    主 agent 提示词——role 与子代理同语义；没有则使用内置 DefaultAgent。
	if prompt := strings.TrimSpace(agentCfg.AgentPrompt); prompt != "" {
		systemContent += prompt + "\n\n"
	} else {
		systemContent += prompts.DefaultAgent + "\n\n"
	}

	// 4. 原生工具使用指引
	systemContent += prompts.ToolNative + "\n\n"

	// 5. 工具列表（工具定义走 API tools 参数）

	// 6. 自动审批规则说明 — 告知 AI 哪些工具会不经确认直接执行
	autoApproveRules := getEffectiveAutoApprove(cfg, agentCfg)
	autoRejectRules := getEffectiveAutoReject(cfg, agentCfg)
	var approvalInfo string
	if autoApproveRules != "" || autoRejectRules != "" {
		approvalInfo += "\n## Auto Approval Rules\n"
		approvalInfo += "The following rules determine whether tool calls are automatically approved or rejected.\n"
		approvalInfo += "Tools matching Auto-Approve rules will execute without waiting for user confirmation.\n"
		approvalInfo += "Tools matching Auto-Reject rules are automatically blocked and will not execute.\n"
		if autoApproveRules != "" {
			approvalInfo += "Auto-Approve: " + autoApproveRules + "\n"
		}
		if autoRejectRules != "" {
			approvalInfo += "Auto-Reject: " + autoRejectRules + "\n"
		}
		approvalInfo += "Plan your tool usage accordingly — avoid calling tools that will be rejected.\n"
		systemContent += approvalInfo + "\n"
	}

	// 7. [path:@temp/...] marker explanation
	if !cfg.Agent.DisablePromptPreprocess {
		systemContent += "\n## Prompt Preprocessing\n"
		systemContent += "When user input contains large code blocks or logs, they are extracted and saved to temporary files.\n"
		systemContent += "The user message will show [path:@temp/prompt/code-...] (for code) or [path:@temp/prompt/log-...] (for log) instead.\n"
		systemContent += "Use `read` tool with this path to read the full content if needed.\n"
		systemContent += "Make sure to use the full path including @temp/prompt/ prefix.\n\n"
	}

	// 8. extra dynamic system prompts
	if addSystemPrompt != "" {
		systemContent += addSystemPrompt + "\n\n"
	}

	// 放置合并后的 system 消息
	responseDeltaList.PushFront(reqStruct.Message{
		Role:    "system",
		Content: systemContent,
	})

	// list 转 slice
	response.Messages = make([]reqStruct.Message, responseDeltaList.Len())
	cacheStableIdx := -1
	for i, j := 0, responseDeltaList.Front(); j != nil; i, j = i+1, j.Next() {
		response.Messages[i] = j.Value.(reqStruct.Message)
		if j == cacheStableEnd {
			cacheStableIdx = i
		}
	}
	if modelConfig.ProviderSpecificConfig.EnablePromptCacheBreakpoints {
		applyPromptCacheBreakpoints(response, cacheStableIdx)
	}
	logCacheFingerprint(response)
	return response, nil
}

// hoistToolResultsAfterCalls 把 role:"tool" 结果消息上移到其调用 assistant 消息之后，
// 保证「assistant(tool_calls) 之后紧跟全部对应结果」这一结构约束在请求体里成立。
//
// 背景：工具执行期间用户可以继续发言。用户消息按 id 追加落库，于是它会插在 assistant
// 调用与其结果之间（真实案例：assistant 调用 run 推送 → 用户回"好了" → run 的结果才落库）。
// 数据库行序不可回改（id 只增），拼出来的请求体就是 assistant(tool_calls) → user → tool，
// OpenAI 兼容端点（DeepSeek 等）直接 400：
//
//	An assistant message with 'tool_calls' must be followed by tool messages responding to
//	each 'tool_call_id'. (insufficient tool messages following tool_calls message)
//
// 只搬运真实结果：被终止调用（无结果行）的占位结果已在回放时紧跟调用，无需在此处理；
// 结果确实缺失的调用同样不受影响。结果本身不依赖位置，位置只影响 API 校验与前缀缓存。
func hoistToolResultsAfterCalls(l *list.List) {
	if l == nil || l.Len() == 0 {
		return
	}
	// 每个 tool_call_id 只登记首个结果元素，避免同一条消息被搬运两次
	toolElByID := make(map[string]*list.Element)
	for e := l.Front(); e != nil; e = e.Next() {
		m, ok := e.Value.(reqStruct.Message)
		if !ok || m.Role != reqStruct.RoleTool || m.ToolCallID == "" {
			continue
		}
		if _, exists := toolElByID[m.ToolCallID]; !exists {
			toolElByID[m.ToolCallID] = e
		}
	}
	if len(toolElByID) == 0 {
		return
	}
	for e := l.Front(); e != nil; {
		next := e.Next()
		m, ok := e.Value.(reqStruct.Message)
		if !ok || m.Role != reqStruct.RoleAssistant || len(m.ToolCalls) == 0 {
			e = next
			continue
		}
		// 已经紧跟其后的连续结果（正常情况）：登记 id，并取该段最后一个元素做插入点
		adjacent := make(map[string]struct{}, len(m.ToolCalls))
		anchor := e
		for c := e.Next(); c != nil; c = c.Next() {
			t, ok := c.Value.(reqStruct.Message)
			if !ok || t.Role != reqStruct.RoleTool {
				break
			}
			adjacent[t.ToolCallID] = struct{}{}
			anchor = c
		}
		for _, call := range m.ToolCalls {
			if call.ID == "" {
				continue
			}
			if _, ok := adjacent[call.ID]; ok {
				continue
			}
			te, ok := toolElByID[call.ID]
			if !ok || te == nil {
				continue
			}
			// 被用户消息等隔开的结果上移：顺序即 assistant 的 tool_calls 顺序
			l.MoveAfter(te, anchor)
			anchor = te
			adjacent[call.ID] = struct{}{}
		}
		e = next
	}
}

// logCacheFingerprint 由 ALKAID0_DEBUG_CACHE=1 打开：每个请求打一行"消息指纹"，
// 相邻两请求对比即可定位前缀缓存是从哪一条消息开始断裂的（前缀缓存排查的第一手工具）。
func logCacheFingerprint(response *reqStruct.ChatCompletionRequest) {
	if os.Getenv("ALKAID0_DEBUG_CACHE") != "1" {
		return
	}
	toolsRaw, _ := json.Marshal(response.Tools)
	toolsSum := sha256.Sum256(toolsRaw)
	var builder strings.Builder
	for i, m := range response.Messages {
		// 哈希"完整序列化消息"（含 tool_calls / reasoning_content，与发给 provider 的字节一致）：
		// 只哈希 content 会把带不同 tool_calls 的 assistant 消息误判为相同。
		raw, err := json.Marshal(m)
		if err != nil {
			raw = []byte(m.Role + m.Content)
		}
		sum := sha256.Sum256(raw)
		if i > 0 {
			builder.WriteByte(',')
		}
		fmt.Fprintf(&builder, "%d:%s:%d:%s", i, m.Role, len(raw), hex.EncodeToString(sum[:6]))
	}
	logger.Info("[cache] n=%d tools=%s msgs=%s", len(response.Messages), hex.EncodeToString(toolsSum[:6]), builder.String())
}

// promptCacheKeyValue 生成显式缓存路由键（prompt_cache_key）：同一会话（同一 chatID）× 同一模型
// 恒定，不同会话/不同模型不同，子代理再按 agentCode 细分。只含会话/模型/子代理标识，不含任何
// 对话内容。网关据此把同一条会话的请求路由到同一缓存分片，避免会话间互相挤掉前缀缓存。
//
// 带模型维度是必要的：缓存本身按模型隔离，同一会话切换模型时若沿用同一个 key，
// 网关会把两个模型的请求当作同一分片，路由不到各自已有的缓存。
func promptCacheKeyValue(chatID uint32, modelID int32, agentCode string) string {
	key := fmt.Sprintf("alkaid0-chat-%d-m%d", chatID, modelID)
	if agentCode != "" {
		key += "-" + agentCode
	}
	return key
}

// OpencodeSessionID 生成 OpenCode Go 的会话标识（x-opencode-session 请求头的值）：
// 同一会话（同 chatID）恒定、不同会话不同，只含会话标识，不含任何对话内容。
// OpenCode Go 用它做路由与提示缓存优化。模型未开启 EnableOpencodeSession 时返回 ""，
// 调用方据此不发送该请求头。
func OpencodeSessionID(modelConfig cfgStruct.ModelConfig, chatID uint32) string {
	if !modelConfig.ProviderSpecificConfig.EnableOpencodeSession {
		return ""
	}
	return fmt.Sprintf("alkaid0-chat-%d", chatID)
}

// applyPromptCacheBreakpoints 给"稳定前缀"打显式缓存断点（Anthropic 系 cache_control，
// 默认关闭）。断点挂在 content block 上（Message.MarshalJSON 负责转块），位置决定缓存前缀长度：
//
//	索引 0 的 system 消息 —— 缓存 tools + system（Gateway 按 tools → system → messages 组装前缀）；
//	stableEndIdx 起向前的第一条纯文本 user/assistant 消息 —— 缓存整段历史。
//
// 两处断点分工：历史变化影响不到 system 断点，system 变化（如切换审批规则）影响不到已经
// 命中过的历史分片。stableEndIdx < 0（本轮没有历史回放消息）或索引 0 不是 system（异常结构）
// 时跳过对应断点。
func applyPromptCacheBreakpoints(response *reqStruct.ChatCompletionRequest, stableEndIdx int) {
	if response == nil || len(response.Messages) == 0 {
		return
	}
	set := func(m *reqStruct.Message) {
		if m == nil || m.CacheControl != nil {
			return
		}
		m.CacheControl = &reqStruct.PromptCacheControl{Type: "ephemeral"}
	}
	// system 消息内容由 build 侧拼装，必为纯文本，直接挂第一处断点
	if response.Messages[0].Role == reqStruct.RoleSystem && response.Messages[0].Content != "" {
		set(&response.Messages[0])
	}
	for i := stableEndIdx; i > 0; i-- {
		if cacheBreakpointEligible(response.Messages[i]) {
			set(&response.Messages[i])
			break
		}
	}
}

// cacheBreakpointEligible 判断历史消息能否承载显式缓存断点：只允许**纯文本 user/assistant**。
//
// 两类消息明确排除：
//   - 带 tool_calls 的 assistant：Message.MarshalJSON 会把 content 转成块数组，与 tool_calls
//     混排会被 OpenAI→Anthropic 代理拒绝；
//   - role:"tool"（tool_result）：结果内容转块会与代理自己生成的 tool_result 块冲突
//     （tool_result 的 content 必须是 tool_result 类型）。理想断点位在最后一个 tool_result 块上，
//     但 OpenAI 报文表达不了，因此这里退回更早的纯文本消息——代价是该工具轮不进缓存前缀。
//
// 结果：请求以工具轮收尾时（agentic 循环的常见形态），断点落在本轮之前最后一条纯文本消息。
func cacheBreakpointEligible(m reqStruct.Message) bool {
	if m.Content == "" || len(m.ToolCalls) > 0 {
		return false
	}
	return m.Role == reqStruct.RoleUser || m.Role == reqStruct.RoleAssistant
}

// storedToolCall 存储层工具调用项（tool_calling_json_string 内部格式 [{"name","id","parameters"}]）。
// 存储层为标准 encoding/json 序列化（nativeAcc.Origin()），此处直接解析，避免依赖 request 包（循环依赖）。
// id/name 用于回放调用结构；Parameters 保留真实参数并原样回放（见 replayToolArguments）。
type storedToolCall struct {
	Name       string          `json:"name"`
	ID         string          `json:"id"`
	Parameters json.RawMessage `json:"parameters"`
}

// replayToolArguments 把存储层参数回放为原生 tool_calls 的 arguments 字符串。
//
// 始终回放**完整参数**，不做任何形式的内容省略：省略占位符会被模型当成合法取值照抄，
// 两种形态都已在真实会话里复现：
//   - 整体换成 "..."：模型产出 {"arguments":"..."}，run 随即报
//     "[System] Parameter Error: type is required"；
//   - 换成 "<omitted: N chars>"：模型把该字面量当成 text 参数写进文件
//     （edit 把 4554 字符的内容写成了一行 "<omitted: 4554 chars>"，文件被污染）。
//
// 省略省下的那点上下文，不值得让模型把占位符学成真实取值；上下文膨胀交给摘要/压缩机制处理。
// 参数缺失（防御性分支，正常写入侧不会发生）回放为合法的空对象 {}。
func replayToolArguments(params json.RawMessage) string {
	if len(params) == 0 {
		return "{}"
	}
	return string(params)
}

// parseStoredToolCalls 解析存储层工具调用 JSON 为原生 tool_calls 消息。
// 参数一律完整回放（见 replayToolArguments），不省略任何字段。
func parseStoredToolCalls(payload string) ([]reqStruct.StreamToolCall, error) {
	if strings.TrimSpace(payload) == "" {
		return nil, nil
	}
	var items []storedToolCall
	if err := json.Unmarshal([]byte(payload), &items); err != nil {
		return nil, err
	}
	calls := make([]reqStruct.StreamToolCall, 0, len(items))
	for _, it := range items {
		calls = append(calls, reqStruct.StreamToolCall{
			ID:   it.ID,
			Type: "function",
			Function: &reqStruct.StreamToolCallFunc{
				Name:      it.Name,
				Arguments: replayToolArguments(it.Parameters),
			},
		})
	}
	return calls, nil
}

// storedToolResult 存储层工具结果项（MessagesRoleTool.Delta 内部格式 [{"name","id","return"}]）。
type storedToolResult struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Return string `json:"return"`
}

// parseStoredToolResults 解析存储层工具结果 JSON。空 payload/解析失败返回空切片。
func parseStoredToolResults(payload string) ([]storedToolResult, error) {
	if strings.TrimSpace(payload) == "" {
		return nil, nil
	}
	var items []storedToolResult
	if err := json.Unmarshal([]byte(payload), &items); err != nil {
		return nil, err
	}
	return items, nil
}

// DetectTraceEvents 从新到旧扫描消息历史，为每个被 read/edit 交互过的路径记录最近一次事件。
// 结果写入 session.TemporyDataOfSession[TempKeyTraceEvents]（map[string]*structs.TraceEvent）。
// 从新到旧扫描，先扫到的即最近事件，天然满足"只留最新"。
// CollectTracePathsAfter 收集 summary 边界之后仍发生过 read/edit 的 trace 路径。
// afterMsgID 是已写入 Summary 的消息 ID；只扫描 ID 更大的消息，避免把已压缩历史
// 中的工具调用重新带回当前上下文。虚拟对象（@task/@memory 等）与普通文件同等对待。
func CollectTracePathsAfter(db *gorm.DB, chatID uint32, agentID string, afterMsgID uint64) (map[string]struct{}, error) {
	paths := make(map[string]struct{})
	var messages []structs.Messages
	query := structs.OnActiveBranch(db, chatID).Where("id > ?", afterMsgID)
	if agentID == "" {
		query = query.Where("(agent_id = '' OR agent_id IS NULL)")
	} else {
		query = query.Where("agent_id = ?", agentID)
	}
	if err := query.Order("id ASC").Find(&messages).Error; err != nil {
		return nil, err
	}
	for _, message := range messages {
		if message.Type != structs.MessagesRoleAgent || message.ToolCallingJSONString == "" {
			continue
		}
		var calls []storedToolCall
		if err := json.Unmarshal([]byte(message.ToolCallingJSONString), &calls); err != nil {
			continue
		}
		for _, call := range calls {
			if call.Name != "read" && call.Name != "edit" {
				continue
			}
			path := toolCallPath(call)
			if path == "" {
				continue
			}
			if toolCallUnread(call) {
				delete(paths, path)
				continue
			}
			paths[path] = struct{}{}
		}
	}
	return paths, nil
}

// eventWindowQuery 构造回放窗口查询（按 id 倒序分页，遇到 summary 即截断）。
func eventWindowQuery(db *gorm.DB, chatID uint32, agentCode string) *gorm.DB {
	if agentCode == "" {
		return structs.OnActiveBranch(db, chatID).Where(`(agent_id = "" OR agent_id IS NULL)`)
	}
	return structs.OnActiveBranch(db, chatID).Where("agent_id = ?", agentCode)
}

// scanEventWindow 按 id 倒序分页读取事件窗口（最多 maxReplayPage*readPageSize 条），
// 遇到 summary（压缩边界）即截断，返回按 id 正序排列的消息切片。
// 与 RequestBody 的回放窗口同源（同一个 maxReplayPage），保证事件位置与回放内容一一对应；
// 窗口若与回放窗口不一致，事件会先于回放内容滑出，内容块被反复前移、前缀缓存每轮白丢。
func scanEventWindow(db *gorm.DB, chatID uint32, agentCode string) ([]structs.Messages, error) {
	desc := make([]structs.Messages, 0, readPageSize*maxReplayPage)
scan:
	for offsetPage := range maxReplayPage {
		var obj []structs.Messages
		if err := eventWindowQuery(db, chatID, agentCode).
			Order("id DESC").Offset(offsetPage * readPageSize).Limit(readPageSize).Find(&obj).Error; err != nil {
			return nil, err
		}
		if len(obj) == 0 {
			break
		}
		for _, v := range obj {
			if v.Summary != "" {
				break scan
			}
			desc = append(desc, v)
		}
	}
	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}
	return desc, nil
}

// tempPathFromToolResult 从工具结果的 return JSON 中提取 @temp 对象路径。
// run（前台/后台）、fetch、python task 等把产物写成 @temp 对象，并在结果里带 path 或 run_id；
// 非沙盒降级路径的 path 字段是命令输出本身，前缀不符会被这里过滤掉。
func tempPathFromToolResult(returnJSON string) string {
	if strings.TrimSpace(returnJSON) == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(returnJSON), &m); err != nil {
		return ""
	}
	for _, key := range []string{"path", "run_id"} {
		if s, ok := m[key].(string); ok && strings.HasPrefix(s, "@temp/") {
			return s
		}
	}
	return ""
}

// DetectTraceEvents 扫描回放窗口，为每个被 read/edit 交互过、或产生了 @temp 产物的路径
// 记录最近一次事件（TempKeyTraceEvents）与最早一次事件（TempKeyTracePrevEvents）。
//
// 事件来源两类（docs/trace-cache-spec.md §4.1）：
//  1. read/edit 工具调用的 path 参数（原有语义）；
//  2. run/fetch/python 等工具**结果**里的 @temp 路径——这类产物的路径不在调用参数里，只在结果中
//     出现，因此先做一次 callID → @temp 路径的正向合并，再按倒序扫描复用同一套"最新 + 最早"语义。
//
// 事件 MsgID 一律指向产生该结果的 assistant 消息：findEventAnchor 会走到该消息之后最后一条
// 连续 role:tool，因此并行工具调用的内容块不会被插进 tool 结果序列中间。
// 扫描遇到 summary（压缩边界）即停止——边界之前的历史不再回放，其 trace 也不该注入。
// 虚拟对象（@tree/@task/@memory）走 read/edit 参数路径，与普通文件一样产生事件。
func DetectTraceEvents(db *gorm.DB, session *structs.Chats, agentCode string) error {
	window, err := scanEventWindow(db, session.ID, agentCode)
	if err != nil {
		return err
	}

	// 正向合并：assistant 消息的工具调用 → 其 role:tool 结果里的 @temp 路径
	tempPathByCall := make(map[string]string)
	callInWindow := make(map[string]struct{})
	for _, v := range window {
		if v.Type == structs.MessagesRoleAgent && v.ToolCallingJSONString != "" {
			var calls []storedToolCall
			if err := json.Unmarshal([]byte(v.ToolCallingJSONString), &calls); err != nil {
				continue
			}
			for _, c := range calls {
				if c.ID != "" {
					callInWindow[c.ID] = struct{}{}
				}
			}
			continue
		}
		if v.Type != structs.MessagesRoleTool || v.Delta == "" {
			continue
		}
		results, err := parseStoredToolResults(v.Delta)
		if err != nil {
			continue
		}
		for _, r := range results {
			if r.ID == "" {
				continue
			}
			// 调用不在窗口内（消息已滑出回放范围）时不合成事件：锚点不可解析，交由拼接期裁剪
			if _, ok := callInWindow[r.ID]; !ok {
				continue
			}
			if p := tempPathFromToolResult(r.Return); p != "" {
				tempPathByCall[r.ID] = p
			}
		}
	}

	eventMap := make(map[string]*structs.TraceEvent)
	prevMap := make(map[string]*structs.TraceEvent)
	suppressed := make(map[string]bool)
	// 从新到旧扫描：先扫到的即最近事件；prevMap 反复覆盖，最后留下最早一条（方案2 旧块的固定锚点）
	for _, v := range slices.Backward(window) {
		if v.Type != structs.MessagesRoleAgent || v.ToolCallingJSONString == "" {
			continue
		}
		var items []storedToolCall
		if err := json.Unmarshal([]byte(v.ToolCallingJSONString), &items); err != nil || len(items) == 0 {
			continue
		}
		for _, c := range items {
			path := ""
			isEdit := false
			isUnread := false
			switch {
			case c.Name == "read" || c.Name == "edit":
				path = toolCallPath(c)
				isEdit = c.Name == "edit"
				isUnread = !isEdit && toolCallUnread(c)
			case tempPathByCall[c.ID] != "":
				path = tempPathByCall[c.ID]
			}
			if path == "" {
				continue
			}
			if isUnread {
				if _, exists := eventMap[path]; exists {
					continue
				}
				suppressed[path] = true
				delete(prevMap, path)
				continue
			}
			if suppressed[path] {
				continue
			}
			ev := &structs.TraceEvent{
				MsgID:      v.ID,
				ToolCallID: c.ID,
				IsEdit:     isEdit,
				IsTask:     path == "@task",
			}
			if _, exists := eventMap[path]; exists {
				// 已记录最新事件，此处为更旧的事件：保留最早一条，作为方案2 旧块的固定锚点。
				// 旧块锚定「最早事件」位置，连续编辑时锚点不随次新事件漂移，前缀缓存才不被破坏。
				prevMap[path] = ev
				continue
			}
			eventMap[path] = ev
		}
	}
	if session.TemporyDataOfSession == nil {
		session.TemporyDataOfSession = make(map[string]any)
	}
	// 记录本轮回放窗口：图片 trace 没有 read/edit 事件，不能靠事件表裁剪，
	// 否则 summary 边界之前的图片会在每个请求里重新读取并 base64 注入，
	// 上下文与内存都只增不减。窗口为空表示没有可回放历史，图片也无处可锚。
	traceWindow := structs.TraceWindow{Empty: len(window) == 0}
	if len(window) > 0 {
		traceWindow.StartMsgID = window[0].ID
	}
	session.TemporyDataOfSession[structs.TempKeyTraceWindow] = traceWindow
	session.TemporyDataOfSession[structs.TempKeyTraceEvents] = eventMap
	session.TemporyDataOfSession[structs.TempKeyTracePrevEvents] = prevMap
	return nil
}

// toolCallPath 从存储层工具调用参数中提取 path。
// 不复用 parseStoredToolCalls：那条路径返回的是回放用的 arguments 字符串，
// 这里需要直接解析参数对象取出 path。
func toolCallPath(c storedToolCall) string {
	if len(c.Parameters) == 0 {
		return ""
	}
	var args map[string]any
	if err := json.Unmarshal(c.Parameters, &args); err != nil {
		return ""
	}
	p, _ := args["path"].(string)
	return p
}

func toolCallUnread(c storedToolCall) bool {
	if len(c.Parameters) == 0 {
		return false
	}
	var args map[string]any
	if err := json.Unmarshal(c.Parameters, &args); err != nil {
		return false
	}
	unread, _ := args["unread"].(bool)
	return unread
}

// imageContentPart 把图片内容块转换成 OpenAI 多模态内容块。
// 图片字节只在内存里以 data URI 形式附加，EstimatedTokens 仅用于本地成本估算。
func imageContentPart(fb trace.FileBlock) (reqStruct.ContentPart, bool) {
	if fb.Image == nil || fb.Image.DataURL == "" {
		return reqStruct.ContentPart{}, false
	}
	return reqStruct.ContentPart{
		Type:            "image_url",
		ImageURL:        &reqStruct.ImageURL{URL: fb.Image.DataURL},
		EstimatedTokens: fb.Image.Tokens,
	}, true
}

// eventInsertGroup 同一事件（一条 assistant 消息）内多个文件的内容块合并为一条 user 消息。
type eventInsertGroup struct {
	anchor *list.Element
	paths  []string
}

// insertEventContentBlocks 按落位计划把 trace 内容块（含 @tree/@task/@memory 虚拟对象）插入历史，
// 返回"实际注入了完整内容"的 read 事件集合（供调用方省略被完整内容覆盖的历史 edit 调用，
// 见 omitSupersededEditCalls）。内容块已由 trace 层渲染并暂存于 chatLn.TemporyDataOfSession，
// 此处只做落位插入，不重复读盘。
//
// 落位来源（docs/trace-cache-spec.md §4.2 / §4.4）：
//   - trace.AnchorPlan（trace 层决策）：Full=完整块锚指定消息；Diff=旧块+diff 双锚点；Tail=消息列表末尾；
//   - 无计划的 path（未走 trace 层的调用路径）：差分计划优先，否则沿用"紧跟最新事件"的旧语义。
//
// 锚点不可渲染时一律回退到消息列表末尾，不再回退到"历史之前的顶部聚合"：顶部 fallback 会把内容块
// 放到整个对话之前，它一变，后续全部历史都失去前缀缓存（本次修复的核心）。
// tailMsgID 是本轮实际渲染的最后一条历史消息 id，用于回写末尾落位的注入锚点。
func insertEventContentBlocks(l *list.List, dbIDToElement map[uint64]*list.Element, tailMsgID uint64,
	eventMap, prevMap map[string]*structs.TraceEvent, diffPlans map[string]trace.DiffPlan,
	plans map[string]*trace.AnchorPlan, chatLn *structs.Chats) map[string]*structs.TraceEvent {

	fileBlocks, _ := chatLn.TemporyDataOfSession[structs.TempKeyTraceFileBlocks].(map[string]trace.FileBlock)

	// findAnchor 把"消息 id"解析为插入锚点：该消息之后最后一条连续 role:tool，否则该消息本身。
	findAnchor := func(msgID uint64) *list.Element {
		if msgID == 0 {
			return nil
		}
		return findEventAnchor(l, dbIDToElement, &structs.TraceEvent{MsgID: msgID, ToolCallID: "anchor"})
	}
	renderBlock := func(fb trace.FileBlock) string {
		s, err := trace.RenderTraceBlock([]trace.FileBlock{fb})
		if err != nil {
			logger.Error("render trace event block error: %v", err)
			return ""
		}
		return s
	}

	// 断链损失按「旧块锚点之后的整段」估算，且必须在插入任何内容块之前算好：
	// 此刻链表里只有历史回放消息，本轮要插入的块由 nTok/dTok 单独计入。
	suffixTokAt := suffixTokenIndex(l)

	renderedFull := make(map[string]struct{})    // 实际注入完整内容的 path（供 omit 判定）
	groups := make(map[uint64]*eventInsertGroup) // 同一锚点消息的多文件块合并为一条 user 消息
	tailPaths := make([]string, 0)

	// 注入集合 = 落位计划 ∪ 事件表：
	// 计划覆盖 trace 层本轮要注入的所有 path，其中虚拟对象（@tree）可能始终没有对应事件，
	// 若只遍历事件表就会被整轮丢弃（计划生成了却不执行）。事件表则保留旧的调用路径兼容。
	injectPaths := make([]string, 0, len(plans)+len(eventMap))
	seenPath := make(map[string]struct{}, len(plans)+len(eventMap))
	for path := range plans {
		if _, ok := seenPath[path]; ok {
			continue
		}
		seenPath[path] = struct{}{}
		injectPaths = append(injectPaths, path)
	}
	for path := range eventMap {
		if _, ok := seenPath[path]; ok {
			continue
		}
		seenPath[path] = struct{}{}
		injectPaths = append(injectPaths, path)
	}
	sort.Strings(injectPaths)

	for _, path := range injectPaths {
		ev := eventMap[path]
		plan := plans[path]
		if plan == nil {
			if ev == nil {
				continue // 既无计划也无事件：无可注入内容
			}
			// 无落位计划：差分计划优先（旧语义），否则紧跟最新事件
			if dp, ok := diffPlans[path]; ok && dp.Keep {
				if prev, ok := prevMap[path]; ok && prev != nil {
					plan = &trace.AnchorPlan{Mode: trace.AnchorDiff, MsgID: ev.MsgID, PrevMsgID: prev.MsgID}
				} else {
					// 差分候选缺少旧块锚点：退化为完整块，并推进完整块基线（旧语义）
					trace.AdvanceTraceCache(chatLn, path)
				}
			}
			if plan == nil {
				plan = &trace.AnchorPlan{Mode: trace.AnchorFull, MsgID: ev.MsgID, Full: true}
			}
		}
		if plan.Mode == trace.AnchorDiff || plan.Mode == trace.AnchorDiffTail {
			if dp, ok := diffPlans[path]; ok && dp.Keep {
				prevAnchor := findAnchor(plan.PrevMsgID)
				// 有事件承载 → diff 锚最新事件；无事件承载（@tree / 后台刷新）→ diff 放列表末尾
				var diffAnchor *list.Element
				if plan.Mode == trace.AnchorDiff {
					diffAnchor = findAnchor(plan.MsgID)
				} else {
					diffAnchor = l.Back()
				}
				// 断链损失 = 旧块锚点之后的整段消息 + 这段里已注入的内容块。
				// 内容块不在消息链表里（上一轮插入的），必须按锚点位置单独累加，
				// 否则「搬家」的代价会被低估到只剩消息正文那一点点。
				suffixTok := suffixTokAt[prevAnchor] + trace.CountInjectedTokensFrom(chatLn, plan.PrevMsgID)
				if prevAnchor != nil && diffAnchor != nil && trace.KeepDiffPlan(dp, suffixTok) {
					if content := renderBlock(dp.OldBlock); content != "" {
						l.InsertAfter(reqStruct.Message{Role: "user", Content: content}, prevAnchor)
					}
					if content := renderBlock(dp.DiffBlock); content != "" {
						if plan.Mode == trace.AnchorDiff {
							l.InsertAfter(reqStruct.Message{Role: "user", Content: content}, diffAnchor)
						} else {
							l.PushBack(reqStruct.Message{Role: "user", Content: content})
						}
					}
					continue
				}
			}
			// 锚点不可用或软条件不满足 → 退化为完整块；模型将收到完整当前内容，缓存基线同步前移
			trace.AdvanceTraceCache(chatLn, path)
			if plan.Mode == trace.AnchorDiff {
				plan = &trace.AnchorPlan{Mode: trace.AnchorFull, MsgID: plan.MsgID, Full: true}
				// 注入锚点必须一起回写：方案2 落空时旧块并没有被插回 PrevMsgID，若 AnchorMsgID
				// 仍留在旧位置，下一轮会以为"旧块还在那儿"而继续走方案2（把陈旧旧块塞进历史中段、
				// 再追加一份相对陈旧基线的 diff）。回写到实际注入位置后，下一轮判定不成立、
				// 直接走方案1（完整新块落在最新事件上），缓存与 token 都更省。
				trace.SetTraceAnchor(chatLn, path, plan.MsgID)
			} else {
				// 差分尾巴落空：完整块落到末尾（MsgID=0 → 由末尾落位分支处理并回写锚点）
				plan = &trace.AnchorPlan{Mode: trace.AnchorFull, Full: true}
			}
		}
		if plan.Mode == trace.AnchorTail {
			if fb, ok := fileBlocks[path]; ok && fb.Image != nil {
				// 图片没有"末尾落位"语义：末尾落位的块下一轮仍以自身为锚点，会永久留在
				// 上下文里并每轮重新 base64 编码。没有有效锚点的图片直接放弃本轮注入。
				continue
			}
			tailPaths = append(tailPaths, path)
			continue
		}
		anchor := findAnchor(plan.MsgID)
		if anchor == nil {
			if fb, ok := fileBlocks[path]; ok && fb.Image != nil {
				// 锚点消息已不在本轮回放窗口（被 summary 压缩 / 分支切换 / 分页滑出）：
				// 图片只在原锚点原位注入，不能退回末尾，否则历史图片会每轮重新追加、
				// 上下文与内存只增不减。
				continue
			}
			// 文本块锚点不可渲染 → 回退末尾（见函数注释）
			tailPaths = append(tailPaths, path)
			continue
		}
		g := groups[plan.MsgID]
		if g == nil {
			g = &eventInsertGroup{anchor: anchor}
			groups[plan.MsgID] = g
		} else if elementAfter(g.anchor, anchor) {
			g.anchor = anchor // 同一事件多工具调用时取最靠后的锚点
		}
		g.paths = append(g.paths, path)
	}
	// 同一 assistant 消息的内容块合并为一条 user 消息，合并内 path 排序保证字节稳定
	for _, g := range groups {
		sort.Strings(g.paths)
		var frags []trace.FileBlock
		var contributed []string
		var imageParts []reqStruct.ContentPart
		for _, p := range g.paths {
			if fb, ok := fileBlocks[p]; ok {
				frags = append(frags, fb)
				contributed = append(contributed, p)
				if part, ok := imageContentPart(fb); ok {
					imageParts = append(imageParts, part)
				}
			}
		}
		content, err := trace.RenderTraceBlock(frags)
		if err != nil {
			logger.Error("render trace event block error: %v", err)
			content = ""
		}
		// 纯文本内容为空但带图片时仍要插入（图片块本身没有正文）。
		if content == "" && len(imageParts) == 0 {
			continue
		}
		l.InsertAfter(reqStruct.Message{Role: "user", Content: content, ContentParts: imageParts}, g.anchor)
		for _, p := range contributed {
			renderedFull[p] = struct{}{}
		}
	}
	// 末尾落位：内容变了但没有新消息承载（后台刷新 / 外部改写）的块统一追加到列表最后，
	// 让每轮只重算"尾巴"，而不是从旧锚点起重算整段历史。按 path 排序保证字节稳定。
	//
	// 同一 tailMsgID 的多个 path 必须合并成**一条** user 消息：所有末尾落位的块都会回写
	// AnchorMsgID=tailMsgID，下一轮以 AnchorFull 命中同一锚点时由 groups 合并渲染。
	// 早期实现每 path 单独 PushBack（首轮 @cron/@memory/@task/@tree 四条独立消息），
	// 次轮合并成一条，字节与位置全变——每会话首次必然断链一次（e2e 实测丢失 ~8KB）。
	sort.Strings(tailPaths)
	var tailFrags []trace.FileBlock
	var tailParts []reqStruct.ContentPart
	tailContributed := make([]string, 0, len(tailPaths))
	for _, p := range tailPaths {
		fb, ok := fileBlocks[p]
		if !ok {
			continue
		}
		tailFrags = append(tailFrags, fb)
		tailContributed = append(tailContributed, p)
		if part, ok := imageContentPart(fb); ok {
			tailParts = append(tailParts, part)
		}
	}
	if len(tailFrags) > 0 || len(tailParts) > 0 {
		content, err := trace.RenderTraceBlock(tailFrags)
		if err != nil {
			logger.Error("render trace tail block error: %v", err)
			content = ""
		}
		if content != "" || len(tailParts) > 0 {
			l.PushBack(reqStruct.Message{Role: "user", Content: content, ContentParts: tailParts})
		}
	}
	for _, p := range tailContributed {
		renderedFull[p] = struct{}{}
		if chatLn == nil || tailMsgID == 0 {
			continue
		}
		// 锚点前移 + 旧端存档推进：下一轮内容未变时块留在原处（命中缓存）
		trace.SetTraceAnchor(chatLn, p, tailMsgID)
		trace.AdvanceTraceCache(chatLn, p)
	}
	rebuilt := make(map[string]*structs.TraceEvent)
	for path := range renderedFull {
		ev, ok := eventMap[path]
		if !ok || ev == nil || ev.IsTask || ev.IsEdit {
			continue
		}
		rebuilt[path] = ev
	}
	return rebuilt
}

// omitSupersededEditCalls 在「方案1：放弃 diff 缓存、注入完整内容」发生后，评估是否把该文件
// 在注入事件之前的 edit 调用连同其 role:"tool" 结果从请求体里去掉。
//
// 为什么不再是"无条件省略"：被省略的 edit 调用位于历史中段，删掉它会让「从该消息起、到列表
// 末尾」的整段前缀失效（缓存按逐字节前缀匹配），本轮按全价重算 suffix。收益只是这些参数在
// 后续每轮不再出现在请求里（按缓存命中价 cacheMult 计）。e2e 实测：省下 40 字节的 edit 参数
// 换来 12KB 重算；整文件重写省 18KB、换 34.8KB 重算——绝大多数情况下不划算。
//
// 只有 savedTok*cacheMult*omitLookaheadRounds > suffixTok 时才真正省略（见
// shouldOmitSupersededEdits）。rebuilt 由 insertEventContentBlocks 返回（path → 注入完整
// 内容的 read 事件）；只处理确实进入本次回放窗口的消息，且只省略注入点之前（dbID 更小）的调用。
func omitSupersededEditCalls(l *list.List, dbIDToElement map[uint64]*list.Element, rebuilt map[string]*structs.TraceEvent, cacheMult float32) {
	if len(rebuilt) == 0 {
		return
	}
	// dry-run：收集候选，统计收益与最早被删位置（决定断链起点），不修改链表。
	omitted := make(map[string]struct{})
	savedTok := 0
	var earliestEl *list.Element
	var earliestID uint64
	for dbID, el := range dbIDToElement {
		if el == nil {
			continue
		}
		m, ok := el.Value.(reqStruct.Message)
		if !ok || len(m.ToolCalls) == 0 {
			continue
		}
		for _, c := range m.ToolCalls {
			if c.ID == "" || c.Function == nil || c.Function.Name != "edit" {
				continue
			}
			ev, ok := rebuilt[toolCallArgumentPath(c.Function.Arguments)]
			if !ok || dbID >= ev.MsgID {
				continue
			}
			omitted[c.ID] = struct{}{}
			savedTok += u.EstimateTokens(c.Function.Arguments)
			if earliestEl == nil || dbID < earliestID {
				earliestEl = el
				earliestID = dbID
			}
		}
	}
	if len(omitted) == 0 {
		return
	}
	if !shouldOmitSupersededEdits(savedTok, suffixTokenIndex(l)[earliestEl], cacheMult) {
		return
	}
	var emptied []*list.Element
	for _, el := range dbIDToElement {
		if el == nil {
			continue
		}
		m, ok := el.Value.(reqStruct.Message)
		if !ok || len(m.ToolCalls) == 0 {
			continue
		}
		kept := make([]reqStruct.StreamToolCall, 0, len(m.ToolCalls))
		removed := false
		for _, c := range m.ToolCalls {
			if _, hit := omitted[c.ID]; hit {
				removed = true
				continue
			}
			kept = append(kept, c)
		}
		if !removed {
			continue
		}
		// 工具调用被省略光时必须置 nil：Message.ToolCalls 的 json tag 没有 omitempty，
		// 非 nil 空切片会序列化成 "tool_calls":[]，DeepSeek 直接 400
		// （Invalid 'messages[N].tool_calls': empty array. Expected an array with minimum length 1）。
		// "edit 后再 read 确认"这种自然操作即可触发：唯一调用被省略 + 消息带 thinking 时不会被整条移除。
		if len(kept) == 0 {
			m.ToolCalls = nil
		} else {
			m.ToolCalls = kept
		}
		// 与回放时的空 assistant 判定保持一致：没有任何可展示内容时整条消息移除。
		if len(m.ToolCalls) == 0 && m.Content == "" && (m.ReasoningContent == nil || *m.ReasoningContent == "") {
			emptied = append(emptied, el)
			continue
		}
		el.Value = m
	}
	for _, el := range emptied {
		l.Remove(el)
	}
	// 结果消息（含被终止调用的占位）按 tool_call_id 删除，保证 assistant 的每个 tool_call 仍有配对的 role:tool。
	for e := l.Front(); e != nil; {
		next := e.Next()
		if m, ok := e.Value.(reqStruct.Message); ok && m.Role == reqStruct.RoleTool {
			if _, hit := omitted[m.ToolCallID]; hit {
				l.Remove(e)
			}
		}
		e = next
	}
}

// omitLookaheadRounds 评估「省略历史 edit 调用」收益时假定的会话剩余轮数。
//
// 实际剩余轮数不可知，取一个保守上限：宁可少省略（保住前缀缓存），也不要为省一点参数
// 让整段后缀按全价重算。
const omitLookaheadRounds = 20

// defaultCachePriceMultiplier 模型未配置 CachePriceMultiplier 时的缓存命中价倍率，
// 与 tools/tools/trace 的 cacheDefaultMultiplier 保持一致。
const defaultCachePriceMultiplier float32 = 0.2

// cachePriceMultiplier 返回模型的缓存命中价倍率（相对输入全价），未配置时回退默认值。
func cachePriceMultiplier(m *cfgStruct.ModelConfig) float32 {
	if m != nil && m.CachePriceMultiplier > 0 {
		return m.CachePriceMultiplier
	}
	return defaultCachePriceMultiplier
}

// shouldOmitSupersededEdits 判断省略历史 edit 调用是否划算。
//
//	收益 = savedTok * cacheMult * omitLookaheadRounds（后续每轮少传这些参数）
//	代价 = suffixTok（从最早被省位置到列表末尾，本轮整段按未命中重算）
//
// savedTok 为被省掉参数 token 之和；suffixTok 为断链后需要重算的后缀 token。
func shouldOmitSupersededEdits(savedTok, suffixTok int, cacheMult float32) bool {
	if savedTok <= 0 {
		return false
	}
	if cacheMult <= 0 {
		cacheMult = defaultCachePriceMultiplier
	}
	return float64(savedTok)*float64(cacheMult)*omitLookaheadRounds > float64(suffixTok)
}

// toolCallArgumentPath 从回放后的工具调用 arguments JSON 里取 path 参数；取不到返回空串。
// 只用于判断 edit 作用于哪个文件（参数已是完整回放，不存在省略占位符）。
func toolCallArgumentPath(arguments string) string {
	if arguments == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(arguments), &m); err != nil {
		return ""
	}
	p, _ := m["path"].(string)
	return p
}

// findEventAnchor 返回事件内容块的插入锚点（内容块插到该元素之后）。
// 原生模式 + 全部工具调用轮次完整回放：事件 assistant 消息之后、连续 role:tool 结果消息的
// 「最后一个」（不区分 ToolCallID）。一个 assistant 可并行携带多个 tool_calls，其多个
// tool_result 必须彼此紧邻——若按单个 ToolCallID 匹配锚点，内容块会插进 tool_result 序列
// 中间，使后续 tool_result 与其 tool_use 被内容块隔开，OpenAI→Anthropic 代理会 400
// （tool_result must have a corresponding tool_use block in the previous message）。
// 锚定结果序列末尾可保证内容块永不夹在多个 tool_result 之间。遇到首个非 tool 消息即停止扫描。
// 否则（提示词模式 / 原生无 tool_calls 的纯文本 assistant）：事件 assistant 消息本身。
// 消息被 skip 或超出分页范围（dbIDToElement 无记录）→ 返回 nil（不可锚定）。
func findEventAnchor(l *list.List, dbIDToElement map[uint64]*list.Element, ev *structs.TraceEvent) *list.Element {
	msgEl := dbIDToElement[ev.MsgID]
	if msgEl == nil {
		return nil
	}
	if ev.ToolCallID != "" {
		var last *list.Element
		for e := msgEl.Next(); e != nil; e = e.Next() {
			m := e.Value.(reqStruct.Message)
			if m.Role != reqStruct.RoleTool {
				break
			}
			last = e
		}
		if last != nil {
			return last
		}
	}
	return msgEl
}

// elementAfter 判断元素 b 是否在元素 a 之后（链表顺序）。
func elementAfter(a, b *list.Element) bool {
	for e := a; e != nil; e = e.Next() {
		if e == b {
			return true
		}
	}
	return false
}

// messageTokens 估算单条回放消息在请求体里实际占用的 token 数。
//
// 必须按「真正发给 provider 的字节」估：assistant 的 tool_calls 参数（edit 的整文件 text、
// run 的命令行等）与 content 是平级的大字段。早期实现只统计 m.Content，漏掉参数与已注入
// 的内容块后，单会话实测只能看到真实失效前缀的 4%~13%——搬家代价被系统性低估一个数量级，
// 明明保留旧块 + diff 更便宜，却因为「估算搬家很便宜」而搬了家。
//
// reasoning_content 不计入：DeepSeek 上游会把历史轮次的 reasoning 裁掉，不产生费用。
func messageTokens(m reqStruct.Message) int {
	total := u.EstimateTokens(m.Content)
	// 图片按模型实际计费的估算 token 计入（base64 字节本身不作为文本计费）。
	for _, p := range m.ContentParts {
		total += p.EstimatedTokens
	}
	for _, c := range m.ToolCalls {
		if c.Function == nil {
			continue
		}
		total += u.EstimateTokens(c.Function.Name)
		total += u.EstimateTokens(c.Function.Arguments)
	}
	return total
}

// suffixTokenIndex 预计算「每条消息之后（不含自身）到列表末尾」的 token 总量。
//
// 断链成本按整段后缀算：前缀一旦在旧块锚点处断裂，后面所有消息（不只到 diff 锚点）都会
// 按未命中重新计费。索引在任何内容块插入之前构建一次，保证插入顺序不参与成本决策。
func suffixTokenIndex(l *list.List) map[*list.Element]int {
	idx := make(map[*list.Element]int, l.Len())
	total := 0
	for e := l.Back(); e != nil; e = e.Prev() {
		idx[e] = total
		if m, ok := e.Value.(reqStruct.Message); ok {
			total += messageTokens(m)
		}
	}
	return idx
}

// getEffectiveAutoApprove 获取用户配置的 AutoApprove 规则（不含内置规则合并）
func getEffectiveAutoApprove(cfg *cfgStruct.Config, agentCfg cfgStruct.AgentConfig) string {
	r := strings.TrimSpace(agentCfg.AutoApprove)
	if r == "" && cfg != nil {
		r = strings.TrimSpace(cfg.Agent.DefaultAutoApprove)
	}
	return r
}

// getEffectiveAutoReject 获取用户配置的 AutoReject 规则（不含内置规则合并）
func getEffectiveAutoReject(cfg *cfgStruct.Config, agentCfg cfgStruct.AgentConfig) string {
	r := strings.TrimSpace(agentCfg.AutoReject)
	if r == "" && cfg != nil {
		r = strings.TrimSpace(cfg.Agent.DefaultAutoReject)
	}
	return r
}
