package run

import (
	"context"
	_ "embed" // embed
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/cxykevin/alkaid0-command-runner/pythonenv"
	"github.com/cxykevin/alkaid0-command-runner/sandbox"
	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/internal/shellutil"
	"github.com/cxykevin/alkaid0/library/json"
	"github.com/cxykevin/alkaid0/log"
	"github.com/cxykevin/alkaid0/prompts"
	"github.com/cxykevin/alkaid0/provider/parser"
	"github.com/cxykevin/alkaid0/storage/structs"
	"github.com/cxykevin/alkaid0/tools/actions"
	"github.com/cxykevin/alkaid0/tools/index"
	"github.com/cxykevin/alkaid0/tools/toolobj"
	"github.com/cxykevin/alkaid0/tools/tools/trace"
	u "github.com/cxykevin/alkaid0/utils"
	"github.com/shirou/gopsutil/v4/host"
)

const toolName = "run"

// sysVerOnce 惰性初始化系统版本信息（线程安全）
var sysVerOnce = sync.OnceValue(func() string {
	info, err := host.Info()
	if err != nil {
		return "unknown"
	}
	return info.Platform + " " + info.PlatformVersion
})

//go:embed prompt.md
var prompt string

//go:embed prompt_sys.md
var promptSys string

var templateSys = prompts.Load("tools:run:sys", promptSys)

var logger = log.New("tools:run")

var paras = map[string]parser.ToolParameters{
	"type": {
		Type:        parser.ToolTypeString,
		Required:    true,
		Description: "A Enum decided which type of task want to do. Must Be First Parameter. Enum: [\"shell\", \"sleep\", \"wait\", \"kill\", \"python\"]",
	},
	"reason": {
		Type:        parser.ToolTypeString,
		Required:    true,
		Description: "A short(<=20 words) reason of this task. Must Be Second Parameter",
	},
	"command": {
		Type:        parser.ToolTypeString,
		Required:    true,
		Description: `Command or program will be run. For "sleep" type, it must be an int number representing seconds to wait. For "wait" type, it must be the run id returned by a background run. For "python" type, it must be complete Python source code (passed as the interpreter's -c argument). Must Be Third Parameter`,
	},
	"timeout": {
		Type:        parser.ToolTypeNumber,
		Required:    false,
		Description: "Timeout of the command. Default is 60(seconds). If it will not be run in background(default), it must less than 300(seconds). If run in background, default is no timeout and no limit. Only avaible in \"shell\" and \"python\" type",
	},
	"sandbox": {
		Type:        parser.ToolTypeBoolean,
		Required:    false,
		Description: "Whether run in sandbox. Some type don't support this parameter. Default is true. Only avaible in \"shell\" and \"python\" type",
	},
	"background": {
		Type:        parser.ToolTypeBoolean,
		Required:    false,
		Description: "Whether run in background. Default is false. If true, the command runs asynchronously: a temp object is created immediately and its path returned as run id, updated every 60 seconds until the command finishes. Only avaible in \"shell\" and \"python\" type",
	},
}

// PassInfo 传递信息
type PassInfo struct {
	From        string
	Description string
	Parameters  map[string]any
}

func asInt32(p *any) (int32, bool) {
	if p == nil {
		return 0, false
	}
	switch v := (*p).(type) {
	case int32:
		return v, true
	case int:
		return int32(v), true
	case int64:
		return int32(v), true
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		return int32(v), true
	case string:
		i, err := strconv.Atoi(v)
		if err != nil {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return 0, false
			}
			return int32(f), true
		}
		return int32(i), true
	case json.StringSlot:
		s := string(v)
		i, err := strconv.Atoi(s)
		if err != nil {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return 0, false
			}
			return int32(f), true
		}
		return int32(i), true
	default:
		return 0, false
	}
}

func asString(p *any) (string, bool) {
	if p == nil {
		return "", false
	}
	switch v := (*p).(type) {
	case string:
		return v, true
	case json.StringSlot:
		return string(v), true
	default:
		return "", false
	}
}

func updateInfo(session *structs.Chats, mp map[string]*any, cross []*any, toolID string) (bool, []*any, error) {
	toolCallID := fmt.Sprintf("call_%d_%d_%s", session.ID, session.CurrentMessageID, toolID)
	respString := ""
	var typeVal *string
	var reasonVal *string
	var commandVal *string
	var sandboxVal *bool
	if typePtr, ok := mp["type"]; ok && typePtr != nil {
		if typev, ok := (*typePtr).(string); ok {
			respString += "Type: " + typev + "\n"
			typeVal = &typev
		}
	}
	if reasonPtr, ok := mp["reason"]; ok && reasonPtr != nil {
		if reason, ok := (*reasonPtr).(string); ok {
			respString += "Reason: " + reason + "\n"
			reasonVal = &reason
		}
	}
	if commandPtr, ok := mp["command"]; ok && commandPtr != nil {
		if command, ok := (*commandPtr).(string); ok {
			respString += "Command: " + command + "\n"
			commandVal = &command
		} else if secs, ok := asInt32(commandPtr); ok {
			commandStr := strconv.Itoa(int(secs))
			respString += "Command: " + commandStr + "s\n"
			commandVal = &commandStr
		}
	}
	if sandboxPtr, ok := mp["sandbox"]; ok && sandboxPtr != nil {
		if sandbox, ok := (*sandboxPtr).(bool); ok {
			respString += "Sandbox: " + u.Ternary(sandbox, "true", "false") + "\n"
			sandboxVal = &sandbox
		}
	}
	respObj := []u.H{{
		"type": "content",
		"content": u.H{
			"type": "text",
			"text": respString,
		},
	}, {
		"type":      "alk.cxykevin.top/calling_info",
		"name":      toolName,
		"messageID": session.CurrentMessageID,
		"args": u.H{
			"type":    typeVal,
			"reason":  reasonVal,
			"command": commandVal,
			"sandbox": sandboxVal,
		},
	}}
	session.SetToolCalling(toolCallID, respObj, "run")

	return true, cross, nil
}

// errResult 快速构造错误响应（减少重复的 boolx/success/error 构造模式）
func errResult(msg string, cross []*any) (bool, []*any, map[string]*any, error) {
	f := false
	s := any(f)
	e := any(msg)
	return false, cross, map[string]*any{"success": &s, "error": &e}, nil
}

// maxSleepSeconds sleep 类型允许的最大等待秒数，防止 AI 让会话无限等待
const maxSleepSeconds = 3600

// maxRunOutputChars 直接随工具结果返回给 AI 的命令输出最大字符数。
// 超出部分截断并提示完整 @temp 路径。让 AI 无需依赖 trace 注入即可直接看到
// 本次调用的命令输出，避免"结果已返回但 AI 看不到、只能反复重试同一命令"的循环。
const maxRunOutputChars = 2000

// truncateRunOutput 把命令输出截断到 maxRunOutputChars，并附上取全量的提示。
// 完整输出已经写进 @temp 对象（入库上限 trace.TempObjectMaxBytes）：
//   - 未超过上限：@temp 里的内容完整，引导 AI 用 file 工具把它转存成工作区文件
//     再 read——普通文件走大文件受限视图（大纲/截断），不必把 64KiB 整块灌进上下文；
//   - 超过上限：@temp 里只剩最后 64KiB 的尾部，无法据此取回全文，提示 AI 换用
//     其它方法（把输出重定向到工作区文件、缩小命令范围）而不是继续读截断副本。
func truncateRunOutput(output, outPth string) string {
	if len(output) <= maxRunOutputChars {
		return output
	}
	head := output[:maxRunOutputChars]
	if len(output) <= trace.TempObjectMaxBytes {
		return head + "\n...(truncated; the full output is stored at " + outPth +
			`. Copy it into the workspace with file ({"type":"copy","src":"` + outPth +
			`","dst":"<path>"}) and read that file to see all of it)`
	}
	return head + "\n...(truncated; the output exceeded the 64 KiB temp-object budget, only its tail is kept at " +
		outPth + "). Use another approach for the full output: redirect it to a workspace file " +
		"(e.g. `cmd > out.log`) and read/search that file, or narrow the command (head/tail/grep)"
}

// ptyDrainTimeout 子进程退出后等待 PTY 输出排空的上限。
// 正常情况（无残留后台进程）瞬时完成；超时说明命令留下了仍持有终端的进程，
// 此时放弃排空直接关闭 master，避免整个任务被卡住。
const ptyDrainTimeout = 2 * time.Second

func nonEmptyDirs(dir string) []string {
	if dir == "" {
		return nil
	}
	return []string{dir}
}

// sleepTask 处理 run 工具的 "sleep" 类型：让 agent 等待指定秒数，不执行实际命令。
func sleepTask(session *structs.Chats, mp map[string]*any, cross []*any) (bool, []*any, map[string]*any, error) {
	reasonObj, ok := mp["reason"]
	if !ok || reasonObj == nil {
		return errResult("[System] Parameter Error: reason is required", cross)
	}
	reason, ok := asString(reasonObj)
	if !ok {
		return errResult("[System] Parameter Error: reason must be string", cross)
	}
	if reason == "" {
		return errResult("[System] Parameter Error: reason is empty", cross)
	}

	cmdObj, ok := mp["command"]
	if !ok || cmdObj == nil {
		return errResult("[System] Parameter Error: command is required for type 'sleep'", cross)
	}
	seconds, ok := asInt32(cmdObj)
	if !ok {
		return errResult("[System] Parameter Error: command must be int(seconds) for type 'sleep'", cross)
	}
	if seconds < 0 {
		return errResult("[System] Parameter Error: command must be >= 0 for type 'sleep'", cross)
	}
	if seconds > maxSleepSeconds {
		return errResult(fmt.Sprintf("[System] Parameter Error: command must <= %d seconds for type 'sleep'", maxSleepSeconds), cross)
	}

	logger.Info("sleep %d seconds (reason: %s) in ID=%d,agentID=%s", seconds, reason, session.ID, session.CurrentAgentID)

	// 监听 context 取消与 loop.Stop() 中断，使 sleep 可被终止
	ctx := session.GetContext()
	sleepCtx, sleepCancel := context.WithCancel(ctx)
	defer sleepCancel()
	session.SetToolKillFn(sleepCancel)
	defer session.SetToolKillFn(nil)

	if seconds > 0 {
		timer := time.NewTimer(time.Duration(seconds) * time.Second)
		defer timer.Stop()
		select {
		case <-sleepCtx.Done():
			logger.Info("sleep interrupted by context cancel")
			boolx := false
			success := any(boolx)
			errStr := any("[System] sleep interrupted")
			return false, cross, map[string]*any{
				"success": &success,
				"error":   &errStr,
			}, nil
		case <-timer.C:
		}
	}

	boolx := true
	success := any(boolx)
	reasonAny := any(reason)
	secondsAny := any(seconds)
	res := map[string]*any{
		"success": &success,
		"reason":  &reasonAny,
		"seconds": &secondsAny,
	}
	return false, cross, res, nil
}

// waitTask 处理 run 工具的 "wait" 类型：阻塞等待指定 runid（后台任务 temp obj 路径）结束。
func waitTask(session *structs.Chats, mp map[string]*any, cross []*any) (bool, []*any, map[string]*any, error) {
	runIDObj, ok := mp["command"]
	if !ok || runIDObj == nil {
		return errResult("[System] Parameter Error: command(run id) is required for type 'wait'", cross)
	}
	runID, ok := asString(runIDObj)
	if !ok || runID == "" {
		return errResult("[System] Parameter Error: command must be string(run id) for type 'wait'", cross)
	}

	job := Default.FindInWorkspace(session.Root, runID)
	if job == nil {
		return errResult(fmt.Sprintf("[System] Run id not found: %s", runID), cross)
	}

	logger.Info("wait runid %s in ID=%d,agentID=%s", runID, session.ID, session.CurrentAgentID)

	// 阻塞直到后台任务结束（不触发 kill，仅等待）
	ctx := session.GetContext()
	select {
	case <-job.Done():
	case <-ctx.Done():
		boolx := false
		success := any(boolx)
		errStr := any("[System] wait interrupted")
		return false, cross, map[string]*any{
			"success": &success,
			"error":   &errStr,
		}, nil
	}

	boolx := true
	success := any(boolx)
	outAny := any(runID)
	res := map[string]*any{
		"success": &success,
		"path":    &outAny,
	}
	return false, cross, res, nil
}

// killTask terminates a previously submitted background run by its public run ID.
func killTask(session *structs.Chats, mp map[string]*any, cross []*any) (bool, []*any, map[string]*any, error) {
	runIDObj, ok := mp["command"]
	if !ok || runIDObj == nil {
		return errResult("[System] Parameter Error: command(run id) is required for type 'kill'", cross)
	}
	runID, ok := asString(runIDObj)
	if !ok || runID == "" {
		return errResult("[System] Parameter Error: command must be string(run id) for type 'kill'", cross)
	}
	if err := Default.KillRun(session.Root, session.ID, runID); err != nil {
		return errResult(fmt.Sprintf("[System] Failed to kill run %s: %v", runID, err), cross)
	}
	logger.Info("kill runid %s in ID=%d,agentID=%s", runID, session.ID, session.CurrentAgentID)
	success := any(true)
	killed := any(true)
	out := any(runID)
	return false, cross, map[string]*any{
		"success": &success,
		"killed":  &killed,
		"run_id":  &out,
	}, nil
}

func runTask(session *structs.Chats, mp map[string]*any, cross []*any) (bool, []*any, map[string]*any, error) {
	runTypeObj, ok := mp["type"]
	if !ok || runTypeObj == nil {
		return errResult("[System] Parameter Error: type is required", cross)
	}
	runType, ok := asString(runTypeObj)
	if !ok {
		return errResult("[System] Parameter Error: type must be string", cross)
	}
	if runType != "shell" && runType != "sleep" && runType != "wait" && runType != "kill" && runType != "python" {
		return errResult(fmt.Sprintf("[System] Parameter Error: type '%s' not supported, only 'shell', 'sleep', 'wait', 'kill', and 'python' are allowed", runType), cross)
	}

	if runType == "sleep" {
		return sleepTask(session, mp, cross)
	}
	if runType == "wait" {
		return waitTask(session, mp, cross)
	}
	if runType == "kill" {
		return killTask(session, mp, cross)
	}
	if runType == "python" {
		return pythonTask(session, mp, cross)
	}

	reasonObj, ok := mp["reason"]
	if !ok || reasonObj == nil {
		return errResult("[System] Parameter Error: reason is required", cross)
	}
	reason, ok := asString(reasonObj)
	if !ok {
		return errResult("[System] Parameter Error: reason must be string", cross)
	}
	if reason == "" {
		return errResult("[System] Parameter Error: reason is empty", cross)
	}

	cmdObj, ok := mp["command"]
	if !ok || cmdObj == nil {
		return errResult("[System] Parameter Error: command is required", cross)
	}
	command, ok := asString(cmdObj)
	if !ok {
		return errResult("[System] Parameter Error: command must be string", cross)
	}
	if command == "" {
		return errResult("[System] Parameter Error: command is empty", cross)
	}

	var sandboxFlag bool
	sandboxObj, ok := mp["sandbox"]
	sandboxSpecified := ok && sandboxObj != nil
	if !ok || sandboxObj == nil {
		sandboxFlag = true
	} else {
		sandboxFlag, ok = (*sandboxObj).(bool)
		if !ok {
			sandboxFlag = true
		}
	}

	// 检查强制策略、配置和环境变量以禁用沙盒（策略见 sandbox_policy.go）。
	// 生效配置：活跃子代理 > 会话 role > 零值；未配置时与全局/环境变量取或。
	disableSandbox := sandboxDisabledByConfig(session)

	// 检查环境是否支持沙盒
	if sandboxFlag && !disableSandbox {
		if !sandbox.IsSandboxSupported() {
			disableSandbox = true
			logger.Info("Sandbox not supported in current environment, disabling")
		}
	}

	if disableSandbox {
		if sandboxForceDisabled {
			logger.Info("sandbox force-disabled by policy on all platforms")
		} else {
			logger.Info("sandbox disabled by config or environment")
		}
		sandboxFlag = false
	}

	var backgroundFlag bool
	if bgObj, ok := mp["background"]; ok && bgObj != nil {
		if b, ok := (*bgObj).(bool); ok {
			backgroundFlag = b
		}
	}

	timeoutObj, ok := mp["timeout"]
	var timeout int32
	if !ok || timeoutObj == nil {
		if backgroundFlag {
			// 后台任务默认无超时
			timeout = 0
		} else {
			timeout = 60 // 与工具描述一致：默认 60 秒
		}
	} else {
		if v, ok := asInt32(timeoutObj); ok {
			timeout = v
		} else {
			timeout = 60
		}
	}
	if backgroundFlag {
		// 后台任务不受 300 秒限制，显式负值视为无超时
		if timeout < 0 {
			timeout = 0
		}
	} else {
		if timeout >= 300 {
			return errResult("[System] Parameter Error: timeout must less than 300", cross)
		}
		if timeout <= 0 {
			// 显式传 0/负值视为无效，钳制到默认 60，避免静默变成无超时导致命令无限阻塞
			timeout = 60
		}
	}

	// 工具 ID 用于输出文件命名
	idAny, ok := mp["_id"]
	toolID := "unknown"
	if ok && idAny != nil {
		if s, ok := (*idAny).(string); ok {
			toolID = s
		}
	}

	toolCallID := fmt.Sprintf("call_%d_%d_%s", session.ID, session.CurrentMessageID, toolID)

	// 工作区生效配置：shell、环境变量、运行用户都按项目 override 解析。
	cfg := config.For(session.Root)

	// get shell
	shell := getShell(cfg.Agent.UseShell)

	// 构建命令环境
	env := os.Environ()
	env = append(env, "SANDBOX=alkaid0")
	env = append(env, "TERM=xterm-256color")
	// 禁止交互式分页器/编辑器，防止命令在 PTY 中因等待输入而永久挂起
	env = append(env, "PAGER=cat")
	env = append(env, "SYSTEMD_PAGER=cat")
	env = append(env, "GIT_PAGER=cat")
	env = append(env, "DEBIAN_FRONTEND=noninteractive")

	// 用户配置的终端环境变量
	for k, v := range cfg.Agent.TerminalEnvs {
		env = append(env, k+"="+v)
	}

	// 终端 ID 与 run id 统一为 @temp/run/<n>。ID 的命名空间是**工作目录**（session.Root，
	// 一个目录可有多个会话），因此序号按工作目录重置；进程工作目录仍包含激活路径。
	// 前台命令结束时同样把输出写入该 ID 对应的 temp obj，客户端事后可按 terminal id 取回内容。
	workspace := session.Root
	workDir := path.Join(session.Root, session.CurrentActivatePath)
	runID := NewRunIDForSession(session, workspace)
	// temp obj 内部路径（@temp/run/7 → run/7）
	tempPath, ok := TempPath(runID)
	if !ok {
		return errResult(fmt.Sprintf("[System] Invalid run id: %s", runID), cross)
	}
	var updateFn func(string)
	if backgroundFlag {
		updateFn = func(content string) {
			_ = trace.UpdateTempObject(session, tempPath, content)
		}
	}

	// 运行命令 = 新建后台服务（job）并等待响应
	req := &Request{
		SessionID:        session.ID,
		AgentID:          session.CurrentAgentID,
		ToolID:           toolID,
		Command:          command,
		Reason:           reason,
		Shell:            shell,
		Env:              env,
		WorkDir:          workDir,
		Timeout:          time.Duration(timeout) * time.Second,
		Sandbox:          sandboxFlag,
		SandboxSpecified: sandboxSpecified,
		WritableDirs:     nonEmptyDirs(pythonenv.VenvDir()),
		// 终端任务的运行用户/用户组（配置 Agent.User / Agent.UserGroup；无法切换时沙盒侧告警并回退当前用户）
		User:             cfg.Agent.User,
		UserGroup:        cfg.Agent.UserGroup,
		RunID:            runID,
		Workspace:        workspace,
		InteractiveStdin: true,
		UpdateFn:         updateFn,
		BackgroundKind: func() string {
			if backgroundFlag {
				return "shell"
			}
			return ""
		}(),
		TerminalUpdateFn: func(terminalID, status, content string) { session.PushTerminalUpdate(terminalID, status, content) },
		ShellStopFn: func(runID, command string, result *Result) {
			session.PushShellStop(runID, command, result)
		},
	}

	if backgroundFlag {
		// 先创建 temp obj 并立即返回其路径作为 run id（命令在后台执行）。
		// 进 trace 表：AddTempObject 内部按 trace.TempObjectMaxBytes 截断，run 结果全部进 trace，AI 可经 <tracedFiles> 读取。
		_ = trace.AddTempObject(session, tempPath, bgInitialContent(command), true)
		job, err := Default.Submit(context.Background(), req)
		if err != nil {
			return false, cross, nil, err
		}
		// 工具调用 ACP 携带 run id / terminal id（两者统一为同一个 @temp/run/<n>）。
		session.SetToolCallingRunID(toolCallID, job.ID)
		session.SetToolCallingTerminalID(toolCallID, job.ID)
		logger.Info("run shell in background \"%s\"(reason: %s) sandbox:%v in ID=%d,agentID=%s runid=%s", command, reason, sandboxFlag, session.ID, session.CurrentAgentID, job.ID)
		boolx := true
		success := any(boolx)
		bgAny := any(true)
		reasonAny := any(reason)
		outAny := any(job.ID)
		res := map[string]*any{
			"success":    &success,
			"background": &bgAny,
			"reason":     &reasonAny,
			"path":       &outAny,
			"run_id":     &outAny,
		}
		return false, cross, res, nil
	}

	ctx := session.GetContext()
	job, err := Default.Submit(ctx, req)
	if err != nil {
		return false, cross, nil, err
	}

	// 工具调用 ACP 携带 run id / terminal id：终端结束后客户端可据此取回持久化内容。
	session.SetToolCallingRunID(toolCallID, job.ID)
	session.SetToolCallingTerminalID(toolCallID, job.ID)

	// 注册停止回调，使 loop.Stop() 能直接 kill 此后台任务
	session.SetToolKillFn(func() { _ = Default.Kill(workspace, job.ID) })
	defer session.SetToolKillFn(nil)

	logger.Info("run shell \"%s\"(reason: %s)(%ds) sandbox:%v in ID=%d,agentID=%s job=%s", command, reason, timeout, sandboxFlag, session.ID, session.CurrentAgentID, job.ID)

	// 等待后台服务响应；只有检测到 stdin 实际阻塞时才应自动转后台。
	result := job.Wait(ctx)

	if result.CreateErr != nil {
		return false, cross, nil, result.CreateErr
	}

	boolx := result.Success
	success := any(boolx)

	// 非沙盒降级路径：输出直接作为 path/output 字段，不写 trace（与原行为一致；
	// output 字段与主路径对齐，保证 AI 在任意路径下都能直接从工具结果看到命令输出）
	if result.Fallback {
		outStr := result.ErrString + result.Output
		outAny := any(outStr)
		res := map[string]*any{
			"success": &success,
			"path":    &outAny,
			"output":  &outAny,
		}
		if !boolx {
			res["error"] = &outAny
		}
		return false, cross, res, nil
	}

	// 主路径：run 结果进 trace 表（AddTempObject 内部按 trace.TempObjectMaxBytes 截断），
	// AI 可经 <tracedFiles> topBlock 读取本次命令输出；output 字段摘要同步直接返回，
	// 让 AI 第一眼看到结果，避免"结果已返回但看不到、反复重试同一命令"的循环。
	outStr := "[agent execute] $ " + command + "\n\n" + result.ErrString + result.Output
	// 写入本次任务自己的持久化 temp obj：终端结束后仍可按 terminal id 取回。
	_ = trace.AddTempObject(session, tempPath, outStr, true)
	logger.Info("command execution finished, output saved to: %s", tempPath)
	outPth := runID
	outAny := any(outPth)
	reasonAny := any(reason)
	// 命令输出直接随工具结果返回（截断到 maxRunOutputChars），AI 在 role:tool 消息里
	// 第一眼就能看到本次调用结果，不必从 trace 聚合块（可能数百 KB、几十条 run 记录）
	// 中大海捞针地定位最新输出。完整内容保存在 @temp 路径，截断提示里会说明怎么取。
	outputAny := any(truncateRunOutput(outStr, outPth))
	msg := "The file has been read and injected into the top of the context."
	msgAny := any(msg)
	res := map[string]*any{
		"success": &success,
		"reason":  &reasonAny,
		"path":    &outAny,
		"output":  &outputAny,
		"message": &msgAny,
	}
	if !boolx {
		res["error"] = &outputAny
	}
	return false, cross, res, nil

}

// killCommandIfJobKilled 命令启动后补一次终止检查。
// Job.kill() 在进程启动前调用 Kill 是无效的，若恰好落在"注册 killFn"与"进程启动"之间，
// 任务会继续执行到结束；启动后按 killRequested 再杀一次即可关掉这个竞态窗口。
func killCommandIfJobKilled(c *sandbox.Command, job *Job) {
	if c == nil || job == nil {
		return
	}
	if job.wasKilled() {
		logger.Info("job %s killed before command start completed, killing started process", job.ID)
		_ = c.Kill()
	}
}

// runCmd 执行命令，优先使用 PTY，否则回退到管道模式。
// runCmd 内部处理 context 取消监听与输出转发：输出以**流式**写入 out，
// 调用方可据此实时刷新终端内容（此前 PTY 输出会先攒进缓冲、命令结束才转发，
// 导致后台任务在运行期间看不到任何中间结果）。
// usePTY 为 shell 命令启用 PTY；结构化 Python 执行使用管道，避免 PTY
// 把 stdin 预置内容替换成终端从端而导致进程一直等待输入。
func runCmd(ctx context.Context, c *sandbox.Command, out io.Writer, command string, options ...any) error {
	usePTY := true
	var job *Job
	for _, option := range options {
		switch value := option.(type) {
		case bool:
			usePTY = value
		case *Job:
			job = value
		}
	}
	// 结构化执行（type: python 等）：直接走管道模式，显式 Start/Wait 以便补终止检查
	if !usePTY {
		return runCmdPipes(ctx, c, out, command, job)
	}

	master, slave, ptyErr := openPTYForCmd()
	if ptyErr == nil {
		// 先打开 PTY，再启动 context 监听，确保监听 goroutine 能访问 master
		contextDone := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				logger.Info("Context cancelled, killing command: %s", command)
				if err := c.Kill(); err != nil {
					logger.Warn("Failed to kill command: %v", err)
				}
				_ = master.Close()
			case <-contextDone:
			}
		}()
		defer close(contextDone)

		c.SetStdin(slave)
		c.SetStdout(slave)
		c.SetStderr(slave)

		if err := c.Start(); err != nil {
			_ = master.Close()
			_ = slave.Close()
			return err
		}
		// kill 可能落在 killFn 注册之后、进程真正启动之前（对未启动进程 Kill 无效），
		// 启动后补一次检查，避免已被终止的任务继续跑到超时。
		killCommandIfJobKilled(c, job)
		_ = slave.Close()
		if job != nil {
			job.stdinMu.Lock()
			job.stdinWriter = master
			job.stdinClosed = false
			job.stdinMu.Unlock()
		}

		// 流式转发 PTY 输出：随到随写，调用方按节流实时刷新内容快照。
		var copyWg sync.WaitGroup
		copyWg.Go(func() {
			_, _ = io.Copy(out, master)
		})
		err := c.Wait()
		// 子进程退出时 PTY master 的缓冲区里可能还有没被读走的输出。必须先等读端排空
		// （子进程退出且没有别的进程持有 slave 时，master 读到 EOF/EIO，io.Copy 自行返回），
		// 再关闭 master——否则最后一段输出会随 Close 一起丢掉，表现为长输出被截断
		// （TestRunTaskOutputTruncated 偶发失败就是这个竞态）。
		// 命令若留下仍持有 PTY 的后台进程，排空永远不会结束，用一个上限兜底。
		drained := make(chan struct{})
		go func() {
			copyWg.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(ptyDrainTimeout):
			logger.Warn("pty output not drained within %s, closing master (command: %s)", ptyDrainTimeout, command)
		}
		_ = master.Close()
		// master 以非阻塞方式打开（见 terminal/pty）：Close 会取消挂起的 Read，
		// 读取协程随即退出。这里再加一层上限兜底，任何平台上都不允许"任务永远
		// 停在 running"（宁可放弃阻塞的读取协程，也不让整个任务陪葬）。
		select {
		case <-drained:
		case <-time.After(ptyDrainTimeout):
			logger.Error("pty reader did not exit after master.Close within %s, abandoning reader (command: %s)", ptyDrainTimeout, command)
		}
		return err
	}

	// PTY 打开失败（fallback）：同样走管道模式
	return runCmdPipes(ctx, c, out, command, job)
}

// runCmdPipes 以管道模式执行命令（非 PTY / PTY 打开失败）。
// 显式 Start/Wait 而不是 Run：kill 可能落在 killFn 注册之后、进程真正启动之前
// （对未启动的进程调用 Kill 无效），启动后必须补一次终止检查，否则已被终止的
// 任务会继续跑到自然结束。命令退出后的输出排空由 sandbox 侧 WaitDelay 兜底。
func runCmdPipes(ctx context.Context, c *sandbox.Command, out io.Writer, command string, job *Job) error {
	contextDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			logger.Info("Context cancelled, killing command: %s", command)
			_ = c.Kill()
		case <-contextDone:
		}
	}()
	defer close(contextDone)
	c.SetStdout(out)
	c.SetStderr(out)
	if err := c.Start(); err != nil {
		return err
	}
	killCommandIfJobKilled(c, job)
	return c.Wait()
}

// getShell 返回实际使用的 shell：配置为空时按平台默认。
// 规则与事件钩子共用 internal/shellutil（默认 shell 与执行参数保持一致）。
func getShell(shell string) string {
	return shellutil.Default(shell)
}

func genOSInfo(session *structs.Chats) (string, error) {
	sysVer := sysVerOnce()
	rendered, err := prompts.Render(templateSys, struct {
		Workdir string
		SysOS   string
		Shell   string
		Arch    string
	}{
		Workdir: session.Root + session.CurrentActivatePath,
		SysOS:   runtime.GOOS + "(" + sysVer + ")",
		Shell:   getShell(config.For(session.Root).Agent.UseShell),
		Arch:    runtime.GOARCH,
	})
	if err != nil {
		return "", err
	}
	return rendered, nil
}

func load() string {
	actions.AddTool(&toolobj.Tools{
		Scope:           "", // Global Tools
		Name:            toolName,
		UserDescription: prompt,
		Parameters:      paras,
		ID:              toolName,
	})
	if err := actions.HookTool(toolName, &toolobj.Hook{
		Scope: "",
		PreHook: toolobj.PreHookFunction{
			Priority: 100,
			Func:     nil,
		},
		OnHook: toolobj.OnHookFunction{
			Priority: 100,
			Func:     updateInfo,
		},
		PostHook: toolobj.PostHookFunction{
			Priority: 50,
			Func:     runTask,
		},
	}); err != nil {
		panic(err)
	}
	if err := actions.HookTool("", &toolobj.Hook{
		Scope: "",
		PreHook: toolobj.PreHookFunction{
			Priority: 100,
			Func:     genOSInfo,
		},
		OnHook: toolobj.OnHookFunction{
			Priority: 100,
			Func:     nil,
		},
		PostHook: toolobj.PostHookFunction{
			Priority: 100,
			Func:     nil,
		},
	}); err != nil {
		panic(err)
	}
	return toolName
}

func init() {
	index.AddIndex(load)
}
