package startup

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	_ "embed" // embed logo

	"github.com/cxykevin/alkaid0-command-runner/pythonenv"
	"github.com/cxykevin/alkaid0-command-runner/sandbox"
	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/context/codebase"
	"github.com/cxykevin/alkaid0/context/lsp"
	"github.com/cxykevin/alkaid0/helper"
	"github.com/cxykevin/alkaid0/log"
	"github.com/cxykevin/alkaid0/mock/openai"
	"github.com/cxykevin/alkaid0/notify"
	"github.com/cxykevin/alkaid0/product"
	"github.com/cxykevin/alkaid0/prompts"
	"github.com/cxykevin/alkaid0/provider/request"
	"github.com/cxykevin/alkaid0/provider/request/build"
	reqstructs "github.com/cxykevin/alkaid0/provider/request/structs"
	"github.com/cxykevin/alkaid0/server"
	"github.com/cxykevin/alkaid0/server/client/jsonrpc/connect"
	"github.com/cxykevin/alkaid0/tools/index"
	"github.com/cxykevin/alkaid0/tools/tools/fetch"
	"github.com/cxykevin/alkaid0/tools/tools/search"
	"github.com/cxykevin/alkaid0/tools/tools/trace"
)

// alkaid0IgnoreEntries 是启动时写入全局 git 忽略文件的默认条目。
// 新增条目只改这里：appendIgnoreIfMissing 会逐条补齐缺失项。
var alkaid0IgnoreEntries = []string{
	".alkaid0/",  // 工作区元数据目录
	".alk_*",     // 内部临时 / 调试文件
	"*.alkmount", // file 工具 mount 创建的工作区挂载链接（<name>.alkmount）
}

// 命令执行模块的宿主钩子：配置/日志目录对沙盒不可读写，挂载表沿用运行用户。
func init() {
	sandbox.ConfigPath = config.Path
	sandbox.LogDir = log.Dir
	sandbox.MountOwner = func() (string, string) {
		cfg := config.GlobalConfigSafe()
		return cfg.Agent.User, cfg.Agent.UserGroup
	}
}

var logger = log.New("startup")

//go:embed logo.ansi
var logoString string

var versionTemplate = fmt.Sprintf(`
Version:
    Version:      %s (Number %d)
    Commit ID:    %s
Build:
    Time:         %d
    Note:         %s
System:
    OS:           %s
    Arch:         %s
    Current Time: %d
Network:
    User Agent:   %s

%s// if(alkaid0.works){ do_not_panic(); }%s
`,
	product.Version,
	product.VersionID,
	product.CommitID,
	product.BuildTime,
	product.BuildNote,
	runtime.GOOS,
	runtime.GOARCH,
	time.Now().Unix(),
	product.UserAgent,
	"\033[2m\033[3m",
	"\033[0m",
)

var helpTemplate = fmt.Sprintf(`
Usage:
    alkaid0 [command]
Commands:
    help      Show this help message and exit
    version   Show version information and exit
    acp       Start the alkaid0 helper
              (Use alkaid0 acp --help for more information)
    [empty]   Start the server
Environment Variables:
    ALKAID0_DEBUG        Enable debug mode (true | false)
    ALKAID0_LOG_LEVEL    Set log level (default: info)
                         (debug | info | warn | error)
    ALKAID0_LOG_PATH     Set log directory (file name is log-<date>-<time>.log)
    ALKAID0_CONFIG_PATH  Set config file path

%s// if(alkaid0.works){ do_not_panic(); }%s
`,
	"\033[2m\033[3m",
	"\033[0m",
)

// Startup 启动程序
func Startup() {
	if len(os.Args) >= 2 && os.Args[1] == "acp" {
		helper.StartHelper(os.Args[1:])
		// helper 会话结束后直接返回，避免继续执行并启动完整的 WebSocket 服务器
		return
	}

	fmt.Fprintln(os.Stderr, logoString)

	if len(os.Args) >= 2 && (os.Args[1] == "version" || os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Println(versionTemplate)
		os.Exit(0)
		return
	}

	if len(os.Args) >= 2 && (os.Args[1] == "help" || os.Args[1] == "--help" || os.Args[1] == "-h" || os.Args[1] == "/?" || os.Args[1] == "/help" || os.Args[1] == "/H" || os.Args[1] == "/HELP") {
		fmt.Println(helpTemplate)
		os.Exit(0)
		return
	}

	logger.Info("starting alkaid0...")

	// 启动时按可用内存（物理内存与 cgroup 限额取小）设置 GC 分配参数：
	// 软限制默认取 1/2 可用内存，内存充裕时放宽 GOGC 减少 GC 次数。
	// 用户手动设置 GOGC / GOMEMLIMIT（或 GODEBUG 的 GC 键）时完全跳过。
	tuneRuntimeMemory()

	openai.Start()
	config.Load()
	// 加载后立即回写一次：Load 已把配置文件里遗留的 null 容器（历史版本落盘、
	// 客户端 config/set 传入）归一化为 {} / []，这里落盘让磁盘文件与 config/get
	// 保持一致。读取失败时 Loaded() 为 false，跳过写入，避免用内存里的默认配置
	// 覆盖用户的原文件（Load 已在 stderr 报错）。
	if config.Loaded() {
		if err := config.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "config: save after load failed: %v\n", err)
		}
	}
	// 异步初始化 Python venv，不阻塞启动；初始化中/失败通过进程级通知上报
	// 给前端（没有消息就是好消息，成功后通知自动清除）。
	markPythonInitStarted(notify.Default())
	pythonenv.InitializeAsync(pythonenv.Config{Path: config.GlobalConfig.Python.Path, Source: config.GlobalConfig.Python.Source}, config.Path())
	go watchPythonInit(notify.Default(), pythonenv.IsReady, pythonenv.InitError, pythonInitPollInterval)
	log.Load()
	if os.Getenv("ALKAID0_DEBUG") != "true" {
		defer log.SolvePanic()
	}
	ensureGlobalGitIgnore()
	index.Load()

	// Codebase 搜索引擎初始化
	if err := codebase.Initialize(); err != nil {
		logger.Warn("codebase init: %v (context search unavailable)", err)
	}
	search.SetContextSearchFn(func(ctx context.Context, directory string, searchType int, query string, limit int) ([]search.ContextSearchResult, error) {
		// 检查 codebase 是否有索引数据，没有则跳过（避免空调用 embedding API）
		paths, err := codebase.GetFilePaths(directory)
		if err != nil || len(paths) == 0 {
			if err != nil {
				logger.Debug("codebase get paths: %v (skipping context search)", err)
			}
			return nil, nil
		}
		results, err := codebase.Search(ctx, directory, codebase.SearchType(searchType), query, limit)
		if err != nil {
			return nil, err
		}
		out := make([]search.ContextSearchResult, len(results))
		for i, r := range results {
			out[i] = search.ContextSearchResult{
				FilePath: r.FilePath,
				Symbol:   r.Symbol,
				Content:  r.EmbedText,
				Score:    r.Score,
				Tags:     r.Tags,
			}
		}
		return out, nil
	})

	// 会话历史检索：独立 codebase_history 表（BM25 + 向量），不与代码索引混用。
	search.SetHistorySearchFn(func(ctx context.Context, directory, query string, limit int, scopeChatID, excludeChatID uint32) ([]search.HistorySearchResult, error) {
		results, err := codebase.SearchHistory(ctx, directory, query, limit, scopeChatID, excludeChatID)
		if err != nil {
			return nil, err
		}
		out := make([]search.HistorySearchResult, len(results))
		for i, r := range results {
			out[i] = search.HistorySearchResult{
				ChatID:     r.ChatID,
				UserMsgID:  r.UserMsgID,
				AgentMsgID: r.AgentMsgID,
				Content:    r.Content,
				Score:      r.Score,
				CreatedAt:  r.CreatedAt,
			}
		}
		return out, nil
	})

	// 在线搜索结果总结注入
	search.SetSummarizeFn(func(ctx context.Context, rawResult, query string, modelID int32, root string) (string, error) {
		modelConfig, err := build.GetModelConfigFor(config.For(root), modelID)
		if err != nil {
			return "", fmt.Errorf("get model config: %w", err)
		}

		// 渲染总结提示词模板（注入原始搜索问题）
		summaryTmpl := prompts.Load("search_summary", search.SummaryPrompt)
		systemPrompt, err := prompts.Render(summaryTmpl, map[string]string{"Query": query})
		if err != nil {
			logger.Warn("render search summary prompt: %v, fallback to raw", err)
			systemPrompt = search.SummaryPrompt
		}

		// 拼接搜索问题 + 原始结果，让 AI 根据问题总结相关内容
		userContent := fmt.Sprintf("Search query: %s\n\nSearch results:\n%s", query, rawResult)

		messages := []reqstructs.Message{
			{Role: reqstructs.RoleSystem, Content: systemPrompt},
			{Role: reqstructs.RoleUser, Content: userContent},
		}

		req := reqstructs.ChatCompletionRequest{
			Messages: messages,
		}

		var sb strings.Builder
		err = request.SimpleOpenAIRequest(ctx, modelConfig.ProviderURL, modelConfig.ProviderKey,
			modelConfig.ModelID, req, nil,
			func(resp reqstructs.ChatCompletionResponse) error {
				if len(resp.Choices) > 0 {
					sb.WriteString(resp.Choices[0].Delta.Content)
				}
				return nil
			})
		if err != nil {
			return "", fmt.Errorf("summarize request: %w", err)
		}

		result := strings.TrimSpace(sb.String())
		if result == "" {
			return "", fmt.Errorf("summarize returned empty result")
		}
		return result, nil
	})

	// fetch 工具抓取内容总结注入（模型直接共用 SearchSummaryModel）
	fetch.SetSummarizeFn(func(ctx context.Context, rawContent, summaryPrompt string, modelID int32, root string) (string, error) {
		modelConfig, err := build.GetModelConfigFor(config.For(root), modelID)
		if err != nil {
			return "", fmt.Errorf("get model config: %w", err)
		}

		systemPrompt := "你是网页内容总结助手。把抓取到的内容总结成 markdown：保留关键事实、代码块与链接，输出语言与总结提示词一致。"

		userContent := fmt.Sprintf("Summary instructions: %s\n\nRaw content:\n%s", summaryPrompt, rawContent)

		messages := []reqstructs.Message{
			{Role: reqstructs.RoleSystem, Content: systemPrompt},
			{Role: reqstructs.RoleUser, Content: userContent},
		}

		req := reqstructs.ChatCompletionRequest{
			Messages: messages,
		}

		var sb strings.Builder
		err = request.SimpleOpenAIRequest(ctx, modelConfig.ProviderURL, modelConfig.ProviderKey,
			modelConfig.ModelID, req, nil,
			func(resp reqstructs.ChatCompletionResponse) error {
				if len(resp.Choices) > 0 {
					sb.WriteString(resp.Choices[0].Delta.Content)
				}
				return nil
			})
		if err != nil {
			return "", fmt.Errorf("summarize request: %w", err)
		}

		result := strings.TrimSpace(sb.String())
		if result == "" {
			return "", fmt.Errorf("summarize returned empty result")
		}
		return result, nil
	})

	// Trace 后台索引注入（打 tempfs 标签）
	trace.SetIndexTaskFn(func(directory string, filePath string, fullContent string, embedText string, tags []string) error {
		if same, _ := codebase.CheckContentHash(directory, filePath, "", embedText); !same {
			return codebase.AddToQueue(directory, codebase.EmbedTask{
				FilePath:    filePath,
				FullContent: fullContent,
				EmbedText:   embedText,
				Tags:        tags,
			})
		}
		return nil
	})

	// LSP 客户端初始化
	if err := lsp.Initialize(); err != nil {
		logger.Warn("LSP init: %v (continuing without LSP)", err)
	}

	// read 工具的大文件大纲：复用 LSP 的 documentSymbol（GetSymbols 附带 hover 签名）。
	// 未启用 LSP / 语言不支持时 provider 返回错误，read 自动退化为截断摘要。
	trace.SetOutlineProvider(func(workdir, absPath string) ([]trace.OutlineSymbol, error) {
		syms, err := lsp.GetSymbols(workdir, absPath)
		if err != nil {
			return nil, err
		}
		out := make([]trace.OutlineSymbol, 0, len(syms))
		for _, s := range syms {
			kind := s.KindName
			if kind == "" {
				kind = "symbol"
			}
			out = append(out, trace.OutlineSymbol{
				Name:      s.Name,
				Kind:      kind,
				Signature: s.Signature,
				Line:      s.Line + 1, // LSP 行号 0-based，展示时转 1-based
			})
		}
		return out, nil
	})

	// 单文件索引刷新：BM25 同步更新（阻塞）、向量交给后台 worker；
	// 刷新期间 RunIndex 会跳过该文件（codebase 文件级锁）。
	//
	// 带符号版本供 edit 复用已提取的符号（避免同一文件第二次 LSP documentSymbol）；
	// 从磁盘版本供 read 现场重建大纲时使用。
	trace.SetFileIndexRefresher(func(workdir, relPath, content string, symbols []trace.FileIndexSymbol) error {
		fileSymbols := make([]codebase.FileSymbol, 0, len(symbols))
		for _, s := range symbols {
			fileSymbols = append(fileSymbols, codebase.FileSymbol{
				Name:      s.Name,
				Kind:      s.Kind,
				Signature: s.Signature,
				Code:      s.Code,
			})
		}
		return codebase.RefreshFile(workdir, relPath, content, fileSymbols)
	})
	trace.SetFileIndexRefresherFromDisk(codebase.RefreshFileFromDisk)

	// 设置信号处理：SIGTERM/SIGINT/SIGQUIT 触发优雅关闭
	// 30 秒超时后强制退出
	// 当 config.IgnoreSignals 为 true 时跳过信号处理注册，忽略所有信号
	if !config.GlobalConfig.IgnoreSignals {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
		defer stop()

		// SIGUSR2：强制回收不活跃会话并归还内存（与 HTTP /gc 共用 actions.ForceGC）。
		startForceGCSignal()

		go func() {
			<-ctx.Done()
			logger.Info("received shutdown signal, initiating graceful shutdown...")
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := connect.ShutdownWs(shutdownCtx); err != nil {
				logger.Warn("ws server shutdown: %v", err)
			}
			if err := lsp.Shutdown(); err != nil {
				logger.Warn("LSP shutdown: %v", err)
			}
			log.Shutdown()
			os.Exit(0)
		}()
	} else {
		logger.Info("signal handling disabled by config (ignoreSignals=true)")
	}

	// 读取环境变量 ALKAID0_WORKDIR
	if workdir := os.Getenv("ALKAID0_WORKDIR"); workdir != "" {
		logger.Info("changing workdir to: %s", workdir)
		// 设置工作目录
		_ = os.Chdir(workdir)
	}

	logger.Info("Start server...")
	server.Start()
}
