package actions

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"

	"strings"
	"sync"
	"time"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/context/codebase"
	"github.com/cxykevin/alkaid0/context/lsp"
	"github.com/cxykevin/alkaid0/product"
	"github.com/cxykevin/alkaid0/provider/mask"
	"github.com/cxykevin/alkaid0/provider/phrase"
	"github.com/cxykevin/alkaid0/stats"
	"github.com/cxykevin/alkaid0/ui/funcs"
	u "github.com/cxykevin/alkaid0/utils"
)

// cmdObj cmd 对象描述
type cmdObj struct {
	Description string
	Hint        string
	// NoCmdMessage 为 true 时，命令轮不广播命令文本 user_message（命令 Function 内部自行
	// 以更有意义的内容广播 user_message：/s 广播短语展开文本，/init 广播命令字符串本身）。
	NoCmdMessage bool
	// Silent 为 true 时，命令轮不产生任何会话可见的副作用：既不广播命令文本
	// user_message，也不广播 running/idle 状态更新。用于只修改服务端本地状态、
	// 不参与对话的命令（如 /background）：既不在会话时间线里留下命令痕迹，
	// 也不会打断正在进行的回合的客户端状态。命令错误仍经 RPC 返回给调用方。
	// 命令自身仍可主动推送状态快照（如 /background 的
	// alk.cxykevin.top/session/background），这类事件不影响回合状态。
	Silent bool
	// Hidden 为 true 时，命令不进入 available_commands_update 与 /help 列表
	// （内部命令，仍可由客户端正常调用，如 /__alk_rewind）。
	Hidden bool
	// Queueable 返回 true 时，该命令进入会话消息队列（与普通 prompt 同队列），
	// 由 dispatcher 在会话空闲时执行；nil 表示命令立即返回、不入队。
	// 目前只有参与 loop 的命令需要入队：/compress、/__alk_rewind、/init、/s <phrase>。
	Queueable func(arg string) bool
	Function  func(*sessionObj, string) (bool, error)
}

// broadcastCmdText 广播命令回复文本，携带独立 cmd_ messageId。
// 前端按 messageId 关联消息：缺 messageId 的命令回复会被合并进之前的消息，
// 补上独立 messageId 后作为一条新消息展示（协议 cmd_<chatID>_<seq> 格式）。
func broadcastCmdText(obj *sessionObj, text string) {
	sessionID := cwd2SessionID(obj.cwd, obj.id)
	// 命令回复是整段文本（不是流式增量），直接按客户端脱敏配置整段替换。
	// 广播层对 agent_message_chunk 会跳过处理（流式 chunk 已由 loop 脱敏），
	// 因此这里必须显式处理；/mask add 的回复就属于这种情况。
	if cm := obj.clientMasker(); cm != nil {
		text = cm.Text(text)
	}
	_ = broadcastSessionUpdate(sessionID, SessionUpdate{
		SessionID: sessionID,
		Update: SessionUpdateUpdate{
			SessionUpdate: "agent_message_chunk",
			MessageID:     cmdMsgID(obj),
			Content: u.H{
				"type": "text",
				"text": text,
			},
		},
	}, 0)
}

// indexRuns 记录正在进行中的 /index（键为规范化后的绝对工作目录）。
//
// 第二次 /index 若直接进入 codebase.RunIndex，会在其 indexingLocks 并发检查**之前**
// 覆盖 indexCancels[cwd]（见 context/codebase/index.go 的赋值顺序），使第一次索引
// 的 cancel 句柄丢失、/index cancel 变成空操作。这里在 actions 层先做互斥，
// 保证同一工作目录同时只有一个索引运行、其取消句柄不会被覆盖。
var indexRuns = struct {
	mu sync.Mutex
	m  map[string]struct{}
}{m: map[string]struct{}{}}

// beginIndexRun 登记一个索引运行；该目录已有索引在跑时返回 false。
func beginIndexRun(key string) bool {
	indexRuns.mu.Lock()
	defer indexRuns.mu.Unlock()
	if _, ok := indexRuns.m[key]; ok {
		return false
	}
	indexRuns.m[key] = struct{}{}
	return true
}

// endIndexRun 注销索引运行登记。
func endIndexRun(key string) {
	indexRuns.mu.Lock()
	delete(indexRuns.m, key)
	indexRuns.mu.Unlock()
}

// parseRewindMsgID 解析 /__alk_rewind 的目标消息：接受协议 messageId（msg_<dbID>，
// 见 docs/acp/extension.md §5.3）与裸 DB ID 两种写法。
func parseRewindMsgID(arg string) (uint64, error) {
	s := strings.TrimSpace(arg)
	if s == "" {
		return 0, fmt.Errorf("Usage: /__alk_rewind {msgid}")
	}
	id, err := strconv.ParseUint(strings.TrimPrefix(s, "msg_"), 10, 64)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("invalid msgid %q: expected msg_<dbID>", s)
	}
	return id, nil
}

// availableCommandList 构造 available_commands_update 的命令列表。
// 隐藏命令（cmdObj.Hidden，如 /__alk_rewind）不向前端列出。
func availableCommandList() []any {
	availableCommands := make([]any, 0, len(commandMaps))
	for i, v := range commandMaps {
		if v.Hidden {
			continue
		}
		availableCommands = append(availableCommands, u.H{
			"name":        strings.TrimLeft(i, "/"),
			"description": v.Description,
			"input": u.H{
				"type": "text",
				"hint": v.Hint,
			},
		})
	}
	slices.SortFunc(availableCommands, func(a, b any) int {
		nameA := a.(u.H)["name"].(string)
		nameB := b.(u.H)["name"].(string)
		return strings.Compare(nameA, nameB)
	})
	return availableCommands
}

// commandMaps 存储所有聊天命令及其对应处理函数
var commandMaps = map[string]*cmdObj{
	"/compress": {
		Description: "Compress the history",
		Hint:        "(no args)",
		Queueable:   func(string) bool { return true },
		Function: func(obj *sessionObj, _ string) (bool, error) {
			err := obj.loop.Summary()
			if err != nil {
				return false, err
			}
			return true, nil
		},
	},
	// /__alk_rewind 内部隐藏命令：把会话头（活跃分支末端）移动到指定历史消息的
	// 前一条（rewind；目标消息本身不保留）。不删除任何消息、不改变会话身份；处理
	// 结果经私有协议 alk.cxykevin.top/session/rewind 广播给会话的所有客户端（见 docs/acp/extension.md §2.7）。
	"/__alk_rewind": {
		Description: "Internal hidden command: rewind the session head to just before the given message",
		Hidden:      true,
		Queueable:   func(string) bool { return true },
		Hint:        "{msgid}",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			msgID, err := parseRewindMsgID(arg)
			if err != nil {
				return false, err
			}
			if err := obj.loop.Rewind(msgID); err != nil {
				return false, err
			}
			// 异步命令：实际 rewind 由 loop 处理，结果（含失败）由回调广播。
			return true, nil
		},
	},
	"/feedback": {
		Description: "Submit feedback to the feedback server",
		Hint:        "<feedback content>",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			return feedbackCommand(obj, arg)
		},
	},
	"/reload": {
		Description: "Reload config file from disk",
		Hint:        "(no args)",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			config.Reload()
			return false, nil
		},
	},
	"/background": {
		Description: "Set background mode on/off — keep session alive after all clients disconnect",
		Hint:        "on|off",
		Silent:      true,
		Function: func(obj *sessionObj, arg string) (bool, error) {
			arg = strings.TrimSpace(strings.ToLower(arg))
			sessionID := cwd2SessionID(obj.cwd, obj.id)
			switch arg {
			case "on":
				obj.background.Store(true)
				broadcastBackgroundUpdate(sessionID, true)
				return false, nil
			case "off":
				obj.background.Store(false)
				broadcastBackgroundUpdate(sessionID, false)
				return false, nil
			default:
				return false, fmt.Errorf("Usage: /background on|off")
			}
		},
	},
	"/index": {
		Description: "Build codebase index (extract LSP symbols → submit embedding tasks). Subcommands: clean (clear db), status (show progress), cancel (stop running index), lsp-reset (reset LSP fail counters), history [limit] (index all sessions' turns in background)",
		Hint:        "(no args) or 'clean' | 'status' | 'cancel' | 'lsp-reset' | 'history [limit]'",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			sessionID := cwd2SessionID(obj.cwd, obj.id)
			fields := strings.Fields(strings.TrimSpace(arg))
			sub := ""
			if len(fields) > 0 {
				sub = fields[0]
			}
			switch sub {
			case "history":
				limit := 0
				if len(fields) > 1 {
					limit, _ = strconv.Atoi(fields[1])
					if limit < 0 {
						limit = 0
					}
				}
				broadcastFn := func(status codebase.IndexStatus) {
					_ = broadcastSessionUpdate(sessionID, SessionUpdate{
						SessionID: sessionID,
						Update: SessionUpdateUpdate{
							SessionUpdate: "alk.cxykevin.top/context/embedding/status",
							Content:       status,
						},
					}, 0)
				}
				broadcastFn(codebase.IndexStatus{Status: "scanning"})
				go func() {
					indexAllHistory(obj.cwd, limit, broadcastFn)
					broadcastFn(codebase.IndexStatus{Status: "completed"})
				}()
				broadcastCmdText(obj, "History indexing started in background (already indexed turns are skipped).")
				return false, nil
			case "clean":
				lsp.ResetLSPFailures()
				if err := codebase.CleanDirectory(obj.cwd); err != nil {
					return false, fmt.Errorf("clean codebase: %w", err)
				}
				broadcastStateUpdate(sessionID, "idle", "end_turn", "")
				return false, nil
			case "lsp-reset":
				lsp.ResetLSPFailures()
				broadcastCmdText(obj, "LSP failure counters reset.")
				return false, nil
			case "status":
				status := codebase.GetIndexStatus(obj.cwd)
				r := "No index in progress."
				if status != nil {
					switch status.Status {
					case "completed":
						r = fmt.Sprintf("Index: **completed** | %d items indexed.", status.Processed)
					case "error":
						r = fmt.Sprintf("Index: **error** | %s", status.Error)
					default:
						r = fmt.Sprintf("Indexing: **%s** | %d/%d processed | %d remaining | current: %s",
							status.Status, status.Processed, status.Total, status.Remaining, status.CurrentFile)
					}
				}
				broadcastCmdText(obj, r)
				return false, nil
			case "cancel":
				lsp.ResetLSPFailures()
				if err := codebase.CancelIndex(obj.cwd); err != nil {
					return false, fmt.Errorf("cancel index: %w", err)
				}
				broadcastCmdText(obj, "Index cancelled.")
				return false, nil
			default:
				lsp.ResetLSPFailures()
				// arg 为空或其他情况 → 开始索引
			}
			absCwd, err := filepath.Abs(obj.cwd)
			if err != nil {
				return false, fmt.Errorf("resolve workspace: %w", err)
			}
			// 已有索引运行时拒绝，避免覆盖其 cancel 句柄（见 indexRuns 注释）
			if !beginIndexRun(absCwd) {
				broadcastCmdText(obj, "Index is already running for this workspace. Use /index cancel to stop it.")
				return false, nil
			}
			go func() {
				defer endIndexRun(absCwd)
				broadcastFn := func(status codebase.IndexStatus) {
					_ = broadcastSessionUpdate(sessionID, SessionUpdate{
						SessionID: sessionID,
						Update: SessionUpdateUpdate{
							SessionUpdate: "alk.cxykevin.top/context/embedding/status",
							Content:       status,
						},
					}, 0)
				}
				broadcastFn(codebase.IndexStatus{Status: "scanning"})
				if err := codebase.RunIndex(context.Background(), obj.cwd, broadcastFn); err != nil {
					broadcastFn(codebase.IndexStatus{
						Status: "error",
						Error:  err.Error(),
					})
					return
				}
				broadcastFn(codebase.IndexStatus{Status: "completed"})
				indexTempfs(obj.cwd)
				// 全量索引完成后补一次会话历史索引（仍在本后台 goroutine 内，
				// 与 indexTempfs 的 loadDB/closeDB 串行，避免并发关闭连接）。
				indexAllHistory(obj.cwd, 0, nil)
			}()
			return false, nil
		},
	},
	"/init": {
		Description: "Analyze the codebase and generate an AGENTS.md guidance file",
		Hint:        "(no args)",
		// 命令文本不广播原始 user_message：Function 内先持久化 "/init" 用户消息
		// （回放/直播一致），再以该消息的真实 msg_ messageId 自行广播。
		NoCmdMessage: true,
		Queueable:    func(string) bool { return true },
		Function: func(obj *sessionObj, _ string) (bool, error) {
			// 历史记录命令字符串本身，而不是展开后的初始化指令（客户端直播/回放看到的都是 "/init"）；
			// 历史回放时由 build 层固定注入 init 提示词，见 provider/request/build replayUserContent。
			sessionID := cwd2SessionID(obj.cwd, obj.id)
			userMsgID, err := funcs.UserAddMsgWithID(obj.session, "/init", nil)
			if err != nil {
				return false, fmt.Errorf("failed to add user message: %v", err)
			}
			_ = broadcastSessionUpdate(sessionID, SessionUpdate{
				SessionID: sessionID,
				Update: SessionUpdateUpdate{
					SessionUpdate: "user_message",
					MessageID:     msgID(userMsgID),
					Content:       []u.H{{"type": "text", "text": "/init"}},
				},
			}, 0)
			if err := obj.loop.ChatWithID("/init", userMsgID, nil); err != nil {
				return false, err
			}
			return true, nil
		},
	},
	"/mask": {
		Description: "Manage custom mask values — add <value> masks a value outbound and restores it in the response, del <value> stops masking it, clean [--force] evicts stale key mappings now",
		Hint:        "add <value> | del <value> | clean [--force]",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			parts := strings.SplitN(strings.TrimSpace(arg), " ", 2)
			// clean 不带 <value>，单独分支处理（触发一次映射淘汰，见 maskevict.go）。
			if op := strings.ToLower(strings.TrimSpace(parts[0])); op == "clean" {
				extra := ""
				if len(parts) > 1 {
					extra = strings.TrimSpace(parts[1])
				}
				msg, err := maskCleanCommand(obj, extra)
				if err != nil {
					return false, err
				}
				broadcastCmdText(obj, msg)
				return false, nil
			}
			if len(parts) != 2 {
				return false, fmt.Errorf("Usage: /mask add <value> | /mask del <value> | /mask clean [--force]")
			}
			op, val := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
			if val == "" {
				return false, fmt.Errorf("Usage: /mask add <value> | /mask del <value>")
			}
			var (
				msg string
				err error
			)
			// 演示/直播模式下回复里不能回显待脱敏值：add 后映射虽已存在、Text 能替换，
			// 但 del 会先删掉映射（Text 已无法识别），所以统一用占位符展示。
			shown := val
			if cfg := config.For(obj.session.Root).DataMask; cfg.Enable && cfg.MaskClientMessages {
				shown = "***"
			}
			switch op {
			case "add":
				// 引擎禁用时 AddCustom 只会往 DB 里写一条永远不生效的记录，
				// 却回复"已脱敏"。必须显式失败，避免用户误以为敏感值已被保护。
				if !config.For(obj.session.Root).DataMask.Enable {
					return false, fmt.Errorf("data mask is disabled (DataMask.Enable=false); /mask add has no effect")
				}
				err = mask.AddCustom(obj.session.DB, val)
				if err == nil {
					msg = fmt.Sprintf("**mask added**: `%s` 会在请求出站前脱敏，并在 AI 响应中还原为原文。", shown)
				}
			case "del":
				err = mask.DelCustom(obj.session.DB, val)
				if err == nil {
					msg = fmt.Sprintf("**mask removed**: `%s` 不再脱敏。", shown)
				}
			default:
				return false, fmt.Errorf("unknown operation %q, usage: add | del", op)
			}
			if err != nil {
				return false, err
			}
			broadcastCmdText(obj, msg)
			return false, nil
		},
	},
	"/title": {
		Description: "Set the conversation title, or reset it (no args) to fall back to the AI-generated title",
		Hint:        "[title text]",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			return false, titleCommand(obj, strings.TrimSpace(arg))
		},
	},
	"/goal": {
		Description: "Show, set, or clear the session goal. A goal is immutable for the AI once set; /goal can replace or clear it",
		Hint:        "[goal text] | clear",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			return false, goalCommand(obj, strings.TrimSpace(arg))
		},
	},
	"/s": {
		Description:  "Send a configured phrase — /s <short> expands the phrase to its full text and sends it to the model; /s with no args lists all configured phrases",
		Hint:         "[short]",
		NoCmdMessage: true, // 命令文本不广播 user_message，Function 内部广播短语展开内容
		// /s 无参数时只是列出短语（立即返回），只有带短语参数才参与 loop。
		Queueable: func(arg string) bool { return strings.TrimSpace(arg) != "" },
		Function: func(obj *sessionObj, arg string) (bool, error) {
			arg = strings.TrimSpace(arg)
			if arg == "" {
				// 无参数：列出所有短语
				broadcastCmdText(obj, phrase.ListTextFor(obj.session.Root))
				return false, nil
			}
			p, ok := phrase.LookupFor(obj.session.Root, arg)
			if !ok {
				return false, fmt.Errorf("unknown phrase %q — use /s to list configured phrases", arg)
			}
			// 翻译为一条用户消息（user_message）+ 正常 AI 回复：
			// 短语原始内容原样入库（跳过提示词预处理，不做 code/log 段抽取），
			// 保证入库、回显、模型输入都是短语原文；以真实 msgID 广播 user_message（短语原文），
			// 再 ChatWithID 入队触发 AI（loop 据 MsgID 跳过重复插入）。
			sessionID := cwd2SessionID(obj.cwd, obj.id)
			userMsgID, err := funcs.UserAddMsgWithIDRaw(obj.session, p.Text, nil)
			if err != nil {
				return false, fmt.Errorf("failed to add user message: %v", err)
			}
			_ = broadcastSessionUpdate(sessionID, SessionUpdate{
				SessionID: sessionID,
				Update: SessionUpdateUpdate{
					SessionUpdate: "user_message",
					MessageID:     msgID(userMsgID),
					Content:       []u.H{{"type": "text", "text": p.Text}},
				},
			}, 0)
			if err := obj.loop.ChatWithID(p.Text, userMsgID, nil); err != nil {
				return false, err
			}
			return true, nil
		},
	},
	"/usage": {
		Description: "Show global token usage statistics, or reset them",
		Hint:        "(no args) | reset",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			if strings.TrimSpace(arg) == "reset" {
				// 无论写盘成败都广播确认：内存统计已清零，写盘失败仅警告（避免前端静默无反馈）
				resetErr := stats.Reset()
				msg := "Token usage reset."
				if resetErr != nil {
					msg = fmt.Sprintf("Token usage reset (in-memory). ⚠️ 持久化写盘失败: %v", resetErr)
				}
				broadcastCmdText(obj, msg)
				return false, nil
			}
			broadcastCmdText(obj, formatUsage(stats.Snapshot()))
			return false, nil
		},
	},
	"/version": {
		Description: "Show Alkaid0 version information",
		Hint:        "(no args)",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			versionInfo := fmt.Sprintf(`**Version:**
  - Version: **%s** (Number %d)
  - Commit ID: %s
**Build:**
  - Time: %d
  - Note: %s
**System:**
  - OS: %s
  - Arch: %s
  - Current Time: %d`,
				product.Version,
				product.VersionID,
				product.CommitID,
				product.BuildTime,
				product.BuildNote,
				runtime.GOOS,
				runtime.GOARCH,
				time.Now().Unix(),
			)
			broadcastCmdText(obj, versionInfo)
			return false, nil
		},
	},
}

func init() {
	commandMaps["/help"] = &cmdObj{
		Description: "Show this help message",
		Hint:        "(no args)",
		Function: func(obj *sessionObj, arg string) (bool, error) {
			var b strings.Builder
			b.WriteString("**Available commands:**\n\n")
			type cmdEntry struct {
				name string
				hint string
				desc string
			}
			entries := make([]cmdEntry, 0, len(commandMaps))
			for name, cmd := range commandMaps {
				if cmd.Hidden {
					continue
				}
				entries = append(entries, cmdEntry{name, cmd.Hint, cmd.Description})
			}
			slices.SortFunc(entries, func(a, b cmdEntry) int { return cmp.Compare(a.name, b.name) })
			for _, e := range entries {
				b.WriteString(fmt.Sprintf("  **%s** %s\n  > %s\n", e.name, e.hint, e.desc))
			}
			broadcastCmdText(obj, b.String())
			return false, nil
		},
	}
}
