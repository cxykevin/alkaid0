<p align="center">
  <picture>
    <source srcset="https://raw.githubusercontent.com/cxykevin/alkaid0/refs/heads/main/logo/wide160x40d.svg" media="(prefers-color-scheme: dark)">
    <img src="https://raw.githubusercontent.com/cxykevin/alkaid0/refs/heads/main/logo/wide160x40l.svg" alt="alkaid0-logo">
  </picture>
</p>

[![GitHub Repo stars](https://img.shields.io/github/stars/cxykevin/alkaid0?style=flat&link=https%3A%2F%2Fgithub.com%2Fcxykevin%2Falkaid0)](https://github.com/cxykevin/alkaid0)
[![GitHub Release](https://img.shields.io/github/v/release/cxykevin/alkaid0?include_prereleases&sort=semver&display_name=tag&style=flat)](https://github.com/cxykevin/alkaid0/releases)
[![GitHub License](https://img.shields.io/github/license/cxykevin/alkaid0?style=flat&cacheSeconds=100000&link=https%3A%2F%2Fgithub.com%2Fcxykevin%2Falkaid0)](https://github.com/cxykevin/alkaid0?tab=GPL-3.0-1-ov-file)
[![GitHub go.mod Go version](https://img.shields.io/github/go-mod/go-version/cxykevin/alkaid0)](https://pkg.go.dev/github.com/cxykevin/alkaid0)
[![Build and Package](https://github.com/cxykevin/alkaid0/actions/workflows/build.yml/badge.svg)](https://github.com/cxykevin/alkaid0/actions/workflows/build.yml)

# Alkaid0

Alkaid0 是一个模块化的 AI Coding 工具 与 Agent 框架，专为构建具备多 Agent 能力、工具调用系统和流式响应处理功能的智能编码助手而设计。该框架基于 Go 语言构建。

设计理念：**低消耗** **用户友好** **可扩展** **强兼容性**

---

## 核心特性

- **多 Agent 架构**：支持主 Agent 与子 Agent（Subagent）嵌套调用，子 Agent 可独立绑定路径和作用域
- **沙箱安全执行**：内置沙箱隔离机制，Linux 使用 mount namespace，Windows 使用 DACL + 受限令牌
- **会话管理**：支持会话断连延迟释放（保留上下文，断线可重连恢复）、后台运行模式
- **自动审批规则**：基于 expr 表达式引擎，支持细粒度工具调用自动审批/拒绝
- **图片多模态**：支持视觉模型直接读图（prompt image 块、`read` 图片、`@image/{id}` 虚拟路径）
- **测试覆盖**：持续提升测试覆盖率，集成 mock 服务器测试

---

## 安装

```bash
# Linux
curl -sSL https://alk.cxykevin.top/i.sh | bash
```

```powershell
# Windows
irm https://alk.cxykevin.top/i.ps1 | iex
```

### 从源码构建

上面的脚本下发的是预编译产物，**不需要**本地 Go 环境；改代码或自行打包时才需要：

- **Go 1.27.4 或更高**（与 `go.mod`、CI 保持一致）
- 依赖全部为纯 Go，`CGO_ENABLED=0` 可静态构建

```bash
git clone https://github.com/cxykevin/alkaid0
cd alkaid0
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o alkaid0 .
./alkaid0
```

`go generate ./...` 只用于生成发行用的版本/产品信息（`product/build.go`），日常开发可以跳过。提交前建议自行跑一遍 `gofmt -l .`、`go vet ./...` 与 `go test ./...`，CI 同样会检查。

---

## 日志

直接启动二进制文件时，默认日志保存在 `~/.config/alkaid0/log-YYYYMMDD-HHMMSS.log`，每次启动按启动时间生成独立文件，日志目录只保留最新 10 份（历史上遗留的 `log.log`、`log-N.log` 也会一并回收）。Linux 系统级别安装写入 `/var/log/alkaid0/`，Windows 系统级别安装写入 `C:\ProgramData\alkaid0\`。设置 `ALKAID0_LOG_PATH` 可指定日志目录（写成文件名时只取其所在目录），实际文件名同样是 `log-<日期>-<时间>.log`，同样只保留 10 份。

> 日志经过脱敏处理（脱去 Provider URL / KEY），但会保留请求的 Model ID 和 Agent Name 以及完整输入输出。日志不会携带工作区信息但 AI 模型的输出可能会包含部分用户代码。

提供 toolkit 包以查看日志。用法见其 `--help`。

---

## 运行时内存调优

启动时按可用内存（物理内存与 cgroup 限额取较小值；Linux 上会沿进程所在 cgroup 逐级向上读取 v1/v2 内存限额）自动设置 Go 运行时的 GC 参数：

- `GOMEMLIMIT`：`max(128 MiB, 可用内存 / 32)`——不足 4 GiB 内存固定 128 MiB，8 GiB 内存 256 MiB、16 GiB 512 MiB、32 GiB 1 GiB，之后每翻倍内存翻倍限制。水位压得远低于整机内存，超过后 GC 会更积极回收并归还内存。
- `GOGC`：保持 Go 默认的 100。水位已由软限制控制，放宽 GOGC 只会放大两次 GC 之间的堆峰值。

手动调优优先：只要设置了 `GOGC`、`GOMEMLIMIT`，或在 `GODEBUG` 里使用了 GC 相关键（`gctrace`、`gcpacertrace`、`gcstoptheworld`、`madvdontneed`），启动时就不会改动任何运行时参数。

> 调优只在启动时应用一次，不影响 `/gc` 与 `SIGUSR2` 触发的强制回收。

---

## 配置

路径

```bash
# 从二进制文件启动
~/.config/alkaid0/config.json
# Linux 软件包安装版本
/etc/alkaid0/config.json
# Windows 软件包安装版本
C:\ProgramData\alkaid0\config.json
```

### 项目级配置覆盖

每个工作区可以放置一份 `<workspace>/.alkaid0/override.json`，作为该项目会话的配置覆盖。服务端按工作区解析「全局配置 + 项目 override」，不同工作区互不影响，全局 `config.json` 永远不会写入项目值。

- 合并语义：对象/struct 递归合并；map 同名 key 递归合并，叶子覆盖，值为 `null` 时删除该 key；slice 追加（全局元素在前）；标量覆盖。
- 文件权限必须严格为 `0600`（Unix）；拒绝符号链接、目录、非法 JSON 或超大文件。不满足时忽略 override 并继续使用全局配置，不影响服务。
- 热更新：修改 override 文件或执行 `/reload` 后，下一次读取配置立即使用新值；无需重启服务。
- 客户端通过 `alk.cxykevin.top/config/get|set` 的 `project=true` + `sessionId` 读写**当前已绑定会话**工作区的 override；`project=false` 仍是原来的全局配置读写。
- 编辑 override 文件自身时，数组是整段替换；应用 `全局 + override` 时数组是追加。两种语义不同，客户端需注意。
- `Server`、`Python`、`Feedback`/telemetry、mock 服务及沙箱运行用户/属主等进程级字段不参与项目覆盖。
- AI 工具（`edit` / `read` / `file` / `fs`）无法写入 `.alkaid0` 下的 override；沙盒内 `.alkaid0` 保持 list-only（AI 临时目录 `.alkaid0/temp`、`.alkaid0/temps` 除外，工具与沙盒都放行读写）。`run` 的 `sandbox=false` 是用户显式授权的逃生门，本期不做命令字符串过滤。

```json
{
    "$schema": "https://raw.githubusercontent.com/cxykevin/alkaid0/refs/heads/main/docs/schemas/config.json",

    "Version": 1,
    "ThemeID": 0,
    "Model": {
        "ProviderURL": "https://openrouter.com/api/v1(这里没用)",
        "ProviderKey": "sk-or-xxx(这里没用)",
        "DefaultModelID": 1,
        "Models": {
            "0": {
                "ModelName": "模型名",
                "ModelID": "模型ID",
                "ModelDescription": "模型描述（可选）",
                "ModelAddPrompt": "附加系统提示词（可选）",
                "ModelTopP": -1,
                "ModelTopK": -1,
                "ModelTemperature": -1,
                "TokenLimit": 8192,
                "MaxCompletionTokens": 16384,
                "ProviderURL": "https://模型供应商/v1",
                "ProviderKey": "sk-模型密钥",
                "EnableThinking": true,
                "CompressSize": 128000,
                "Hide": false,
                "Type": "",
                "VisionMaxImageDimension": 1568,
                "ProviderSpecificConfig": {
                    "EnableDeepseekThinking": false,
                    "EnableReasoningEffort": true,
                    "EnableTopP": false,
                    "EnableTopK": false,
                    "EnableTemperature": false,
                    "EnableUsage": true,
                    "EnableToolCallingCompat": false,
                    "EnableTrailingUserMessage": false,
                    "EnablePromptCacheKey": false,
                    "EnablePromptCacheBreakpoints": false,
                    "EnablePhase": false,
                    "EnableOpencodeSession": false,
                    "Dimension": 0
                }
            },
            "1": {
                "ModelName": "embedding模型名",
                "ModelID": "embedding模型ID",
                "ProviderURL": "https://模型供应商/v1",
                "ProviderKey": "sk-模型密钥",
                "EnableThinking": true,
                "Hide": true,
                "Type": "embedding",
                "ProviderSpecificConfig": {
                    "Dimension": 1024
                }
            }
        }
    },
    "Agent": {
        "Agents": {
            "frontend": {
                "AgentName": "前端工程",
                "AgentDescription": "前端工程Agent",
                "AgentShortDescription": "擅长前端开发的前端工程Agent",
                "AgentPrompt": "你是一个前端工程师，请根据用户的需求，提供前端工程解决方案。",
                "AgentModel": 0,
                "AutoApprove": "",
                "AutoReject": "",
                "DisableSandbox": false
            }
        },
        "IgnoreBuiltinAgents": false,
        "GlobalPrompt": "始终使用中文回答",
        "SummaryModel": 0,
        "GoalCheckModel": -1,
        "MaxCallCount": 50,
        "AutoApprove": "",
        "AutoReject": "",
        "IgnoreDefaultRules": false,
        "DisablePromptPreprocess": false,
        "UseShell": "",
        "User": "",
        "UserGroup": "",
        "TerminalEnvs": {
            "LANG": "zh_CN.UTF-8"
        },
        "Fetch": {
            "RewriteHeaders": {
                "https://api\\.example\\.com/.*": {
                    "Authorization": "Bearer sk-xxx"
                }
            }
        },
        "DisableSandbox": false
    },
    "ignoreSignals": false,
    "Context": {
        "LSP": {
            "Enabled": false,
            "IdleTimeout": 600,
            "LanguageServers": {
                ".go": {
                    "Command": "gopls",
                    "Args": []
                }
            }
        },
        "EmbeddingModelID": 1,
        "SearchSummaryModel": 0,
        "OnlineSearch": {
            "timeout": 30,
            "proxy_url": "",
            "retry_count": 3,
            "bing": {
                "enable": true,
                "min_delay": 2,
                "max_delay": 5,
                "max_results": 10
            },
            "github": {
                "enable": false,
                "token": "ghp_xxx",
                "max_results": 5
            },
            "arxiv": {
                "enable": false,
                "max_results": 5
            },
            "tavily": {
                "enable": false,
                "api_key": "tvly-xxx",
                "search_depth": "basic",
                "include_answer": false,
                "include_raw_content": false,
                "max_results": 10
            },
            "deepseek": {
                "enable": false,
                "api_key": "sk-xxx",
                "max_results": 10
            },
            "context7": {
                "enable": false,
                "api_key": "",
                "max_results": 5
            },
            "zread": {
                "enable": false,
                "locale": "zh",
                "max_results": 5
            },
            "brave": {
                "enable": false,
                "api_key": "BSA-xxx",
                "safesearch": "moderate",
                "max_results": 10
            },
            "test": {
                "enable": false
            },
            "grepapp": {
                "enable": false,
                "max_results": 10
            },
            "sourcegraph": {
                "enable": false,
                "token": ""
            },
            "stackoverflow": {
                "enable": false,
                "api_key": ""
            },
            "hackernews": {
                "enable": false
            },
            "devto": {
                "enable": false
            },
            "libraries_io": {
                "enable": false,
                "api_key": ""
            }
        },
        "Codebase": {
            "BM25Weight": 0.7,
            "VectorMinSimilarity": 0.5,
            "BM25RetentionScore": 0.0
        }
    },
    "Server": {
        "key": "<你的 websocket key>",
        "path": "/acp",
        "host": "127.0.0.1",
        "port": 7433,
        "disableStdioServer": false,
        "sessionTimeout": 60
    },
    "Feedback": {
        "DisableAutoTelemetry": false
    },
    "Hooks": {
        "OnCronjobWakeup": [],
        "OnUserMessage": [],
        "OnTaskFinish": []
    }
}
```

> 模型的两个 token 字段语义不同：`TokenLimit` 是**上下文上限**（输入+输出的总预算，用于压缩/截断判定）；
> `MaxCompletionTokens` 是**最大输出 token 数**，会作为请求里的 `max_completion_tokens` 发出，
> 并夹到 4096–32768（未配置时用 16384）。

> 转换代理兼容开关（默认关闭）：只在用 OpenAI→Anthropic 转换代理、且代理返回 400 校验错误时才按需开启。
> `EnableToolCallingCompat` 把「一个 assistant 携带多个 tool_calls」的历史消息拆成逐条「单 tool_call + 结果」，
> 适配会逐条转换 `role:"tool"` 消息的代理；`EnableTrailingUserMessage` 在请求以工具结果（`role:"tool"`）结尾时
> 追加一条 user 收尾消息（仅存在于本次请求、不写入数据库），适配拒绝以 tool_result 结尾请求的代理。

> 前缀缓存相关开关（默认关闭，按供应商选择）：`EnablePromptCacheKey` 在请求里带上 `prompt_cache_key`
> （值 = 会话/子代理标识，不含任何对话内容），让 OpenAI 系网关把同一会话路由到同一缓存分片；
> `EnablePromptCacheBreakpoints` 在 system 消息与最后一条历史回放消息上插入 Anthropic 的
> `cache_control:{"type":"ephemeral"}` 断点，让网关显式缓存这段稳定前缀（需要网关支持该字段）。

> `phase` 相关开关（默认关闭，GPT/Codex 系模型按需开启）：响应里的 `phase`（`commentary` = 过程叙述、
> `final_answer` = 最终答复）一律原样落库；开启 `EnablePhase` 后历史回放把该字段原样回传——模型据此
> 判断自己上一轮是「还没干完」还是「已收尾」，丢字段会明显掉性能（容易干一半就停）。

> OpenCode Go 会话标识（默认关闭，仅对 [OpenCode Go](https://opencode.ai/docs/go) 端点开启）：
> `EnableOpencodeSession` 让每个聊天请求带上 `x-opencode-session` 请求头（值 = `alkaid0-chat-<会话ID>`，
> 同一会话稳定，不含任何对话内容），供网关按会话做路由与提示缓存优化。`ProviderURL` 填 Go 推理端点
> （如 `https://opencode.ai/inference/go/v1`）、`ProviderKey` 填 Go API Key；对接其它供应商时不要开启。
> 通过 alkaid0 的 `/openai/v1` 代理转发时，开启后会把客户端自带的 `x-opencode-session` 原样透传。

> `run` 工具默认在沙盒内执行命令（Linux：user namespace + chroot；Windows：受限令牌 + DACL）。
> 沙盒对文件系统的规则是：**全盘只读**，只有下列路径可写——工作区（会话激活目录）、系统临时目录、
> Python venv、git 仓库的 `.git`（含 worktree 的 commondir）、工具与 shell 的运行时目录（`~/.config/gh`、
> bash/zsh 历史等）。alkaid0 的配置目录与日志目录不可读写；工作区 `.alkaid0` 只能列出条目，
> 其中 `skills`、`images` 只读，`temp` 可读写。`temp` 是给 AI 用的临时目录：`read` / `edit` / `file`
> 同样放行它（复数写法 `temps` 等价，存在时才放开），其余 `.alkaid0` 内容继续受保护。
> 需要突破这些限制时把 `run` 的 `sandbox` 置为 `false`，
> 或配置 `DisableSandbox`（全局 / Agent 级）与 `ALKAID0_DISABLE_SANDBOX=true`。

### 图片（Vision）

支持视觉的模型可以直接接收图片：

- 客户端在 `session/prompt` 的 `prompt` 数组里发 `image` 内容块（`data` base64 或 `data:` URI），单条最多 4 张；
- 服务端按模型配置 `VisionMaxImageDimension`（默认 1568，0 表示不缩放）缩放后存入工作区 `.alkaid0/images/{sha256}.{ext}`，模型只收到缩放后的那份；
- AI 可用 `read` 读取工作区图片文件或 `@image/{id}`，图片以 `image_url` 内容块注入上下文；
- 客户端可用 `fs/read`（`path="@image/{id}"`）取回原图（base64 + 宽高）；`file` 工具支持 `src="@image/{id}"` 按二进制复制；
- 图片同样进入 trace，但内容不可 diff、永远整块注入；用户消息附带的图片锚定在该消息之后，后续轮次不会搬家。

协议细节见 `docs/acp/extension.md` §4.3 与 `docs/acp/fs.md`。

### 数据脱敏（DataMask）

配置中的 `DataMask` 控制安全 key 上下文：请求发送给模型前把 apikey/JWT/手机号/公网 IP/session/cookie 等替换为同格式假值，流式响应中再还原，模型与日志不会接触到原文。各类型开关见 `docs/schemas/config.json`；`/mask add <值>` 可追加自定义脱敏值。

演示或直播时可开启 `mask_client_messages`：发往客户端的内容（用户消息、AI 正文/思考、工具参数、历史回放、摘要与会话标题）同样显示为假值，且与模型侧使用同一套映射；模型输入与本地数据库仍保留原文。默认关闭，依赖 `enable` 总开关。

映射表会随会话历史增长，因此默认开启自动淘汰（`key_mapping_evict_enable`）：超过 `key_mapping_idle_hours`（默认 24，下限 6）既没有被出站脱敏命中、也没有新建的映射会被分批删除；`/mask add` 添加的 `custom` 映射永不自动删除。阈值不应小于所用模型的 prompt 缓存保留期（DeepSeek 3h、Anthropic 5m–1h），否则同一个原值可能换到新假值而让前缀缓存失效；`key_mapping_max_rows`（默认 5000）只是软上限，剩余行都还在热窗口内时只记告警、不越过空闲阈值强删。需要立刻清理时用 `/mask clean`；`/mask clean --force` 忽略空闲阈值清掉所有非自定义映射，适合数据库已经很大且接受一次前缀缓存失效的场景。

### 事件钩子（Hooks）

配置中的 `Hooks` 可以在会话的关键时刻执行外部命令。命令在事件发生时**同步执行**（阻塞到命令退出后才继续会话流程），适合做桌面通知、日志归档、外部系统联动等。

| 事件 | 触发时机 |
|---|---|
| `OnCronjobWakeup` | cron 定时任务唤醒会话时 |
| `OnUserMessage` | 用户发送普通消息（非斜杠命令）时 |
| `OnTaskFinish` | 一轮 AI 回合结束时（含正常结束、用户取消与出错） |

- 每个事件是一个命令数组，按配置顺序逐条执行；某条命令失败只记录日志，后续命令照常执行，也不影响会话本身。
- 命令经 `Agent.UseShell` 配置的 shell 执行，与 AI 的 `run` 工具使用完全相同的选择：未配置时按平台默认（Linux `bash`、macOS `zsh`、Windows `powershell.exe`），参数约定也一致（powershell `-NoProfile -Command`、cmd `/C`、其它 `-c`）。
- 命令的工作目录为会话的工作目录；环境变量为进程环境 + 配置的 `Agent.TerminalEnvs`（与终端任务一致，但不注入 `SANDBOX` 等 `run` 工具专用变量），另注入：
  - `SESSION_ID`：会话 ID（数字）
  - `SESSION_PATH`：会话工作目录的绝对路径

  这两个会话变量的优先级高于 `Agent.TerminalEnvs` 中的同名键。

```json
{
    "Hooks": {
        "OnCronjobWakeup": ["echo \"cron woke session $SESSION_ID\" >> \"$SESSION_PATH/.alkaid0/hooks.log\""],
        "OnUserMessage": ["notify-send 'alkaid0' \"会话 $SESSION_ID 收到新消息\""],
        "OnTaskFinish": []
    }
}
```

### 云 / 随行（Cloud / Companion）

随行会在进程内嵌一个 tailnet 节点（[tslite](https://github.com/cxykevin/tslite)），把本机 ACP HTTP 服务在**应用内 7 层**直接挂到 tailnet 的 `Server.Port`（默认 7433）上。端点集合与本地监听完全一致：`/`、`/info`、`/gc`、`/debug/pprof` 与 `Server.Path`，鉴权仍是 `Server.Key`。tailnet 内任意设备都可用 `http://<节点名>:7433<Path>?key=<Server.Key>` 连接；传输本身由 WireGuard 加密（明文 HTTP，不需要额外证书）。

- **必须带 `enable_companion` 编译标签**才会编入：默认构建不含随行（配置里启用只会收到一条「未编入」通知）。官方发行版由 CI 带标签构建。
- `Server.Key` 为空时**不启动**——否则等于把可执行命令的 RPC 裸奔在 tailnet 里。
- 节点名默认 `alk-<主机名>`；客户端按 `alk-` 前缀探测随行节点。

```bash
CGO_ENABLED=0 go build -trimpath -tags enable_companion -ldflags="-s -w" -o alkaid0 .
```

| 字段 | 默认 | 说明 |
|---|---|---|
| `Enable` | `false` | 是否启用随行（还需编译标签） |
| `Hostname` | `""` | 节点名；空则 `alk-<主机名>` |
| `AuthKey` | `""` | tailnet 认证密钥（空则不启动） |
| `ControlURL` | `""` | 控制平面地址（自建 Headscale）；空则官方控制平面 |
| `TrustedDomains` | `[]` | 控制平面域名白名单；**非空即整体替换**默认的 `tailscale.com` / `tailscale.io` |
| `LoginURL` | `""` | 额外信任的登录主机（只影响登录跳转白名单，不改变 `ControlURL`） |
| `StateDir` | `""` | 节点状态目录；空则 `<配置目录>/companion` |

```json
{
    "Cloud": {
        "Companion": {
            "Enable": true,
            "Hostname": "alk-myhost",
            "AuthKey": "tskey-auth-...",
            "ControlURL": "https://headscale.example.com",
            "TrustedDomains": ["example.com"],
            "LoginURL": "https://login.example.com",
            "StateDir": ""
        }
    }
}
```

行为要点：

- 需要交互登录时，登录链接写入**配置文件同级**的 `ts_url.txt`（同时写进程级通知与日志），用户读该文件即可完成认证。
- 认证类失败**不重试**（等配置变更）；其它错误按指数退避**无限重试**（1s 起翻倍，无上限）。
- 配置热重载（`/reload`、`alk.cxykevin.top/config/set`）立即按新配置重建节点；配置未变时不重建连接。
- 状态查询：`alk.cxykevin.top/companion/status`（能力标记 `alk.cxykevin.top/companion`），返回是否编入 / 启用 / 正在监听、节点名、tailnet 域名与地址、可直接使用的完整地址（含 key）、登录链接与最近错误。
- 项目级配置覆盖（`.alkaid0/override.json`）**不能**修改 `Cloud`：网络暴露面属于进程级能力。

### 远程配置 RPC

支持通过 RPC 方法 `alk.cxykevin.top/config/get` 和 `alk.cxykevin.top/config/set` 远程读取和修改配置，方便客户端集成。默认操作全局配置；传入 `project=true` 与已绑定会话的 `sessionId` 时，读写该会话工作区的 `.alkaid0/override.json`（详见 `docs/acp/extension.md` §3.6）。

---

## 客户端

配置完上述 json 后直接启动主程序，服务端会在 `ws://<host>:<port>/<path>` 开启一个 websocket 服务。此时服务端同时会启动一个标准的 stdio 服务器便于调试。

服务端使用 Query 参数认证。在 Query 参数中添加 `key=<key>` 即可。如果没有 Query 参数选项，则可以在 `Path` 中设置 `/acp?k=<key>`。

支持 Websocket 桥接的客户端可以直接链接。只支持 stdio 的客户端可以使用提供的 helper 链接。

> 目前 helper 只支持 `ws`，不支持 `wss`。

可以通过 `./可执行文件 acp` 启动服务端内置 helper。如果你需要轻量化部署并链接到远程，则可以使用单独的 helper 可执行文件并不带任何参数启动。如果你使用 `go install` 安装，则服务器绑定到了 `alkaid0`，单独的 helper 可以使用 `alk` 命令。

**helper 会自动读取本机的 `~/.config/alkaid0/config.json` 并自动链接，一般本机无需再次手动配置 key。**

如果你需要链接到远程或自动链接无效，可以使用以下参数：

- `-config` 配置文件路径
- `-host` 服务器的 host
- `-port` 服务器的 port
- `-path` 服务器的 path
- `-key` 服务器配置的 websocket key

> 如果你无法链接请检查是否在服务端和客户端都设置了 `key`。服务端不允许空 `key` 启动（stdio 服务器正常工作）。
>
> 如果内置的 stdio 导致服务器自动退出或其它问题，则可在 `config.json` 中设置 `disableStdioServer` 为 `true` 以禁用。

---

## 会话管理

支持会话断连延迟释放——客户端断开后会话不会立即销毁，保留上下文状态，允许客户端重新连接后恢复。同时支持后台运行模式，适合长时间执行的命令或任务。

---

## 请求重试

网络请求采用指数退避重试机制：未设置会话 goal 时最多重试 3 次（1s / 2s / 4s）；设置了 goal 的会话**不限制重试次数**，直到请求成功或遇到不可恢复错误。

- 仅在流式响应尚未开始时重试；已经开始输出后不会重试，避免历史里出现两份半截回复。
- 用户取消（`session/cancel` / Esc）与上层 context 超时不重试。
- 余额/额度类错误（`balance`、`quota`、`欠费` 等关键词）不重试，直接结束本轮并报错。
- 每次重试前广播 `alk.cxykevin.top/session/retry`（`attempt` / `backoffMs` / `error`），客户端可展示重试状态（见 `docs/acp/extension.md` §2.10）。

---

## 终端与命令执行

命令执行 PTY 实现：

- **Linux**：`/dev/ptmx` PTY
- **macOS**：基于 `openpty`
- **Windows**：管道透传 (ConPTY 无法正确在 Service 中工作)

### 沙箱隔离

| 平台 | 隔离机制 |
|------|----------|
| Linux | mount namespace + 挂载隔离 |
| Windows | 作业对象（Job Object）+ 令牌限制（Token Restrictions） |
| macOS | 暂无 |

### Skills

支持标准 Agent Skill（目录内含带 YAML frontmatter 的 `SKILL.md`）。服务会扫描安装目录
（`<可执行文件目录>/skills`、`<prefix>/share/alkaid0/skills`）、配置目录 `skills/`、
以及用户与工作区的 `~/.claude/skills`、`~/.agents/skills`、`<工作区>/.claude/skills`、
`<工作区>/.agents/skills`，把每个 skill 以 `skill.<name>` 的 scope 列进 `<scopes>`。

启用该 scope 会把 skill 目录软链接到 `<工作区>/.alkaid0/skills/<name>`，并把其中的
`SKILL.md` 自动加入会话读取上下文（trace list，等同一轮 read）；停用会删除该软链接，
同时移除该 skill 路径下的所有 trace（只删软链接与上下文记录，绝不删除真实目录）。
沙盒内 `.alkaid0/skills` 与各 skill 来源目录均为**只读**，避免技能定义被改写。

同名 skill 按「工作区 > 用户 > 配置 > 安装」的顺序覆盖。启用/停用依赖软链接（与 `file` 工具的
`link` 一致）：Windows 服务以 SYSTEM 运行时可正常创建；若手动以普通用户身份启动、又没开开发者模式，
启用 skill 会因缺少软链接权限而失败。

---

## 多 Agent 系统

支持动态创建、管理子 Agent（Subagent）：

- 每个子 Agent 可绑定特定工作路径、模型、提示词
- 支持独立的作用域（Scope）控制
- 子 Agent 可自动审批规则独立配置，未配置时回退到全局默认

## 会话目标（Goal）

会话可以设置一条 **goal**（短文本，最多 1024 字符），描述「任务完成时必须为真」的状态。设置后：

- goal 被强制注入主请求 system 消息的**最顶端**（`<goal>...</goal>`），且不参与 trace 锚点/差分，因此位置固定；摘要与标题请求也会在 system 末尾带上 goal。
- 主 Agent 每次正常结束（`end_turn`）时，服务端自动激活内置的 **goal-check** 内部代理校验 goal；它只读检查，不需要完成实际工作。
  - 校验代理调用 `deactivate_agent` 表示**未完成**：调用参数里的说明会作为打回理由注入主 Agent，主 Agent 继续工作。
  - 校验代理不调用生命周期工具并正常结束，表示**通过**，本轮回合才真正结束（广播 idle）。
- **通过校验即任务完成，goal 会自动清空**并广播空快照；取消或请求失败不会清空，目标会保留供用户继续。
- 主 Agent 输出为空时按异常处理：指数退避后重试，而不是直接结束。
- goal 由用户控制：`/goal <文本>` 设置/覆盖，`/goal clear` 清除；AI 只能通过 `edit` 工具写 `@goal`，且**仅在为空时允许写一次**，之后不可修改。goal 设置/变更会广播 `alk.cxykevin.top/session/goal`。
- 客户端可用私有方法 `alk.cxykevin.top/session/goal/get` / `set` 读写（见 `docs/acp/extension.md` §3.12）。

`Agent.GoalCheckModel` 控制校验代理使用的模型：默认 `-1` 表示跟随会话当前模型；大于 `0` 时使用指定模型（校验通常只需短上下文，可配一个更便宜的模型）。

普通子 Agent 若未调用 `deactivate_agent` 就结束，服务端不会让会话卡在子 Agent 状态：它最后一段输出会作为回传消息交给主 Agent；没有任何输出时则回传一条明确的异常说明。

## Agent 命令

- `/background (on|off)`: 切换后台运行模式，断连后保持会话存活
- `/compress`: 压缩上下文历史
- `/feedback <反馈内容>`: 提交反馈到反馈服务端
- `/goal [文本|clear]`: 查看/设置会话目标（goal）；无参数显示当前值，`clear` 清除。设置后每轮请求都会强制注入上下文顶端，并在主 Agent 结束时由内部 goal-check 校验是否完成；校验通过后 goal 自动清空
- `/help`: 显示命令帮助（无参数）
- `/index [clean|status|cancel|lsp-reset|history [limit]]`: 构建代码库索引（提取 LSP 符号 → 提交 embedding 任务）；子命令：`clean` 清库、`status` 显示进度、`cancel` 停止、`lsp-reset` 重置 LSP 失败计数、`history [limit]` 后台索引当前工作目录全部会话的历史轮次（每会话可选只取最近 `limit` 轮，已索引的跳过）。为防全盘扫描拖垮进程，单次索引最多 2 万个文件、单个文件最多 10 万字符；单个目录直接子项超过 1 万个立即终止；文件系统根、家目录、系统目录（`/etc`、`/var`、`/proc`、`/sys`、`/dev`、`/run`）、用户桌面/下载等目录拒绝建立索引
- `/init`: 分析代码库并生成 AGENTS.md 指导文件（无参数）
- `/mask add <值>|del <值>|clean [--force]`: 管理自定义脱敏值，`add` 出站脱敏并在响应中还原，`del` 停止脱敏；`clean` 立即清理过期的自动映射（默认按 `key_mapping_idle_hours` 判定，`--force` 忽略空闲阈值清掉所有非自定义映射）
- `/reload`: 从磁盘重载配置（无参数）
- `/s [short]`: 发送已配置短语，`/s <short>` 展开并发送，`/s`（无参数）列出所有短语
- `/title [标题]`: 设置会话标题，无参数时回退到 AI 生成标题
- `/usage [reset]`: 显示全局 token 用量（请求数、prompt / completion / cached token 与缓存命中率，并按模型分组）；`reset` 清零统计
- `/version`: 显示版本信息（无参数）

## 反馈与遥测（Feedback & Telemetry）

### 手动反馈

在会话中输入 `/feedback <反馈内容>` 即可将反馈提交到反馈服务端（feederback），并附带最近 60KB 日志与系统信息。反馈完成后会返回反馈 ID。

### 自动遥测（AutoTelemetry）

程序会每 30 天自动上报一次使用信息。首次启动不会立即上报，只在配置文件同目录写入 `telemetry.timestamp` 作为计时基线；安装满 30 天后首次上报。上报成功或失败都会更新该时间戳，避免服务端不可用时反复重试。

**采集内容：**

- 版本号、构建 commit、Go 版本
- 操作系统与架构
- 配置中使用的模型 ID

**不采集：**

- 对话内容、工作区代码
- 日志文件内容
- 配置中的密钥

**如何关闭：**

在 `config.json` 中设置：

```json
{
    "Feedback": {
        "DisableAutoTelemetry": true
    }
}
```

## ACP 协议扩展

alkaid0 实现 [ACP v2](https://agentclientprotocol.com/protocol/v2/migration.md) 协议（`protocolVersion: 2`），并对 ACP 做私有扩展。详见 [docs/acp/extension.md](docs/acp/extension.md) 与 [docs/acp/fs.md](docs/acp/fs.md)。

---

## 自动审批规则（AutoApprove / AutoReject）

自动审批规则使用 `github.com/expr-lang/expr` 实现。这是一个轻量级的表达式语言，支持 C 风格的基本的逻辑运算和函数调用。

### 1. 可配置字段
- 全局：`Agent.AutoApprove` / `Agent.AutoReject`
- Subagent：`Agent.Agents.{subagent}.AutoApprove` / `Agent.Agents.{subagent}.AutoReject`
- 规则空字符串表示不启用；Subagent 为空时会回退到全局默认。

### 2. 规则行为
- **Reject 优先**：命中 AutoReject 直接拒绝，即使同时命中 AutoApprove。
- **Approve 需全需**：所有 ToolCall 都命中 AutoApprove 才批准。
- 程序内置了一套规则，AutoReject 和 AutoApprove 均取或的关系。`AgentsConfig.IgnoreDefaultRules` 设置为 true 后，全局默认规则不生效。**除非你明确知道自己在做什么，否则不建议设置该字段。**

### 3. 可用变量
- `ToolCalls`：完整的 `[]ToolCall` Array
- `ToolCall`：当前工具调用（单个）
- `Agent`：当前 Agent 配置
- `Workdir`：当前工作目录（会话工作区根目录 + 当前子代理绑定路径）

`ToolCall` 结构：
- `ToolCall.Name`
- `ToolCall.ID`
- `ToolCall.Parameters`（`map[string]*any`，即 json 中 `Object`）

### 4. 可用函数
- `regex(pattern, text)` 正则匹配
- `contains(s, sub)` 字符串包含
- `hasParam(call, key)` 参数存在
- `param(call, key)` 参数值

### 5. 示例

#### 示例 A：仅允许 Read 自动批准（已经内置）
```
AutoApprove: "ToolCall.Name == 'read'"
AutoReject:  ""
```

#### 示例 B：拒绝任何包含 rm 的命令
```
AutoReject: "contains(ToolCall.Name, 'run') && regex('rm\\s', param(ToolCall, 'command'))"
```

#### 示例 C：只允许 shell 且 command 包含 git status 或 git diff
```
AutoApprove: "ToolCall.Name == 'run' && (contains(param(ToolCall,'command'), 'git status') || contains(param(ToolCall,'command'), 'git diff'))"
```

#### 示例 D：拒绝参数 key=path 且 path 以 /etc 开头
```
AutoReject: "hasParam(ToolCall, 'path') && regex('^/etc', param(ToolCall, 'path'))"
```
