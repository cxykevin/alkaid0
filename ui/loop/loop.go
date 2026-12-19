package loop

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/log"
	"github.com/cxykevin/alkaid0/provider/request"
	"github.com/cxykevin/alkaid0/provider/request/agents"
	reqStructs "github.com/cxykevin/alkaid0/provider/request/structs"
	"github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/ui/funcs"
	"github.com/cxykevin/alkaid0/ui/state"
)

// 重试配置
const (
	// maxRetries 请求失败时的最大重试次数（会话未设置 goal 时）
	maxRetries = 3
	// baseBackoff 指数退避的基准间隔，第 n 次重试等待 baseBackoff * 2^(n-1)
	baseBackoff = 1 * time.Second
	// maxBackoffShift 退避翻倍的安全上限。goal 会话要求“退避不封顶”，
	// 但 time.Duration 是 int64 纳秒：1s<<34 即溢出。1s<<33 ≈ 272 年，
	// 实际不会等到，只是防止溢出成负数导致狂刷请求。
	maxBackoffShift = 33
)

// fatalRetryKeywords 出现即停止重试的错误关键词（不区分大小写）。
// 部分中转站返回非标准状态码，无法按 HTTP 分类；余额/额度类错误重试再多次也不会恢复，
// 必须尽早终止。
var fatalRetryKeywords = []string{
	"balance", "credit", "insufficient", "quota", "billing", "payment",
	"欠费", "余额", "额度",
}

// isFatalRetryError 判断错误文案是否命中不可恢复的余额/额度关键词。
func isFatalRetryError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, kw := range fatalRetryKeywords {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// retryableRuntimeKeywords 流已开始后仍值得重试的运行时错误关键词（不区分大小写）。
// 上游断流、响应读取中断、工具调用解析不完整等情况重新请求通常即可恢复，
// 不应因为已经收到过部分分片就立刻终止整轮对话。
var retryableRuntimeKeywords = []string{
	"upstream stream interrupted",
	"stream interrupted before completion",
	"failed to read response",
	"unexpected eof",
	"model declared tool calls but no complete tool call was parsed",
}

// errEmptyResponse 表示模型完成了一次请求但没有任何正文、思考或工具调用。
var errEmptyResponse = errors.New("no response")

// isRetryableRuntimeError 判断错误是否属于可重试的运行时异常（流已开始后也重试）。
func isRetryableRuntimeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, request.ErrIncompleteToolCalls) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, kw := range retryableRuntimeKeywords {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// retryBackoff 返回第 attempt 次重试的退避时长（1s, 2s, 4s ... 不封顶，防溢出）。
func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := min(attempt-1, maxBackoffShift)
	backoff := baseBackoff << shift
	if backoff <= 0 {
		return time.Duration(1<<63 - 1)
	}
	return backoff
}

// clearGoalAfterCompletion 清空已通过校验的会话 goal。
// goal 的生命周期与任务绑定：goal-check 通过即任务完成，立即落库清空并广播空快照，
// 避免下一条用户消息继续被旧 goal 校验。取消/错误路径不清空，保留目标供用户继续。
func clearGoalAfterCompletion(session *structs.Chats) {
	if session == nil || strings.TrimSpace(session.Goal) == "" {
		return
	}
	if err := session.SaveGoal(""); err != nil {
		logger.Warn("failed to clear goal after completion: %v", err)
	}
	session.PushGoal("")
}

// consumeGoalCheckRejection 消费内部 goal-check 的 deactivate 打回标记。
// 工具执行阶段只是记录理由；这里立即清掉校验代理并把理由注入主 agent，
// 避免带着校验代理再请求一轮（否则每次打回都会多一次无意义请求）。
func consumeGoalCheckRejection(session *structs.Chats) bool {
	if session == nil || session.CurrentAgentID != agents.GoalCheckInstanceID {
		return false
	}
	rejected, ok := session.TemporyDataOfSession[structs.TempKeyGoalCheckRejected]
	if !ok {
		return false
	}
	delete(session.TemporyDataOfSession, structs.TempKeyGoalCheckRejected)
	agents.ClearInternalAgent(session)
	// 只回传 deactivate 的 prompt（用户要求），不附加校验轮正文。
	session.AppendSystemPrompt("[goal-check rejected]\n" + fmt.Sprint(rejected))
	return true
}

var logger = log.New("loop")

// StopReason 停止原因
type StopReason uint8

const (
	// StopReasonNone 无
	StopReasonNone StopReason = iota
	// StopReasonModel 模型自行停止
	StopReasonModel
	// StopReasonUser 用户停止
	StopReasonUser
	// StopReasonError 错误
	StopReasonError
	// StopReasonPendingTool 等待工具调用
	StopReasonPendingTool
)

// AIResponse AI 响应
type AIResponse struct {
	MsgID           uint64
	ThinkingContext string
	Content         string
	Error           error
	SummaryText     string
	PendingTool     *[]funcs.ToolCall
	StopReason      StopReason
	ToolCallContent map[string]any
	Usage           *reqStructs.Usage
	SummaryFlag     bool
	AgentID         *string
	// Rewind 非 nil 时表示这是一条 rewind 指令的处理结果（见 Object.Rewind）；
	// server 层据此把结果广播为 alk.cxykevin.top/session/rewind（成功/失败都报告）。
	Rewind *RewindResult
	// Retry 非 nil 时表示即将进行一次请求重试（不是模型响应）。
	// server 层据此广播 alk.cxykevin.top/session/retry，不把它当普通响应处理。
	Retry *RetryInfo
}

// RetryInfo 一次请求重试的通知信息。
type RetryInfo struct {
	Attempt   int
	Backoff   time.Duration
	ErrorText string
}

// RewindResult 一条 rewind 指令的处理结果。
type RewindResult struct {
	// MsgID 目标消息 DB ID（rewind 成功后会话头指向该消息的前一条——目标本身不保留）。
	MsgID uint64
	// Err 失败原因；nil 表示成功。失败时不产生任何数据改动。
	Err error
}

// msgAction 停止原因
type msgAction uint8

const (
	// msgActionNone 无
	msgActionNone msgAction = iota
	// msgActionSummary 摘要
	msgActionSummary
	msgActionApprove
	msgActionSystem
	// msgActionRewind 把会话头（活跃分支末端）移动到指定历史消息的前一条（不删除任何消息）
	msgActionRewind
)

type msgObj struct {
	Msg     string
	Refers  []any
	Command msgAction
	// MsgID 命令载荷 ID：ChatWithID 为用户消息 DB ID（非 0 时跳过重复插入）、
	// ApproveWithID 为审批绑定消息 ID、Rewind 为目标消息 DB ID。
	MsgID uint64
}

// Object 循环对象
type Object struct {
	sendQueue         chan msgObj
	systemQueue       chan string
	recvQueue         chan AIResponse
	recvSyncQueue     chan struct{}
	lock              sync.Mutex
	isResponding      bool
	cancelFunc        context.CancelFunc // 取消当前 LLM 请求
	toolCancelFunc    context.CancelFunc // 取消正在执行中的工具（ExecuteToolCalls）
	summaryCancelFunc context.CancelFunc // 取消正在执行的摘要（SummarySession，Stop()/ESC 可中断）
	ctxCancel         context.CancelFunc // 取消整个循环生命周期
	session           *structs.Chats
	ctx               context.Context
	done              chan struct{}
	closeOnce         sync.Once
	stopped           atomic.Bool // Stop() 已调用标记，防止 cancel 后 AI 继续重试（多协程读写，用原子类型避免 data race）
	// callbackSet 标记 SetCallback 是否已注册。重复注册会产生多个 recvQueue 消费者，
	// 破坏「一条消息一个 recvSyncQueue 令牌」的配对并让回调并发执行（P1-18/F1）。
	callbackSet atomic.Bool
	// callbackWG 跟踪 SetCallback 启动的回调 goroutine，供 WaitCallback 在关库前 join
	// （否则 closeDB 之后回调仍可能访问 sess.DB，use-after-close）。
	callbackWG sync.WaitGroup
}

// queueSize 队列缓冲区大小
const queueSize = 100

// New 创建一个新的循环对象
func New(session *structs.Chats) *Object {
	return &Object{
		sendQueue:     make(chan msgObj, queueSize),
		systemQueue:   make(chan string, queueSize),
		recvQueue:     make(chan AIResponse, queueSize),
		recvSyncQueue: make(chan struct{}, 1),
		lock:          sync.Mutex{},
		session:       session,
		done:          make(chan struct{}),
	}

}

// Start 启动 Demo Loop。主事件循环处理 AI 请求/响应的完整生命周期：
//
//	Idle → (用户输入) → Requesting → Reciving → WaitApprove
//	                                           ↓ (auto-reject)
//	                                           Idle ← (reject/approve)
//
// needCompress 标志在 token 累积超过模型配置的压缩阈值后触发自动摘要
func (p *Object) Start(ctx context.Context) {
	logger.Info("start loop in session %d", p.session.ID)

	// 确保无论 Start() 如何退出都关闭 done 通道，
	// 避免 SetCallback 的 goroutine 泄漏。
	defer p.closeOnce.Do(func() {
		close(p.done)
	})

	// 初始化 ctx/ctxCancel 需加锁：Cancel() 可能在另一 goroutine（如 closeSession）
	// 于 Start 尚未完成初始化时调用，裸读写会触发 data race。
	var cancel context.CancelFunc
	p.lock.Lock()
	p.ctx, cancel = context.WithCancel(ctx)
	p.ctxCancel = cancel
	p.lock.Unlock()
	defer cancel()
	p.session.SetContext(p.ctx)

	session := p.session
	call := func(resp AIResponse) {
		select {
		case p.recvQueue <- resp:
		case <-p.done:
			return
		}
		select {
		case <-p.recvSyncQueue:
		case <-p.done:
		}
	}

	var needCompress bool

	// doAutoSummary 执行自动摘要并发送回调通知（提取的公共逻辑，复用 4 次）。
	// 摘要走可被 Stop()/ESC 取消的独立 context（P1-18/F5）：返回 false 表示摘要被
	// 用户停止，调用方不得继续本轮请求。
	doAutoSummary := func() bool {
		logger.Info("start auto summary in session=%d", session.ID)
		call(AIResponse{SummaryText: "", SummaryFlag: true})
		summaryCtx, finishSummary := p.runWithSummaryCancel()
		summaryText, err := funcs.SummarySession(summaryCtx, session)
		finishSummary()
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				needCompress = false
				call(AIResponse{StopReason: StopReasonUser})
				return false
			}
			call(AIResponse{Error: fmt.Errorf("loop error when auto summary %v", err), StopReason: StopReasonError})
		}
		call(AIResponse{SummaryText: summaryText, SummaryFlag: true})
		needCompress = false
		return true
	}

	// runResponseLoop 启动响应循环：发送请求 → 接收流式响应 → 处理工具调用结果 → 判断是否需要继续
	var runResponseLoop func()
	runResponseLoop = func() {
		loopCount := 0
		// goalEmptyRetries 统计“goal 会话主 agent 空输出打回”的连续次数，用于指数退避。
		goalEmptyRetries := 0
		// 上一轮被 ESC 打断时可能残留内部校验代理（goal-check）的运行时状态：
		// 校验轮没有需要回传给主 agent 的产出，直接清掉，避免新回合先带着校验代理
		// 白跑一次请求（也会让 goal-check 的上下文继续膨胀）。
		if session.CurrentAgentID == agents.GoalCheckInstanceID {
			agents.ClearInternalAgent(session)
		}
		for {
			// Stop() 已调用，跳过此轮 AI 交互
			if p.stopped.Load() {
				call(AIResponse{
					StopReason: StopReasonUser,
				})
				break
			}

			// 手动审批在 runResponseLoop 之外执行工具：进入本轮前先消费 goal-check
			// 打回标记，否则会先带着校验代理请求一次才处理。
			if consumeGoalCheckRejection(session) {
				continue
			}

			thinkingFlag := false
			responseStarted := false

			// 为每次请求创建独立的可取消 context
			responseCtx, responseCancel := context.WithCancel(p.ctx)
			p.lock.Lock()
			p.isResponding = true
			p.cancelFunc = responseCancel
			p.lock.Unlock()

			// 令牌数达到压缩阈值时，在下一轮请求前执行自动摘要
			if needCompress && !doAutoSummary() {
				break
			}

			// sendRequestWithRetry 执行请求，失败时根据配置重试（指数退避）
			var sendRequestWithRetry func() (bool, error)
			sendRequestWithRetry = func() (bool, error) {
				// 重置每轮重试的状态
				thinkingFlag = false
				responseStarted = false

				finish, err := funcs.SendRequest(responseCtx, session, func(delta string, thinkingDelta string, id uint64, usage reqStructs.Usage, agentID *string) error {
					select {
					case <-responseCtx.Done():
						return responseCtx.Err()
					default:
					}
					if thinkingDelta != "" {
						if !thinkingFlag {
							thinkingFlag = true
						}
						if !responseStarted {
							responseStarted = true
						}
					}

					if delta != "" {
						if thinkingFlag {
							thinkingFlag = false
						}
						if !responseStarted {
							responseStarted = true
						}
					}
					call(AIResponse{
						MsgID:           id,
						ThinkingContext: thinkingDelta,
						Content:         delta,
						Usage:           &usage,
						AgentID:         agentID,
					})

					if usage.TotalTokens != 0 {
						// get modelID
						modelID := session.EffectiveModelID()
						modelCfg, ok := config.For(session.Root).Model.Models[int32(modelID)]
						if ok {
							if modelCfg.CompressSize != 0 && usage.TotalTokens >= modelCfg.CompressSize {
								needCompress = true
							}
							if modelCfg.CompressSize == 0 && usage.TotalTokens >= 100000 {
								needCompress = true
							}
						}

					}
					return nil
				})
				return finish, err
			}

			// isEmptyFinalResponse 判断本次请求是否以空响应结束（无正文、无思考、
			// 无工具调用）。非 goal 会话按可重试的运行时异常处理；goal 会话保持
			// 下方 goalEmptyRetries 的无限退避逻辑。
			isEmptyFinalResponse := func(finish bool) bool {
				return finish && strings.TrimSpace(session.Goal) == "" &&
					!responseStarted && !thinkingFlag &&
					session.GetState() != state.StateWaitApprove &&
					session.CurrentAgentID == ""
			}

			finish, err := sendRequestWithRetry()
			if err == nil && isEmptyFinalResponse(finish) {
				err = errEmptyResponse
			}

			// 重试逻辑：未开始流式响应时的错误都重试；流已开始后仅重试
			// 上游断流/解析不完整/读取响应中断等运行时异常，其余错误立即终止。
			if err != nil && (!responseStarted || isRetryableRuntimeError(err)) {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					// 用户主动取消，不重试
					logger.Info("request canceled by user, skip retry")
				} else {
					// goal 会话：无限次数、退避不封顶（防溢出）；未设置 goal 时保持 3 次上限。
					unlimitedRetry := strings.TrimSpace(session.Goal) != ""
					for retryCount := 1; ; retryCount++ {
						// 余额/额度类错误不可恢复：无论是否 goal 会话都立即终止。
						if isFatalRetryError(err) {
							logger.Error("request failed with unrecoverable error, stop retrying: %v", err)
							break
						}
						if !unlimitedRetry && retryCount > maxRetries {
							break
						}
						backoff := retryBackoff(retryCount)
						if unlimitedRetry {
							logger.Warn("request failed (attempt %d, unlimited), retrying in %v: %v",
								retryCount, backoff, err)
						} else {
							logger.Warn("request failed (attempt %d/%d), retrying in %v: %v",
								retryCount, maxRetries, backoff, err)
						}
						call(AIResponse{Retry: &RetryInfo{
							Attempt:   retryCount,
							Backoff:   backoff,
							ErrorText: err.Error(),
						}})

						select {
						case <-time.After(backoff):
						case <-p.ctx.Done():
							goto retryDone
						case <-responseCtx.Done():
							goto retryDone
						case <-p.done:
							goto retryDone
						}

						finish, err = sendRequestWithRetry()
						if err == nil && isEmptyFinalResponse(finish) {
							err = errEmptyResponse
						}
						if err == nil || (responseStarted && !isRetryableRuntimeError(err)) {
							break
						}
						if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							break
						}
					}
				}
			}
		retryDone:

			p.lock.Lock()
			p.isResponding = false
			p.cancelFunc = nil
			p.lock.Unlock()
			responseCancel() // 释放本轮 response context，避免长期会话累积泄漏多级 context

			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					call(AIResponse{
						StopReason: StopReasonUser,
					})
					break
				}
				call(AIResponse{
					Error:      fmt.Errorf("loop error in request: %v", err),
					StopReason: StopReasonError,
				})
				break
			}

			// finish=true 表示 LLM 已完成当前轮响应
			if finish {
				// 若 LLM 发出了工具调用，状态会变为 WaitApprove
				// 等待用户或自动规则决策后才能继续
				if session.GetState() == state.StateWaitApprove {
					if p.handleWaitApprove(session, call, needCompress, doAutoSummary) {
						// goal-check 的 deactivate_agent 刚在工具执行阶段记录打回：
						// 立即消费并回到主 agent，不再带着校验代理请求一轮。
						consumeGoalCheckRejection(session)
						continue
					}
					break
				}

				// 内部 goal-check 轮：调用 deactivate_agent 即打回，否则视为通过。
				if session.CurrentAgentID == agents.GoalCheckInstanceID {
					if consumeGoalCheckRejection(session) {
						continue
					}
					agents.ClearInternalAgent(session)
					// 校验通过 = 任务完成：goal 只服务于当前任务，清空并广播，
					// 避免下一条用户消息继续被旧 goal 校验。
					clearGoalAfterCompletion(session)
					call(AIResponse{StopReason: StopReasonModel})
					break
				}

				// 普通子代理未调用 deactivate_agent 就结束：把最后一段输出回传主 agent，
				// 没有输出时投递明确的报错，然后继续（不再让会话卡在子代理状态）。
				if session.CurrentAgentID != "" {
					if err := agents.AbortAgentWithOutput(session); err != nil {
						logger.Warn("failed to return subagent output: %v", err)
					}
					continue
				}

				// 主 agent 正常结束且设置了 goal：进入 goal-check。
				if strings.TrimSpace(session.Goal) != "" {
					last := agents.LastAgentOutput(session, "")
					if last == "" {
						// 空输出属于明显异常退出：直接打回，按无限重试的指数退避后重跑。
						goalEmptyRetries++
						backoff := retryBackoff(goalEmptyRetries)
						logger.Warn("goal session produced an empty final response, retry in %v (attempt %d)",
							backoff, goalEmptyRetries)
						call(AIResponse{Retry: &RetryInfo{
							Attempt:   goalEmptyRetries,
							Backoff:   backoff,
							ErrorText: "empty response",
						}})
						select {
						case <-time.After(backoff):
						case <-p.ctx.Done():
							call(AIResponse{StopReason: StopReasonUser})
							return
						case <-p.done:
							return
						}
						continue
					}
					goalEmptyRetries = 0
					prompt := "The main agent has just finished. Verify whether it satisfied the session goal.\n\n" +
						"Main agent's final message:\n" + last
					if err := agents.ActivateInternalAgent(session, agents.GoalCheckAgentID,
						agents.GoalCheckInstanceID, prompt); err != nil {
						logger.Warn("failed to activate goal-check agent: %v", err)
						// 无法进入校验时不要卡死：按正常结束处理。
					} else {
						continue
					}
				}

				if !responseStarted && !thinkingFlag {
					call(AIResponse{
						Error:      errors.New("no response"),
						StopReason: StopReasonError,
					})
					break
				}
				call(AIResponse{
					StopReason: StopReasonModel,
				})
				break
			}

			loopCount++
			// goal 会话不受 MaxCallCount 限制：goal-check 可能无限打回，主 agent 需要持续工作。
			maxCallCount := config.For(session.Root).Agent.MaxCallCount
			if strings.TrimSpace(session.Goal) == "" && loopCount >= int(maxCallCount) {
				call(AIResponse{
					Error:      fmt.Errorf("loop count exceeded %d", maxCallCount),
					StopReason: StopReasonError,
				})
				break
			}
		}
	}

	// 处理启动时的待审批状态：从数据库恢复的会话可能有未完成的工具调用
	if session.GetState() == state.StateWaitApprove {
		logger.Info("waiting approve in session=%d", session.ID)
		session.SetToolState(1)
		if p.handleWaitApprove(session, call, false, func() bool { return true }) {
			func() {
				runResponseLoop()
			}()
		}
		session.SetToolState(0)
	}

	// 获取用户输入
	for {
		if needCompress {
			doAutoSummary()
		}
		select {
		case <-p.ctx.Done():
			call(AIResponse{
				StopReason: StopReasonUser,
			})
			return
		default:
		}
		var input string
		var callObj msgObj

		select {
		case notice := <-p.systemQueue:
			input = notice
			callObj = msgObj{Command: msgActionSystem}
		case callObj = <-p.sendQueue:
			input = callObj.Msg
		case <-p.ctx.Done():
			call(AIResponse{
				StopReason: StopReasonUser,
			})
			return
		}
		switch callObj.Command {
		case msgActionSystem:
			// Internal runtime notices are not persisted as user messages.
			// 系统通知也是一轮的起点：ESC 之后 stopped 仍是 true，不清掉的话
			// 这一轮会在第一次检查时就以 StopReasonUser 结束、什么都不做。
			p.stopped.Store(false)
			session.AppendSystemPrompt(input)
			session.ResetLatest()
			runResponseLoop()
		case msgActionSummary:
			logger.Info("start summary in session=%d", session.ID)
			call(AIResponse{
				SummaryText: "",
				SummaryFlag: true,
			})
			// 手动摘要同样使用可被 Stop()/ESC 取消的 context（P1-18/F5）
			summaryCtx, finishSummary := p.runWithSummaryCancel()
			summaryText, err := funcs.SummarySession(summaryCtx, session)
			finishSummary()
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					// 已被用户停止：不重复发送停止事件，等待下一条用户输入
					needCompress = false
					continue
				}
				call(AIResponse{
					Error:      fmt.Errorf("loop error when summary %v", err),
					StopReason: StopReasonError,
				})
			}

			call(AIResponse{
				SummaryText: summaryText,
				SummaryFlag: true,
			})
			// 手动摘要成功后重置，避免循环顶部因 needCompress 仍为 true 再自动摘要一次（双重摘要）
			needCompress = false

			call(AIResponse{
				StopReason: StopReasonUser,
			})
		case msgActionApprove:
			// P1-18/F2 审批身份绑定：命令携带用户实际批准的消息 ID 时，先与当前待审批
			// 消息比对；不一致说明该批准已过期（期间用户又发了新 prompt 并产生了新的
			// 待审批调用），此时既不能执行旧工具，也不能把旧批准套用到新消息上。
			approvedID := callObj.MsgID
			if approvedID != 0 && approvedID != session.GetCurrentMessageID() {
				call(AIResponse{
					Error: fmt.Errorf("loop error when approve: %w (approved msg %d, pending msg %d)",
						request.ErrPendingToolCallChanged, approvedID, session.GetCurrentMessageID()),
					StopReason: StopReasonUser,
				})
				// 不触发新一轮请求：新消息的审批对话框仍在等待用户决策
				continue
			}
			session.SetToolState(1)
			logger.Info("approve tools in session=%d", session.ID)
			restoreToolCtx := p.runWithToolCancel(session)
			// 走 ID 绑定版本：执行前再校验一次消息 ID（防「校验通过后、执行前」被并发替换）
			msgID, err := request.ApproveToolCallsByID(session, approvedID)
			restoreToolCtx()
			session.SetToolState(0)
			if err != nil {
				call(AIResponse{
					Error:      fmt.Errorf("loop error when approve %v", err),
					StopReason: StopReasonUser,
				})
				if errors.Is(err, request.ErrPendingToolCallChanged) {
					continue
				}
			}
			session.SetCurrentMessageID(msgID)
			call(AIResponse{
				MsgID:           msgID,
				ThinkingContext: "",
				Content:         "",
			})

			session.ResetLatest()

			// 显示 AI 响应
			runResponseLoop()
		case msgActionRewind:
			// rewind 会话头到指定历史消息之前（目标消息本身不保留）：仅移动指针，不删除数据（见 structs.RewindTo）。
			// 结果（成功/失败）经回调 Rewind 字段报告，由 server 层广播私有协议
			// alk.cxykevin.top/session/rewind（见 docs/acp/extension.md §2.7）。
			logger.Info("rewind to message %d in session=%d", callObj.MsgID, session.ID)
			rewindErr := structs.RewindTo(session.DB, session.ID, callObj.MsgID)
			if rewindErr != nil {
				logger.Warn("rewind failed in session=%d: %v", session.ID, rewindErr)
			}
			call(AIResponse{
				Rewind: &RewindResult{
					MsgID: callObj.MsgID,
					Err:   rewindErr,
				},
			})
			// 与 /compress 一致：成功按命令轮以 StopReasonUser 收尾；失败并入错误分支
			// （idle refusal + error_msg），由回调报告具体原因。
			if rewindErr != nil {
				call(AIResponse{
					Error:      fmt.Errorf("loop error when rewind %v", rewindErr),
					StopReason: StopReasonError,
				})
				continue
			}
			call(AIResponse{
				StopReason: StopReasonUser,
			})

		default:
			// 新用户输入，重置 stopped 标志
			p.stopped.Store(false)
			input = strings.TrimSpace(input)
			logger.Info("run in session=%d with input \"%s\"", session.ID, input)

			if input == "" {
				continue
			}

			// 处理特殊命令
			if input == "!" {
				input = ""
			} else if callObj.MsgID == 0 {
				// v2：ACP 层（SessionPrompt）已用 ChatWithID 持久化用户消息，MsgID 非 0 时跳过重复插入
				err := funcs.UserAddMsg(session, input, nil)
				if err != nil {
					call(AIResponse{
						Error:      fmt.Errorf("loop error when calling %v", err),
						StopReason: StopReasonError,
					})
				}
			}

			session.ResetLatest()

			// 显示 AI 响应
			runResponseLoop()
		}
	}
}

// Stop 停止当前正在进行的操作，并标记 stopped 防止 AI 继续重试。
//   - LLM 请求阶段：取消 responseCtx，终止流式响应。
//   - 工具执行阶段：
//     1. 取消 toolCancelFunc，通过 session.GetContext() 通知 runCmd 等 kill 进程。
//     2. 调用 session.KillTool()，调用工具注册的直接停止回调（如 kill 进程）。
//   - 空闲阶段：无操作（nothing to stop）。
//
// 注意：Stop 仅停止当前操作，不终止 Loop 主循环。Loop 存活以接收后续 prompt。
func (p *Object) Stop() {
	p.stopped.Store(true)
	p.lock.Lock()
	cancel := p.cancelFunc
	toolCancel := p.toolCancelFunc
	summaryCancel := p.summaryCancelFunc
	p.lock.Unlock()
	if cancel != nil {
		cancel()
	}
	if toolCancel != nil {
		toolCancel()
	}
	// 摘要请求此前只受 SummaryTimeout(120s) 限制：ESC 后主循环最多要等 2 分钟
	// 才能响应下一条输入（P1-18/F5）。这里取消摘要的独立 context，立即中断网络请求。
	if summaryCancel != nil {
		summaryCancel()
	}
	// 调用工具注册的直接停止函数（所有工具通用的中断入口）
	if p.session != nil {
		p.session.KillTool()
	}
}

// Cancel 终止整个 Loop 生命周期（而非仅当前请求）。
// 调用后 Start() 主循环退出，所有等待中的消息被丢弃。
func (p *Object) Cancel() {
	p.closeOnce.Do(func() {
		close(p.done)
	})
	// ctxCancel 由 Start() 在 loop goroutine 中初始化，此处跨 goroutine 读取需加锁
	p.lock.Lock()
	cancel := p.ctxCancel
	p.lock.Unlock()
	if cancel != nil {
		cancel()
	}
}

// handleWaitApprove 统一处理 WaitApprove 状态的审批逻辑。
// 在每个分支中通过 call() 发送 AIResponse 回调。
// 返回 shouldContinue — 为 true 时调用方应 continue 下一轮 LLM 请求。
// needCompress 和 doAutoSummary 用于在拒绝后自动摘要。
func (p *Object) handleWaitApprove(session *structs.Chats, call func(AIResponse), needCompress bool, doAutoSummary func() bool) (shouldContinue bool) {
	restoreToolCtx := p.runWithToolCancel(session)
	autoHandled, approved, pendingTools, msgID, pErr := funcs.AutoHandlePendingToolCalls(session)
	restoreToolCtx()

	if pErr != nil {
		// ESC（Stop）取消工具 context 时，执行中的工具会以 context canceled 失败。
		// 这不是错误：按用户停止收尾，客户端才不会把"用户按了停止"显示成报错。
		if p.stopped.Load() && (errors.Is(pErr, context.Canceled) || errors.Is(pErr, context.DeadlineExceeded)) {
			call(AIResponse{StopReason: StopReasonUser})
			return false
		}
		call(AIResponse{
			Error:      fmt.Errorf("loop error in pending tool calls: %v", pErr),
			StopReason: StopReasonError,
		})
		return false
	}

	if autoHandled {
		if approved {
			// 对齐手动批准（msgActionApprove）：工具已执行完毕，需立即标记 completed
			// 并触发空回调广播 final tool_call 状态。否则 final 条目会残留到下一轮
			// SendRequest 的流式回调才被 TakeFinalToolCalling 取出广播，而此刻 ToolState
			// 已被 SendRequest 重置为 0，tool_call_update 的 status 会错误地显示为 pending。
			session.SetToolState(1)
			call(AIResponse{
				MsgID:           msgID,
				ThinkingContext: "",
				Content:         "",
			})
			session.SetToolState(0)
			return true
		}
		// auto-rejected：标记工具状态为已取消，无论主会话还是子代理都继续
		session.SetToolState(2)
		// 先发送空回调广播 cancelled，然后继续下一轮 LLM
		call(AIResponse{
			MsgID:           0,
			ThinkingContext: "",
			Content:         "",
		})
		if session.CurrentAgentID != "" {
			funcs.SubAgentReject(session)
		}
		return true
	}

	// 手动审批
	if len(pendingTools) > 0 {
		if session.CurrentAgentID != "" {
			funcs.SubAgentReject(session)
			return true
		}
		call(AIResponse{
			MsgID:       msgID,
			PendingTool: &pendingTools,
			StopReason:  StopReasonPendingTool,
		})
		return false
	}

	// 无 pending tools（异常路径）
	session.SetToolState(2)
	if session.CurrentAgentID != "" {
		funcs.SubAgentReject(session)
		return true
	}
	if needCompress && !doAutoSummary() {
		return false
	}
	call(AIResponse{StopReason: StopReasonModel})
	return false
}

// runWithSummaryCancel 为摘要请求（SummarySession）建立可被 Stop()/ESC 取消的独立 context。
// 返回的 finish 函数负责清理注册并释放该 context；摘要结束后必须调用。
func (p *Object) runWithSummaryCancel() (context.Context, func()) {
	summaryCtx, summaryCancel := context.WithCancel(p.ctx)
	p.lock.Lock()
	p.summaryCancelFunc = summaryCancel
	p.lock.Unlock()
	return summaryCtx, func() {
		p.lock.Lock()
		p.summaryCancelFunc = nil
		p.lock.Unlock()
		summaryCancel()
	}
}

// runWithToolCancel 在工具执行期间设置可取消的上下文，使 Stop() 能够中断正在执行的工具。
// 返回 restore 函数，调用后恢复原始 session 上下文并清理 toolCancelFunc。
// 使用方式：defer p.runWithToolCancel(session)()
func (p *Object) runWithToolCancel(session *structs.Chats) func() {
	toolCtx, toolCancel := context.WithCancel(p.ctx)
	p.lock.Lock()
	p.toolCancelFunc = toolCancel
	p.lock.Unlock()
	oldCtx := session.GetContext()
	session.SetContext(toolCtx)
	return func() {
		p.lock.Lock()
		p.toolCancelFunc = nil
		p.lock.Unlock()
		toolCancel()
		session.SetContext(oldCtx)
	}
}

// Chat 将用户消息发送到循环的处理队列。队列满时返回错误而非阻塞。
// refers 参数用于消息引用（前端指定上下文片段）。
// NotifySystem queues an internal runtime notice without persisting a user message.
func (p *Object) NotifySystem(notice string) error {
	if strings.TrimSpace(notice) == "" {
		return fmt.Errorf("system notice is empty")
	}
	select {
	case <-p.done:
		return fmt.Errorf("loop is stopped")
	default:
	}
	select {
	case <-p.done:
		return fmt.Errorf("loop is stopped")
	case p.systemQueue <- notice:
		return nil
	default:
		return fmt.Errorf("system notice queue full")
	}
}

// Done returns a channel closed when the loop lifecycle ends.
func (p *Object) Done() <-chan struct{} { return p.done }

func (p *Object) Chat(msg string, refers []any) error {
	obj := msgObj{
		Msg:    msg,
		Refers: refers,
	}
	select {
	case p.sendQueue <- obj:
		return nil
	default:
		return fmt.Errorf("send msg error: send queue full")
	}
}

// ChatWithID 同 Chat，但携带已由 ACP 层持久化的用户消息 DB ID。
// 循环处理该消息时跳过重复插入（避免 DB/回放中出现两条相同的用户消息）。
func (p *Object) ChatWithID(msg string, msgID uint64, refers []any) error {
	obj := msgObj{
		Msg:    msg,
		Refers: refers,
		MsgID:  msgID,
	}
	select {
	case p.sendQueue <- obj:
		return nil
	default:
		return fmt.Errorf("send msg error: send queue full")
	}
}

// ChangeModel 切换当前会话使用的 AI 模型。
// 先验证模型 ID 有效性，再更新会话记录中的模型选择。
func (p *Object) ChangeModel(modelID int) error {
	_, err := funcs.GetModelInfoFor(p.session.Root, int32(modelID))
	if err != nil {
		return fmt.Errorf("change model error: %v", err)
	}
	err = funcs.SelectModel(p.session, int32(modelID))
	if err != nil {
		return fmt.Errorf("change model error: %v", err)
	}
	return nil
}

// Summary 请求对当前对话进行摘要压缩，发送 msgActionSummary 指令到处理队列。
// 用于在 token 数接近模型限制时清理上下文。
func (p *Object) Summary() error {
	obj := msgObj{
		Command: msgActionSummary,
	}
	select {
	case p.sendQueue <- obj:
		return nil
	default:
		return fmt.Errorf("summary error: send queue full")
	}
}

// Rewind 请求把会话头（活跃分支末端）移动到指定历史消息的前一条，发送
// msgActionRewind 指令到处理队列。rewind 不删除任何消息：目标消息本身及其之后
// 的消息保留为旁支，可再次 rewind 移回（见 structs.RewindTo）。处理结果（含失败
// 原因）经回调的 Rewind 字段报告，由 server 层广播给会话的所有客户端。
func (p *Object) Rewind(msgID uint64) error {
	obj := msgObj{
		Command: msgActionRewind,
		MsgID:   msgID,
	}
	select {
	case p.sendQueue <- obj:
		return nil
	default:
		return fmt.Errorf("rewind error: send queue full")
	}
}

// Approve 审批待处理的工具调用，发送 msgActionApprove 指令到处理队列。
// 用户确认后执行工具调用，然后将结果继续发给 LLM。
//
// P1-18/F2：在入队时捕获当前待审批消息 ID，作为审批身份随命令传递；执行时若该
// 消息已不是待审批消息则拒绝执行（见 msgActionApprove 分支）。调用方若能提供
// 用户点击审批时对应的消息 ID（server/actions 的 pendingMsgID），应改用
// ApproveWithID 以避免此处读取与点击之间的竞态。
func (p *Object) Approve() error {
	if p.session == nil {
		return fmt.Errorf("approve error: session not initialized")
	}
	return p.ApproveWithID(p.session.GetCurrentMessageID())
}

// ApproveWithID 同 Approve，但显式携带用户实际批准的消息 ID（审批身份绑定）。
// msgID == 0 表示未携带身份，退化为 Approve 的原有语义。
func (p *Object) ApproveWithID(msgID uint64) error {
	obj := msgObj{
		Command: msgActionApprove,
		MsgID:   msgID,
	}
	select {
	case p.sendQueue <- obj:
		return nil
	default:
		return fmt.Errorf("approve error: send queue full")
	}
}

// SetCallback 注册 AI 响应回调函数。在独立 goroutine 中循环读取 recvQueue，
// 将 AIResponse 对象传递给 UI 层进行处理。通过 recvSyncQueue 实现背压同步。
//
// 使用双 chan select 而非 busy-poll + sleep，idle 时 goroutine 挂起不消耗 CPU。
//
// P1-18/F1 修复：
//  1. 每个响应的回调都带 recover：此前回调 panic 会直接杀死消费 goroutine，
//     此后 call() 的发送方永远阻塞在 <-recvSyncQueue（只有 p.done 能解除，
//     而 Start 正阻塞在 call() 中）→ 真死锁。
//  2. 无论回调是否 panic 都释放 recvSyncQueue 令牌，保证「一条消息一个令牌」配对；
//     消费 goroutine 退出时也不卡在令牌发送上（select p.done）。
//  3. 重复注册被拒绝：多个消费者会并发处理同一轮响应，破坏回调的顺序假设。
//  4. 消费 goroutine 纳入 callbackWG，配合 WaitCallback 让会话释放在 closeDB
//     之前确认回调已退出（否则回调仍可能访问 sess.DB，use-after-close）。
func (p *Object) SetCallback(callFunc func(AIResponse)) {
	if callFunc == nil {
		return
	}
	if !p.callbackSet.CompareAndSwap(false, true) {
		logger.Warn("SetCallback called more than once, ignoring duplicate registration")
		return
	}
	p.callbackWG.Go(func() {
		for {
			select {
			case resp := <-p.recvQueue:
				p.invokeCallback(callFunc, resp)
				// 通知发送方已完成处理；p.done 已关闭（循环退出/取消）时立即放弃，
				// 避免消费 goroutine 卡在令牌发送上无法 join。
				select {
				case p.recvSyncQueue <- struct{}{}:
				case <-p.done:
					return
				}
			case <-p.done:
				return
			}
		}
	})
}

// invokeCallback 调用回调并捕获 panic：单个响应处理失败不得杀死消费者 goroutine、
// 阻塞整个 loop 主循环。
func (p *Object) invokeCallback(callFunc func(AIResponse), resp AIResponse) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("recovered from AI response callback panic: %v\n%s", r, debug.Stack())
		}
	}()
	callFunc(resp)
}

// WaitCallback 等待 SetCallback 注册的回调 goroutine 退出，返回是否在超时前退出。
// timeout <= 0 表示无限等待。必须在 closeDB 之前调用：Cancel() 只是异步信号，
// 回调 goroutine 可能仍在向客户端广播并访问会话 DB。
func (p *Object) WaitCallback(timeout time.Duration) bool {
	if p.callbackSet.Load() {
		done := make(chan struct{})
		go func() {
			p.callbackWG.Wait()
			close(done)
		}()
		if timeout <= 0 {
			<-done
			return true
		}
		select {
		case <-done:
			return true
		case <-time.After(timeout):
			return false
		}
	}
	return true
}
