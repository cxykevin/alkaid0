# Alkaid0 对 ACP (Agent Client Protocol) v2 协议的扩展

## 0. 规范

> 由于某些原因，alkaid0 未能按照 [ACP 规范](https://agentclientprotocol.com/protocol/extensibility#the-meta-field) 添加 `_meta` 字段进行扩展。所以所有 alkaid0 扩展的内容均在下方进行描述。

**本文档中所有数据类型描述均采用 `TypeScript` 风格。对于 `number` 等类型，其括号后表示其实际数据类型与范围，如 `number(uint64)` 表示 `number` 的实际范围遵从 uint64。**

---

alkaid0 的 **所有扩展字段均以 `alk.cxykevin.top/` 开头**，并使用 **下划线命名法**，如 `alk.cxykevin.top/summary` 等。

## 0. 协议扩展

alkaid0 所默认实现的协议是简单 `Websocket` 而非 [ACP 中建议的 `stdio`](https://agentclientprotocol.com/protocol/transports) (但 alkaid0 server 中保留了对 stdio 的支持)。

*关于 WebSocket 协议的使用，请参考 README.md 中相关说明。*

服务端会按配置文件描述开启一个 websocket 服务。(此时服务端同时会启动一个标准的 stdio 服务器，但并不建议使用，应优先使用 helper 代理)。

服务端使用 Query 参数认证。在 Query 参数中添加 `key=<key>` 即可。如果没有 Query 参数选项，则可以在 `Path` 中设置 `/acp?k=<key>`。

REST 端点（如 `/info`、OpenAI 兼容代理）与 WebSocket 共用同一份密钥：除查询参数外，也接受 `Authorization: Bearer <key>` 请求头。`/` 根路径保持公开。

`/gc` 是维护端点：携带正确密钥请求 `/gc?k=<key>` 后，服务端立即释放所有「没有进行中回合」的空闲会话（包括空闲但仍驻留在内存中的 loop 与请求缓存），**有客户端连接的会话同样会被回收**，其客户端连接会被强制断开（重连后通过 `session/resume` 恢复）；仍有进行中回合（请求/接收/工具执行/等待审批）的会话保留。释放完成后延迟 1 秒触发 GC 并尝试把空闲内存归还操作系统；响应为 `{"success":true,"released":<释放会话数>,"retained":<保留会话数>}`。Unix 平台也可向服务进程发送 `SIGUSR2` 触发同一逻辑。

`/debug/pprof` 是性能剖析端点（Go `net/http/pprof`）：与 `/info`、`/gc` 使用同一套鉴权（`?k=<key>` 或 `Authorization: Bearer <key>`，恒定时间比较），缺少或错误的密钥返回 `401 invalid token`，且不会进入 pprof 处理器。可用路径为 `/debug/pprof`（重定向到 `/debug/pprof/`）、`/debug/pprof/`（概览，同时负责命名 profile）、`cmdline`、`profile?seconds=<n>`、`symbol`、`trace?seconds=<n>`，以及 `heap`、`goroutine`、`allocs`、`block`、`mutex`、`threadcreate` 等命名 profile（支持 `?debug=1` 的文本形式），可直接用 `go tool pprof 'http://<host>:<port>/debug/pprof/profile?seconds=30&k=<key>'` 采样。

支持 Websocket 桥接的客户端可以直接链接。只支持 stdio 的客户端可以使用提供的 helper 链接。

Websocket 的每个请求体与 stdio 下的每个请求体均相同。

## 1. 特殊行为

### 1.1. 初始化

alkaid0 支持 [ACP v2 初始化](https://agentclientprotocol.com/protocol/v2/initialization)：`initialize` 返回 `protocolVersion: 2`、`capabilities`、`info` 与空 `authMethods`（空数组 = 客户端不得调用 `auth/login`/`auth/logout`，alkaid0 也不注册这两个方法）。

alkaid0 对于客户端并 **不强制** 要求客户端初始化，这与 [ACP 规范](https://agentclientprotocol.com/protocol/initialization) 不同。

服务端能力声明（ACP v2，标记均为 `{}` 对象而非布尔）：

```json
{
  "session": {
    "prompt": { "image": {}, "embeddedContext": {} },
    "delete": {}
  },
  "alk.cxykevin.top/alkaid0/v0.4": {},
  "alk.cxykevin.top/alkaid0/v0.5": {},
  "alk.cxykevin.top/alkaid0/v0.6": {},
  "alk.cxykevin.top/alkaid0/v0.7": {},
  "alk.cxykevin.top/msgqueue": {},
  "alk.cxykevin.top/cron": {},
  "alk.cxykevin.top/goal": {},
  "alk.cxykevin.top/background": {},
  "alk.cxykevin.top/role": {},
  "alk.cxykevin.top/notification": {},
  "alk.cxykevin.top/companion": {}
}
```

`alk.cxykevin.top/goal` 表示服务端支持会话 goal 的读写与推送（`.../session/goal/get`、`.../session/goal/set`，以及 `session/update` 中的 `alk.cxykevin.top/session/goal` 快照事件，见 §2.9/§3.12）。goal 推送与请求重试通知（§2.10）都是普通 `session/update` 通知，不要求客户端在 `initialize` 中声明能力。

`alk.cxykevin.top/background` 表示服务端支持会话后台运行模式（`/background on|off`）的推送：变更时向会话所有连接广播，`session/new` 与 `session/resume` 建连时向该连接补推一次快照（`session/update` 中的 `alk.cxykevin.top/session/background`，见 §2.11）。客户端不再需要轮询 `.../session/get_background`；该 RPC 仅为旧客户端保留。与 goal 一样，不要求客户端在 `initialize` 中声明能力。

`alk.cxykevin.top/msgqueue` 表示服务端支持会话消息队列。**客户端必须在自己的 `initialize` 请求 `capabilities` 顶层显式声明同名键**（值为 `{}` 或 `true`；缺失、`false` 或 `null` 均视为不支持），服务端才会向该连接推送队列事件（见 §2.8）。未声明的客户端不会收到任何 `msgqueue` 推送，但其 `session/prompt` 仍然可用：提交时服务端会走「终止当前生成 + 合并发送」的降级路径（见 §2.8 末尾）。

`alk.cxykevin.top/role` 表示服务端支持会话级 role（agent tag）：`session/new` 的 `alk.cxykevin.top/session/role` 参数、`configOptions` 中 `configId: "role"`、`session/set_config_option` 的 role 分支、私有方法 `.../session/role/get` / `.../session/role/set`（见 §3.13/§4.2），以及 `session/list` 每项返回的 `role` 字段。纯请求-响应 + `config_option_update` 广播，不要求客户端额外声明。

`alk.cxykevin.top/notification` 表示服务端支持**进程级自身状态通知**：Python 虚拟环境初始化中/失败这类与具体会话无关的服务端状态，通过 `.../notification/list` 拉取、通过 `alk.cxykevin.top/notification` 推送（见 §3.14）。**客户端必须在自己的 `initialize` 请求 `capabilities` 顶层显式声明同名键**（值为 `{}` 或 `true`）才会收到推送；未声明的客户端仍可主动调用 `.../notification/list` 轮询。

`alk.cxykevin.top/companion` 表示服务端支持**随行（cloud/companion）状态查询**：私有方法 `alk.cxykevin.top/companion/status` 返回节点是否编入 / 启用 / 正在监听、节点名、tailnet 地址、可直接使用的完整地址（含 key）、登录链接与最近错误（见 §3.15）。纯请求-响应，不要求客户端声明能力；随行的状态变化通过 `alk.cxykevin.top/notification`（§3.14）上报。

其中 `alk.cxykevin.top/alkaid0/v0.4`、`alk.cxykevin.top/alkaid0/v0.5`、`alk.cxykevin.top/alkaid0/v0.6` 与 `alk.cxykevin.top/alkaid0/v0.7` 为 alkaid0 扩展协议版本能力标记。v0.7 包含 prompt 的图片内容块与 `@image/{id}` 图片库（`session/prompt` 的 image 块、`read` / `fs/read` 取图、`user_message` 缩略图，见 §4.3）；v0.6 包含已结束终端会话内容查询（`alk.cxykevin.top/session/terminal/history`）、`tool_call_update` 顶层的 `alk.cxykevin.top/terminal_id`（终端 ID 与 run id 统一为 `@temp/run/<n>`，终端内容持久化于该路径，见 §5.4）；v0.5 包含 dynworkflow stdout 握手、workflow stdio 控制、workflow 状态持久化、workflow/update_xxx 实时广播与 workflow 快照通知。**v0.5 不提供 workflow 列表方法**——workflow 的枚举统一走 `alk.cxykevin.top/session/terminal/list`（活动）与 `.../terminal/history`（已结束）的 `workflow` 标记（见 §3.1/§3.2）。v0.4 能力保持兼容。

`session/list`、`session/resume`、`session/close` 是 `session` 基线能力，无需标记。

### 1.2. 多客户端支持

alkaid0 支持 **同一会话被多个客户端链接**。对于多客户端的情形，客户端会收到来自其它客户端的操作广播(所有消息的方式与 ACP 协议相同)。

客户端在其它客户端发起提示后，会收到 `session/update` 且 `sessionUpdate` 字段为 `user_message`（携带 `messageId`）的更新，随后收到 `state_update` 且 `state` 为 `running` 的更新。发起提示词的客户端自身 **也会接收到广播**。

在 [ACP v2 prompt 生命周期](https://agentclientprotocol.com/protocol/v2/prompt-turn) 中，`session/prompt` 的响应为立即的 `{}` 确认（纯 ack）。所有客户端（包括发起者）通过 `state_update` 的 `state: "running"` / `state: "idle"`（携带 `stopReason`）感知一轮前台工作的开始与结束。

## 2. `session/update` 扩展

> 下列标题均指 `session/update` 的 `sessionUpdate` 字段。

### 2.1. 标准事件（ACP v2）

alkaid0 现在遵循 ACP v2 标准事件，且字段置于 update 对象**顶层**（非 `content` 包装）：

- **消息**：`user_message` / `agent_message` / `agent_thought`（整消息 upsert，携带 `messageId` 与完整 `content` 数组）；`user_message_chunk` / `agent_message_chunk` / `agent_thought_chunk`（流式 chunk，携带 `messageId` 与单个 content 块）。
- **`state_update`**：`state` 为 `running` / `idle` / `requires_action`；`idle` 时携带 `stopReason`（`end_turn` / `max_tokens` / `max_turn_requests` / `refusal` / `cancelled`）。`session/prompt` 返回 `{}` 后按此驱动轮次状态。建连（`session/new`、`session/resume`）后服务端会先向该连接补发一条当前状态的 `state_update`：`state_update` 是事件而非快照，一轮由旧连接发起时广播的 `running` 不会随 resume 重放，不补发的话重连/恢复一个仍在运行的会话时客户端会一直显示空闲，停止（`session/cancel`）也不会发出。
- **`tool_call_update`**：首次出现某 `toolCallId` 创建调用，后续按 omit/`null`/value patch。`status` 取值 `pending` / `streaming` / `completed` / `cancelled`（`streaming` 为 alkaid0 的流式增量预览，0.1s 限流推送完整快照）。
- **`rawInput` / `rawOutput` 不发送**：标准 ACP 的这两个字段 alkaid0 **一律不填**（`tool_call_update` 与 `session/request_permission` 的 `subject.toolCall` 都不带）。工具入参统一由 `content` 给出——文本块（完整参数的 `Key: value` 渲染）与 `alk.cxykevin.top/calling_info.args`（见 §4.1），两者内容相同且**参数不省略**；客户端按 `content` 渲染即可，不需要也不再期望 `rawInput`。
- **`plan_update`**：`plan` 字段形如 `{ "type": "items", "planId": "plan_<chatID>", "entries": [...] }`。
- **`usage_update`**：`used` / `size`（`used` = 累计 token，`size` = 当前模型 `TokenLimit`）。
- **`config_option_update`**：`configOptions` 字段（顶层）。
- **`available_commands_update`**：`availableCommands` 字段，命令 `input` 形如 `{ "type": "text", "hint": "..." }`。
- **`session_info_update`**：会话元数据更新（标题/最后活动时间），字段置顶层。`title` 为会话最终展示标题（用户设置的标题优先，其次 AI 生成的标题）；`updatedAt` 为 RFC 3339 最后活动时间。
- **`tool_call_update` 的 `alk.cxykevin.top/run_id`**：`run` 提交后随对应工具调用回调在 update 顶层返回 run ID；提交失败时不返回。该 ID 形如 `@temp/run/1`（与终端 ID 是**同一个值**，见 §5.4），供 AI 在后续 `wait` / `kill` 调用中引用。
- **`tool_call_update` 的 `alk.cxykevin.top/terminal_id`**：`run` 工具调用对应的**终端 ID**（形如 `@temp/run/1`，与 `run_id` 同值）。前台与后台任务都会返回——工具提交任务后立即写入，因此该字段随最终状态（审批后/执行后）的 `tool_call_update` 广播。历史回放（`session/resume` + `replayFrom: { "type": "start" }`）的 `run` 工具调用同样携带该字段：直播时取自内存，回放时由落库的工具结果 `@temp/run/<n>` 反推。客户端据此把历史工具调用与终端对应起来，再用 `alk.cxykevin.top/session/terminal/history` 取回该终端的（持久化）内容，无需服务端再维护终端清单。

### 2.2. `alk.cxykevin.top/terminal_update`

终端生命周期与内容更新通知。所有字段位于 `update` 顶层，`terminals` 始终表示当前终端的全量快照。

> **终端 ID 与 run ID 是同一个标识**：统一为 `@temp/run/<n>`（形如 `@temp/run/1`），`terminal_update` 的 `terminalId`、`terminal/list` / `status` / `stop` / `history`、`tool_call_update` 的 `alk.cxykevin.top/run_id` 与 `terminal_id`、`wait` / `kill` 的 `command` 参数用的都是它。它同时是终端内容的持久化路径（内部路径 `run/<n>`），因此客户端凭该 ID 就能取回终端的持久化内容。序号按**工作目录**（workspace）重置，ID 在工作目录内唯一——一个工作目录可以有多个会话，因此**查询终端时必须带 `sessionId`**，服务端据此解析出该会话的工作目录并在其中匹配（详见 §5.4）。

- `updateType` ***string***：`full` 或 `incremental`，区分全量和增量推送。
- `terminals` ***object[]***：当前会话活动终端的完整列表；全量推送时包含每个终端的完整 `content`。任务结束后发送的 `stop` 更新中，该任务已从活动终端列表移除。例外：`alk.cxykevin.top/session/terminal/history` 的全量推送中，`terminals` 为本次取回的**已结束**终端；终端较多时该推送会按字节预算**分多帧**，每帧只包含一部分已结束终端，客户端应逐帧并入历史段（见 §3.1）。
- **活动终端帧的内容预算**：活动终端的 `full` / 增量推送不能拆帧（客户端把 `terminals` 当作活动列表整体替换），因此服务端把本帧所有终端的内容总量限制在约 2 MiB 以内（元数据全部保留；单条内容最多约 3 MiB，超出时截断并保留尾部）。装不下的条目只带元数据，客户端可对单个终端调用 `terminal/status` / `terminal/history` 取回（同样受该预算约束）。这样单帧始终低于客户端 WebSocket 读上限（如 alcoh 为 4 MiB），不会因一次大输出把连接打断。
- `terminalId` ***string?***：增量推送涉及的终端 ID（统一为 `@temp/run/<n>`，见 §5.4）。
- `status` ***string?***：终端状态；`start` 表示创建，`running` 表示运行中，`stop` 表示终端会话结束。
- `content` ***string?***：指定终端当前内容；状态查询和增量更新均会携带。

全量推送示例：

```json
{
  "sessionId": "sess_1:/workspace",
  "update": {
    "sessionUpdate": "alk.cxykevin.top/terminal_update",
    "updateType": "full",
    "terminals": [
      {
        "terminalId": "@temp/run/1",
        "sessionId": "sess_1:/workspace",
        "kind": "background",
        "status": "running",
        "command": "sleep 60",
        "content": "...",
        "createdAt": "2025-01-01T00:00:00Z"
      }
    ]
  }
}
```

增量推送示例：

```json
{
  "update": {
    "sessionUpdate": "alk.cxykevin.top/terminal_update",
    "updateType": "incremental",
    "terminalId": "@temp/run/1",
    "status": "running",
    "content": "最新终端内容",
    "terminals": [ ... ]
  }
}
```

触发时机：

- `session/resume` 完成连接注册后立即推送一次 `full` 快照。
- 终端启动、运行期输出刷新、终端结束时推送 `incremental` 更新；`stop` 表示客户端应结束该终端会话。
- **运行期实时内容**：命令一有输出就按节流（默认 500ms；无输出时每 60s 心跳一次）推送 `incremental`：首帧 `start`，其后 `running`。`content` 与 `terminals[].content` 都是**当前完整内容快照**（`[agent execute] $ <命令>` + 最近输出 + `[Background] Running... (elapsed: …)`），客户端整体替换即可；输出超过 2000 行时快照以 `(omitted)` 开头只保留末尾。命令结束时推送 `stop`，内容为完整最终结果。前台终端在运行期间同样会推送实时内容（此前只在结束时推送一次）。运行中输出很大时，服务端按上一条的帧内容预算裁剪（保留尾部），不会把超过客户端读上限的帧发出去。
- `alk.cxykevin.top/session/terminal/status` 成功调用时，除 RPC 响应外，还会通过请求 callback 立即推送一条 `full` 更新，包含该终端的完整内容。
- 终端结束后会从活动终端列表（`terminals`）移除；其内容同时持久化在 `@temp/run/<n>`（见 §3.1 `terminal/history`），客户端可用 `alk.cxykevin.top/session/terminal/history` 按 `terminalId` 取回——服务端重启后依然可查。
- 推送的终端是 workflow（或该终端已变为 workflow，`kind` 为 `workflow`）时，服务端会在同一条推送之外**附带一条 workflow 快照通知**（`alk.cxykevin.top/session/terminal/workflow/snapshot`，见 §3.2），携带该 workflow 当前的状态、graph 与 agent 状态；同一事件序号只推一次。

### 2.3. `alk.cxykevin.top/shell_stop`

后台 `run` 工具创建的 shell 任务结束时，服务端广播该事件。事件字段位于 `update` 顶层，不写入 `_meta` 或 `body`：

- `runId` ***string***：后台任务的 run id，形如 `@temp/run/1`。
- `terminalId` ***string***：对应终端 ID，与 `runId` 同值（见 §5.4）。
- `command` ***string***：脱敏后的展示命令。
- `status` ***string***：固定为 `stop`。
- `success` ***boolean***：命令是否成功结束。
- `killed` ***boolean***：命令是否因停止/取消而结束。

该事件只做广播，**不会**触发模型：终端无论被终止（`killed=true`）还是自行结束（`killed=false`），服务端都不再把它作为内部运行时事件注入 loop、不自动发起新一轮模型请求。模型只在下一次用户输入、或主动查询终端结果时（`run` 的 `wait` / 读取 `@temp/run/<n>`，见 §5.4）才会看到命令输出。

示例：

```json
{
  "sessionId": "sess_1:/workspace",
  "update": {
    "sessionUpdate": "alk.cxykevin.top/shell_stop",
    "runId": "@temp/run/1",
    "terminalId": "@temp/run/1",
    "command": "npm test",
    "status": "stop",
    "success": true,
    "killed": false
  }
}
```

### 2.4. `alk.cxykevin.top/agent_status`

触发时机：

- 首次正常请求（非 `/` 斜杠命令）完整响应后，服务端异步生成 AI 标题并写入 `Chats.AITitle`。
- `/title` 命令设置或还原用户标题（`Chats.Title`）时。
- 自动/手动 compress 完成后重生成 AI 标题（用户已设置手动标题时跳过）。

客户端可据此刷新会话列表展示。

### 2.5. `alk.cxykevin.top/summary`

- `type` ***string***: 内容类型。固定为 `text`。
- `text` ***string***: 摘要文本。为空意味着摘要启动生成还未结束。

> 摘要若出现异常则直接停止 loop 并在 loop 级别报错。

### 2.6. `alk.cxykevin.top/error_msg`

- 挂在 `state_update` 等 update 对象顶层的错误信息扩展（v2 无轮次内错误通道）。`state_update idle` 时若存在非空 `alk.cxykevin.top/error_msg` 表示本轮出错（`stopReason` 为 `refusal`）。

### 2.7. `alk.cxykevin.top/session/rewind`

报告一次会话 rewind 操作的结果。rewind 把会话头（活跃分支末端）移动到指定历史消息的**前一条**：**目标消息本身不保留**，与它之后的消息一起成为旁支，**不删除任何消息**、不改变会话与消息 ID（见 §5.1、§5.3）。旁支消息仍保留在库中；以某条消息的后继消息为 rewind 目标，即可把会话头移回该消息。会话的第一条消息没有前一条，不能作为 rewind 目标（返回错误）。该操作由内部隐藏命令 `__alk_rewind` 触发（不出现在 `available_commands_update` 与 `/help` 中），结果广播给会话的所有客户端（多客户端同步，见 §1.2）；成功与失败都会报告。

- `messageId` ***string***：rewind 的目标消息 ID（`msg_<dbID>`，见 §5.3）；成功后会话头为**该消息的前一条**（目标消息本身不保留）。
- `success` ***boolean***：操作是否成功；失败时不产生任何数据改动。
- `error` ***string?***：失败原因，仅失败时出现；随后还有一条 `idle` + `refusal` 的 `alk.cxykevin.top/error_msg` 命令轮收尾（见 §2.6）。

示例：

```json
{
  "sessionId": "sess_1:/workspace",
  "update": {
    "sessionUpdate": "alk.cxykevin.top/session/rewind",
    "messageId": "msg_42",
    "success": true
  }
}
```

### 2.8. `alk.cxykevin.top/msgqueue_update`

会话消息队列变化通知。**仅向 `initialize` 时显式声明 `alk.cxykevin.top/msgqueue` 能力的连接推送**。字段位于 `update` 顶层：

- `sessionUpdate` ***string***：固定为 `alk.cxykevin.top/msgqueue_update`。
- `revision` ***number(uint64)***：队列版本号，单调递增；客户端可据此丢弃乱序/过期快照。
- `reason` ***string***：`enqueued` / `started` / `updated` / `removed` / `cleared` / `flushed` / `snapshot`。
- `items` ***object[]***：本次变化后的**全量**剩余队列（FIFO 顺序）。
- `item` ***object?***：本次变化的那一项；`cleared` / `flushed` 时不带。`started` 的 `item.messageId` 为该条消息出队落库后得到的真实 `msg_<dbID>`。

队列项字段：

```json
{
  "id": "mq_12_5",
  "kind": "prompt",              // prompt | command
  "command": "/compress",        // 仅 command
  "args": "",                    // 仅 command
  "text": "跑一下测试",           // prompt 文本 / 命令原文
  "createdAt": "2026-10-18T09:00:00Z",
  "messageId": "msg_45"          // 仅 started 事件可能带
}
```

语义：

- 入队只写独立的队列表（`MsgQueueItems`），**不写主消息库、不进入历史回放**；出队时才写入 `Messages` 并广播 `user_message`，随后交给 loop。
- 每会话队列上限 **32** 项；队满时 `session/prompt` 返回错误并广播 `state_update idle`（`stopReason: refusal`）。
- dispatcher 仅在会话 `state_update idle` 后出队，**一次只派发一条**；派发失败（落库/loop 入队失败）会放回队首，等下一次 idle 重试。
- 参与 loop 的命令（`/compress`、`/__alk_rewind`、`/init`、`/s <phrase>`）与普通 prompt 共用同一队列；`/help`、`/index` 等立即返回的命令不入队。
- 队列持久化在会话数据库中，服务端重启/会话重连后按 `seq` 恢复并继续消费；`session/delete` 会清理该会话的队列行。
- `session/new`、`session/resume` 以及晚到的 `initialize` 都会向已声明能力的连接补推一次 `reason: "snapshot"` 的全量快照。
- **不支持该能力的客户端**：提交普通 prompt 或可入队命令时，服务端会先终止当前正在生成的 assistant 内容（`loop.Stop()`，必要时拒绝待审批工具），把队列中的内容与本次输入一起按 FIFO 冲刷：连续 `prompt` 项用 `\n\n` 合并为**一条**用户消息发送，`command` 项各自执行并作为合并批次的分界。

### 2.9. `alk.cxykevin.top/session/goal`

会话 goal 快照通知。goal 是「工作目录 + 会话」级别的短文本目标（上限 1024 个字符），由 `/goal` 命令、`edit` 工具的 `@goal` 虚拟对象或 `.../session/goal/set` 写入；它会被强制注入主请求 system 消息的最顶端，用于 goal-check 校验。

- `sessionUpdate` ***string***：固定为 `alk.cxykevin.top/session/goal`。
- `goal` ***string***：当前 goal，空字符串表示未设置。
- `updatedAt` ***string?***：RFC 3339 最后活动时间。

触发时机：

- `/goal <文本>` 设置/覆盖、`/goal clear` 清除、AI 首次写入 `@goal`、`goal/set` RPC 写入后，向会话所有连接广播。
- goal-check 校验通过（任务完成）后服务端自动清空 goal，并广播一次空 `goal` 快照。
- `session/new` 与 `session/resume` 建连后向该连接补推一次当前快照（空 goal 也推，客户端据此清空旧缓存）。

语义：

- goal 是会话元数据，不进入消息时间线、不产生 `user_message`；写入 goal 本身不触发模型回合。
- 用户按 Esc（`session/cancel`）中止时不修改 goal：目标保留，下一条提示词照常由主 agent 处理（如果中止时正处在 goal-check，服务端直接丢弃该内部校验轮，不会把它当作子代理停用去总结）。
- 进程在回合中途退出（崩溃 / 被 kill）后，`session/resume` 冷加载发现「状态停在非空闲 + goal 未完成」时会自动续接一次：先广播 `state_update`（state=running），再把「上一轮被中断、请继续该目标」作为内部运行时通知交给主 agent（不落库 `user_message`），随后照常进行 goal-check。
- 写入后不可再由 AI 修改（`@goal` 只在为空时允许写一次）；用户可随时用 `/goal` 或 RPC 覆盖/清除。
- 会话忙碌时也允许写入；同一回合的下一轮请求立即使用新值。

### 2.10. `alk.cxykevin.top/session/retry`

请求重试通知。当 LLM 请求在**尚未开始流式响应**时失败，服务端按指数退避重试前广播本事件。纯通知，不参与消息时间线。

- `sessionUpdate` ***string***：固定为 `alk.cxykevin.top/session/retry`。
- `attempt` ***number***：第几次重试（从 1 开始）。
- `backoffMs` ***number(int64)***：本次退避时长（毫秒）。
- `error` ***string***：失败原因摘要（已脱敏）。

语义：

- 未设置 goal 的会话最多重试 3 次（1s / 2s / 4s）；设置了 goal 的会话不限制次数，退避按 2 的幂递增（仅防溢出）。
- 余额/额度类不可恢复错误（`balance`、`quota`、`欠费` 等关键词）不重试，直接以该错误结束本轮。
- 用户取消、上层 context 超时、或流式响应已开始（`responseStarted`）时不重试。

### 2.11. `alk.cxykevin.top/session/background`

会话后台运行模式（`/background`）快照通知。后台模式为**进程内状态**（不落库，服务进程重启或会话冷加载后为 `false`），控制会话在所有客户端断开后是否继续保持活跃回合。能力标记 `alk.cxykevin.top/background`（见 §1.1）。

- `sessionUpdate` ***string***：固定为 `alk.cxykevin.top/session/background`。
- `background` ***boolean***：当前后台模式是否开启。

触发时机：

- `/background on|off` 修改后，向会话所有连接广播（包括发起命令的连接）。`/background` 是静默命令（不产生 `user_message`、不广播 `running`/`idle`），但本快照事件照常推送。
- `session/new` 与 `session/resume` 建连后向该连接补推一次当前状态（`false` 也推，客户端据此初始化/清除旧缓存）。

语义：

- 客户端应以本事件为准维护后台模式展示，**不再轮询** `alk.cxykevin.top/session/get_background`（该 RPC 仅为旧客户端保留，见 §3.7）。
- 本事件不进入消息时间线、不触发模型回合，也不改变回合状态。
- 后台模式只在会话加载期间有效；会话被释放后重新 resume 时，服务端补推的值为当前的 `false`。

```json
{
  "sessionId": "sess_1:/workspace",
  "update": {
    "sessionUpdate": "alk.cxykevin.top/session/background",
    "background": true
  }
}
```

## 3. 方法扩展

### 3.1. `alk.cxykevin.top/session/terminal/list` / `status` / `stop` / `history`

这四个私有方法均通过 `sessionId` 校验会话，并对 terminal 执行会话归属校验。

#### `alk.cxykevin.top/session/terminal/list`

请求：`{ "sessionId": string }`。返回 `{ "terminals": TerminalInfo[] }`，只包含当前活动终端；每个终端包含 `terminalId`（统一为 `@temp/run/<n>`，见 §5.4）、`sessionId`、`kind`、`status`、`command`、`reason`、`agentId`、`toolId`、`content`、`createdAt`，以及 `workflow`（***boolean?***，为 `true` 表示该终端是 workflow，见 §3.2）。列表中的 workflow 终端会各自附带一条 workflow 快照通知（§3.2）。

`kind` 取值：`foreground`（前台任务，默认）、`background`（`background: true` 的 shell / python 任务）、`shell`（阻塞超时被自动转为后台的交互式 shell）、`workflow`（dynworkflow 工作流，见 §3.2）。

**workflow 的枚举入口就是本方法与 `terminal/history`**：活动 workflow 出现在本方法的列表里并带 `workflow: true`，已结束 workflow 出现在 `history` 中并同样带该标记；服务端不提供单独的 workflow 列表方法。

#### `alk.cxykevin.top/session/terminal/status`

请求：`{ "sessionId": string, "terminalId": string }`（`terminalId` 为统一的 `@temp/run/<n>`，服务端校验前缀；ID 只在工作目录内唯一，故必须带 `sessionId` 才能定位到该会话工作目录下的终端）。返回 `{ "terminal": TerminalInfo }`，包含当前终端完整内容。成功时还会通过该请求的 callback 立即发送一条 `alk.cxykevin.top/terminal_update`，其 `updateType` 为 `full`；若该终端是 workflow，则再附带一条 workflow 快照通知（§3.2），客户端无需另行请求 `workflow/status` 即可渲染。

#### `alk.cxykevin.top/session/terminal/stop`

请求：`{ "sessionId": string, "terminalId": string }`（同一个统一 ID，前缀校验同上）。返回 `{ "terminalId": string, "status": "kill_requested" }`。终止是异步的，完成清理后通过 `alk.cxykevin.top/terminal_update` 发送 `status: "stop"`，随后广播 `alk.cxykevin.top/shell_stop`（`killed: true`）；两者都不触发模型（见 §2.3）。

#### `alk.cxykevin.top/session/terminal/history`

查询**已结束**终端会话的内容。终端结束后会从活动终端列表移除，增量推送只带最后一次内容；客户端错过推送、重连或想回看已结束终端时用本方法取回。

请求：`{ "sessionId": string, "terminalId"?: string }`。返回 `{ "terminals": TerminalInfo[] }`，只包含已结束（`status` 为 `finished` 或 `killed`）的终端，字段与 `list` / `status` 一致（另见下方 `restored`）。

- 省略或 `null` `terminalId`：返回该会话全部已结束终端（内存中仍存活的任务 + 仅剩持久化副本的终端），统一按 `createdAt`（再按 `terminalId`）升序；持久化副本条目 `createdAt` 为空，因此排在最前。
- 指定 `terminalId`：只返回该终端；ID 前缀不符（非 `@temp/run/<n>`）、终端不存在、不属于该会话或仍在运行时返回错误。

> `terminalId` 统一为 `@temp/run/<n>`（见 §5.4）；由于 ID 只在工作目录内唯一，本方法与 `status` / `stop` 一样必须带 `sessionId`，由服务端解析出该会话的工作目录后在其中定位终端。

`restored` ***boolean?***：仅本方法可能返回，为 `true` 表示该条目来自持久化副本（服务端重启后内存中已无该终端），此时只有 `terminalId` / `sessionId` / `content` 可信；该条目的 `workflow` 由持久化的 workflow 记录判定。

成功时除 RPC 响应外，还会通过该请求的 callback 推送 `alk.cxykevin.top/terminal_update`：`updateType` 为 `full`，`terminals` 为本次取回的已结束终端（含完整内容）。只返回一个终端时，该更新顶层同时携带 `terminalId`、`status`（固定为 `stop`）与 `content`，与 `status` 方法的即时推送同构；返回多个终端时不带这三个顶层字段，客户端按 `terminals` 中的 `terminalId` 归并。

**分帧与响应预算**：已结束终端较多时，服务端按 JSON 字节预算把完整内容拆成**多条** `terminal_update` 推送（每条最多约 1 MiB；单个终端的内容超过约 3 MiB 时会截断并保留尾部）。每帧的 `terminals` 仍然全部是已结束（`finished` / `killed`）条目，客户端应逐帧并入历史段，这不会清空活动终端列表。**单次查询（响应与推送的合集）最多返回 1000 个终端、内容总量最多 20 MiB**：超出时只保留最新的 1000 个终端，其余条目的 `content` 省略为元数据；需要更早的终端时请缩小查询范围，不要期待一次拿到全部历史。RPC 响应中的 `content` 只做兜底：总内容超过约 2 MiB 时仅前面的终端保留内容（单终端最多约 64 KiB），其余只带元数据；完整内容以推送帧为准，也可指定 `terminalId` 单独查询。这样可避免单帧超过客户端 WebSocket 读上限（如 alcoh 为 4 MiB）而被以 `close 1009` 断开连接、触发会话延迟释放。

#### 内容来源与持久化

终端结束时 `run` 工具会把输出写入该终端的持久化路径 `@temp/run/<n>`（对应数据库 `ReferFiles` 表，键为 ChatID + `run/<n>`；见 §5.4），因此**服务端重启后仍可查询**：

- 终端还在服务端内存中（同一次服务端运行周期内）：`content` 为内存内容快照，与终端全量推送完全一致，`kind` / `command` / `reason` / `agentId` / `toolId` / `createdAt` 等元数据齐全。
  - 已结束终端：完整的最终内容（命令头 + 全部输出 + `[Background] Finished: success=…`）。
  - 未结束的终端不会被本方法返回；若用 `terminal/status` 或 `list` 查询运行中的终端，拿到的同样是 §2.2 描述的**实时内容快照**（末尾 2000 行 + `Running... (elapsed)`），因此前端与 LLM 都能在命令结束前看到中间结果；LLM 侧对应 `@temp/run/<n>` 临时对象，运行期按同一节流刷新。**例外：workflow 终端的临时对象是渲染后的节点视图**（§3.2），终端 `content` / 推送仍是原始输出。
- 服务端重启后内存中已无该终端：读取上述持久化副本，此时条目带 `restored: true`，只有 `terminalId` / `sessionId` / `content` 可信，`status` 固定为 `finished`，其余元数据为空。持久化副本的截断规则：`AddTempObject` 与运行期刷新的 `UpdateTempObject` 都按字节截断到 64 KiB（保留末尾，以 `(omitted)` 开头）。workflow 终端重启后取回的 `content` 同样是 §3.2 的节点视图（视图末尾附加了原始输出）。
- 运行中的终端不属于已结束历史，其持久化副本同样不会出现在结果中。

> 客户端通常无需先调用本方法的列表形式：历史工具调用回放时，每条 `run` 调用都带 `alk.cxykevin.top/terminal_id`（见 §2.1），直接用该 ID 查询即可。`restored` 条目缺少元数据也正是因为元数据由工具调用侧提供。

`list` 只返回活动终端，始终不包含已结束终端。

### 3.2. dynworkflow stdout 与 workflow 私有方法

只有 `run` 工具的 `type: "python"` 可以触发 workflow。Python 源码包含 dynworkflow 导入语句时（`import dynworkflow[.x]`、`import os, dynworkflow`、`import os; import dynworkflow`、`import dynworkflow as ...`、`from dynworkflow import ...`；注释中的同名文本不匹配），服务端强制将任务后台化，并注入：

- `ALKAID0_WORKFLOW_REPORT=1`：开启 stdout JSONL 状态上报；
- `ALKAID0_WORKFLOW_SESSION_ID=<chatId>`：会话作用域（缓存隔离）；
- `ALKAID0_WORKFLOW_CONN_INFO=<ws URL>`：dynworkflow `AgentClient` 的连接信息，指向本机 WebSocket ACP 服务端（`ws://<host>:<port><path>`，`0.0.0.0`/`::` 等通配地址改写为 `127.0.0.1`，`key` 非空时附加 `?key=<key>`），工作流代码无需硬编码地址与 key。Linux/Windows 沙盒不限制网络，`sandbox` 为默认值时工作流可以建立该连接；把 `sandbox` 置为 `false` 同样可用。macOS 的 seatbelt 默认禁网，若将来接入该实现需要单独放行回环地址。

不会注册 workflow/start 方法。

Python run 的 `runId` 是 workflow 的唯一关联标识，同时绑定 Job、terminal、tool call、数据库记录和控制通道。只有已由该 Python run 的合法 stdout 事件登记的 runId 才能使用 workflow 控制协议。

#### workflow 会话的隐藏标记

dynworkflow 在 `session/new` 创建 Agent 会话时，按 alkaid0 的根级扩展约定在 params 顶层携带 `"dyn.cxykevin.top/hidden": true`。服务端同时接受 params 根级与 `params.args` 内两种位置：值为布尔 `true` 时新建会话被标记为隐藏（不出现在 `session/list`）；其他类型按未设置处理，不会导致 `session/new` 解码失败。

#### stdout 握手与过滤

`Flow.run()` 的 stdout 使用 bracketed-paste 握手：开始标记为 `\u001b[?2004h`，结束标记为 `\u001b[?2004l`。握手帧内每行是一个 JSONL 事件。服务端按增量数据解析，因此标记可以跨 read 分片。握手标记与帧内 JSON 从 terminal 输出中剔除；帧内无法解析为协议事件的行，以及超过缓冲上限（1 MiB）的异常帧内容，会作为普通终端输出返回而不是静默丢弃（避免命令崩溃在帧中途时整段输出消失）。帧外普通 stdout 和 stderr 仍作为终端输出。`Flow.run()` 还会在启动时输出一行 `\u001e dynworkflow \u001f` 运行标记；服务端在未成帧的普通输出中识别并把该行整行剔除（标记与行尾换行可跨 read 分片）。该标记不参与 workflow 判定——判定只依据上面的源码检测。

#### 事件更新

workflow 事件按 runId 持久化完整 graph、当前 node/agent 状态和有序事件日志，并广播为以下顶层 `session/update`：`alk.cxykevin.top/session/terminal/workflow/update_graph`、`update_node`、`update_node_result`、`update_agents_start`、`update_agent`、`update_node_code`、`update_node_log`。公共字段 `sessionId`、`runId`、`sessionUpdate`、`eventType`、`time`、`workflow` 以及事件字段直接放在 `update` 顶层，不放 `_meta` 或 `body`。graph 是完整快照，其余事件是增量更新。`node_result` 携带节点 `Result(value)` 的终值（缓存命中重放同样上报），需要 dynworkflow ≥ 0.1.3；`graph.nodes[].name` 是 `@flow.node("...")` 的显示名。dynworkflow 0.1.4 起一个节点可以同时返回 `Result` 与下游任务，因此同一节点会先上报 `node_result`、随后继续上报下游节点的 `node` 事件（`Result` 不再终止调度）。venv 初始化会确保 dynworkflow ≥ 0.1.4，旧版本不会上报 `node_result`，workflow 视图里也就读不到 `Result:`。

#### 事件字段

`update_<type>` 的载荷就是 dynworkflow 上报事件的字段（服务端原样透传，只补公共字段），完整定义以 dynworkflow 仓库的 `docs/protocol.md` 为准。常用字段速查：

| 事件 | 关键字段 |
|---|---|
| `graph` | `graph.nodes`（节点 id → `{ "name": 显示名 }`）、`graph.edges`（节点 id → 目标 id 数组）、`graph.start`（起始节点 id 数组） |
| `node` | `nodeId`、`state`（`wait` / `queue` / `running` / `done` / `error` / `terminated`）、`cached`、`args` |
| `node_result` | `nodeId`、`result`（节点 `Result(value)` 的终值；不可 JSON 序列化时序列化为字符串） |
| `agents_start` | `nodeId`、`callIndex`、`count`、`prompts` |
| `agent` | `nodeId`、`callIndex`、`agentIndex`、`agentCount`、`prompt`、`path`、`state`（`waiting` / `running` / `success` / `failure`）、`sessionId`、`attempt`、`tools` |
| `node_code` | `nodeId`、`name`（显示名）、`code`（源码，取不到时为 `null`） |
| `node_log` | `nodeId`、`message`（节点线程 `print` 的一行输出） |

- 公共字段 `workflow`：dynworkflow 事件自带该字段（其 flow id，如 `"e2e-full"`）时原样保留；事件没有该字段时服务端填 run ID 兜底。需要稳定的终端标识请用 `runId` / `terminalId`。
- 未知事件类型：服务端不做白名单，任何带非空 `type` 的帧内 JSONL 行都会作为 `update_<type>` 广播并持久化；客户端应忽略不认识的类型。

持久化查询不依赖客户端断线恢复：客户端需要状态时直接调用 status，从数据库读取最新快照和完整事件日志。服务端不保证通过 resume 重放 workflow 事件。

#### workflow 视图（read `@temp/run/<n>`）

workflow 终端的临时对象内容不是原始 stdout，而是按事件流渲染的节点视图（终端内容与推送仍是原始输出）：

```
{id1}->{id2}
{id2}->{id3}
- [ ] {id}: {NodeName}
  {logs}
  Result: {result}
```

- 前若干行是节点图的 mermaid 边（按 graph 中的节点/边顺序，去掉重复边）；
- 每个节点一行：未运行为 `[ ]`、运行中为 `[-]`、结束（done/error/terminated）为 `[X]`；`{id}` 是节点函数名，`{NodeName}` 是显示名（dynworkflow < 0.1.3 时回退到节点启动事件 `node_code.name`）；
- 该节点的 `node_log` 逐行缩进两格；有 `node_result` 时追加 `Result: {value}`（字符串原样，其余为紧凑 JSON）。多行终值首行写在 `Result:` 之后，其余行缩进四格，保证读到的内容仍然归属该节点；单个终值最多保留 120 行，超出以 `(result truncated, N more lines)` 提示——否则一个超长终值会把视图顶出临时对象的 64 KiB 字节上限，节点图与其它节点的 Result 反而读不到；
- 视图之后用 `----- raw output -----` 分隔并附加原始 stdout/stderr（Python traceback 等仍可见）。

视图尚未收到 `graph` 时（workflow 启动阶段）临时对象仍是原始输出，与 terminal 一致。内存与落盘均有上界：每节点保留最近 100 行日志（超出以 `(earlier log lines omitted)` 提示），视图与附加原始输出合计不超过 1900 行，整体也不超过临时对象上限 64 KiB——超出时视图自己按字节截尾（以 `(later output omitted: temp object is capped at … bytes)` 结尾），节点图在最前面不会被截掉。

#### workflow 控制与查询方法

**workflow 没有独立的列表方法**：活动 workflow 用 `alk.cxykevin.top/session/terminal/list` 枚举（`workflow: true` 标记 + 附带快照），已结束 workflow 用 `.../terminal/history` 枚举（`workflow` 标记由持久化记录判定），详情统一用 `workflow/status` 查询（见 §3.1）。不会注册 `alk.cxykevin.top/session/terminal/workflow/start`，workflow 只能由 Python run 自动产生。提供以下方法：

- `alk.cxykevin.top/session/terminal/workflow/status`：请求 `{ "sessionId": string, "runId": string }`。从持久化数据库返回完整 workflow、terminal、graph、当前 agent 状态和事件日志；workflow 已结束或当前不在内存中时也可查询。响应：

```json
{
  "runId": "@temp/run/3",
  "terminalId": "@temp/run/3",
  "status": "finished",
  "workflow": {
    "workflowId": "@temp/run/3",
    "runId": "@temp/run/3",
    "terminalId": "@temp/run/3",
    "name": "",
    "status": "finished",
    "currentNode": "report",
    "currentAgent": "",
    "lastSequence": 10,
    "createdAt": "2026-09-26T14:03:25Z",
    "updatedAt": "2026-09-26T14:03:27Z",
    "resultPath": "@temp/run/3"
  },
  "graph": { "nodes": { "scan": { "name": "Scan Docs" } }, "edges": { "scan": ["report"] }, "start": ["scan"] },
  "agentState": { "type": "agent", "nodeId": "report", "state": "success" },
  "logs": [
    { "sequence": 1, "type": "graph", "nodeId": "", "agentIndex": 0, "payload": { "type": "graph" }, "raw": { "type": "graph" }, "createdAt": "2026-09-26T14:03:25Z" }
  ]
}
```

  - `workflow` 与快照通知中的 `workflow` 同构；`workflowId` 当前等于 run ID（dynworkflow 的 flow id 见事件里的 `workflow` 字段与 `logs[].payload.workflow`）；`name` 与 `currentAgent` 为**预留字段，当前恒为空字符串**（服务端尚未写入）。
  - `graph` / `agentState` 为 JSON 快照，无数据时省略；`logs` 按 `sequence` 升序返回事件，每项含 `sequence`、`type`、`nodeId`、`agentIndex`、`payload`（持久化的结构化事件）、`raw`（原始 JSONL 行）、`createdAt`。
  - 单个 JSON-RPC 帧受客户端读上限（4 MiB）约束，服务端按 **2 MiB**（留足外层包装余量）的软预算限制响应整体（`workflow` + `graph` + `agentState` + `logs`）：事件日志按序列化后的实际字节数从最新往前收集，装不下时**只返回最近的一部分**并置 `logsTruncated: true`（更早的事件被省略）；`graph` 本身过大时会被**省略**并置 `graphTruncated: true`（`workflow` / `agentState` 仍完整，日志预算相应扩大），极端情况下 `logs` 为空。需要更早的日志时请按 `sequence` 分页/缩小范围查询，不要期待一次拿到全部事件。
  - `status` 优先取活动 Job 的实时状态（`running` / `finished` / `killed`），Job 不在内存时用持久化终态。
  - 该 run 从未产生事件（库内无记录）、`runId` 不属于本会话或不是 workflow 时返回错误；可选字段 `error` 仅在失败时出现。

- `alk.cxykevin.top/session/terminal/workflow/input`：请求 `{ "sessionId": string, "runId": string, "input": object }`。`input.cmd` 必须为字符串，按 `cmd` 校验后续字段：

```json
{"cmd":"shutdown"}
{"cmd":"node","nodeId":"scan_docs","action":"terminate"}
{"cmd":"agent","nodeId":"scan_project","callIndex":1,"agentIndex":1,"action":"retry"}
```

  - `shutdown`：无额外字段；
  - `node`：`nodeId` + `action` ∈ `terminate` / `restart`；
  - `agent`：`nodeId` + `callIndex` + `agentIndex` + `action` ∈ `terminate` / `retry`。
  - 校验通过后服务端把 `input` 对象作为一行 JSON 写入 Python stdin，响应 `{ "accepted": true, "runId": "@temp/run/<n>" }`；`input` 为空、`input.cmd` 非法或 run 不是活动 workflow 时返回错误。

- `alk.cxykevin.top/session/terminal/workflow/stop`：请求 `{ "sessionId": string, "runId": string }`。先写入 `{"cmd":"shutdown"}` 优雅关闭；写入失败（stdin 已关闭或写失败）时复用 terminal 的 kill 路径强制终止。响应 `{ "accepted": true, "runId": "@temp/run/<n>" }`；对已结束的 workflow 返回错误。

所有方法执行 session、runId 和 terminal 所有权校验。shell、sleep、wait 和普通 Python run 不能作为 workflow 控制目标；`input` / `stop` 仅允许活动 workflow，`status` 可读取已结束记录。

#### 快照通知 `alk.cxykevin.top/session/terminal/workflow/snapshot`

除按事件增量推送外，服务端还会在**涉及某个 terminal 的查询与推送**中主动通知前端该终端是 workflow：字段与 `workflow/status` 响应同构，直接置于 `update` 顶层——`sessionId`、`sessionUpdate`、`runId` / `terminalId`（两者都是该终端的统一 ID）、`time`、`workflow`（含 `workflowId`、`status`、`currentNode`、`currentAgent`、`lastSequence` 等）、`graph`（JSON 快照）、`agentState`。**不含 `logs`**：需要完整事件日志时调用 `workflow/status`。

快照通知同样受 §3.2 的 **2 MiB** 单帧软预算约束：`graph` 过大时会被省略并在 `update` 顶层置 `graphTruncated: true`（`workflow` / `agentState` 仍完整），客户端应把它当作「图过大、无法在一次推送中完整传输」而不是「没有图」。

触发时机：

- `alk.cxykevin.top/session/terminal/status` / `history` 取回的终端是 workflow 时，除 `terminal_update` 外对该连接再推一条快照。
- 终端全量/增量推送（含 `session/resume` 的 full 快照）中出现的 workflow 终端，随推送广播快照。
- 该终端"变为 workflow"（`kind` 变为 `workflow`）时同样按上述规则通知；服务端以**当前 job 的 kind** 或持久化 `Workflows` 记录判定（后者使服务端重启后、内存中已无该 job 的终端也能被识别）。
- 广播按 `lastSequence` **去重**：同一事件序号只推一次，避免终端周期刷新（60s ticker）重复推送未变化的 workflow 状态；直接查询（status/history）引发的单连接推送不去重。
- **超大事件降级**：单个 workflow 事件（典型是携带整张图的 `.../workflow/update_graph`）序列化后超过 2 MiB 时不直接推送（事件本身已正常落库），改为广播一次受上述预算保护的快照通知（`graph` 过大时带 `graphTruncated: true`）。客户端不会因为一次巨大的图更新而断连；完整事件仍可通过 `workflow/status` 的 `logs` 查询。

#### 数据库

服务端通过 AutoMigrate 保存 `Workflows` 和 `WorkflowEvents`：前者保存 runId、workflowId、ChatID、TerminalID、状态、时间、最新 graph、当前 node/agent 状态和最后日志序号；后者按 runId 和 sequence 保存结构化事件及 payload，用于 status 查询。查询优先使用数据库中的持久化状态；workflow 仍在内存运行时，仅用活动 Job 状态覆盖返回的状态字段。

状态随 job 实时落库：首个事件建行时写 `status="running"` 与 `started_at`；终端结束（正常结束、失败、被 kill、进程 panic 均包含）时立刻写终态 `finished`/`killed`（与终端状态同源）与 `finished_at`，失败时写 `error`，并写 `result_path`（统一终端内容路径 `@temp/run/<n>`）。终态落库后强制广播一次快照：终态不改变 `lastSequence`，按序号去重会把它挡掉。事件与终态的落库/广播在会话级有序队列中异步执行：Python stdout 拷贝协程只入队，不等待数据库与网络；队列满时丢弃并告警，避免反压工作流输出。

### 3.3. `session/resume` 与 `replayFrom`

- 省略或 `null`：仅重连，不重放历史。
- `{ "type": "start" }`：重放**当前活跃分支**的对话历史（从根到会话头，即活跃分支末端的消息路径），以 `user_message` / `agent_message` / `agent_thought` 整消息 upsert 形式，携带与直播一致的 `messageId`，客户端据此 upsert 而非重复。rewind 移动会话头后重放序列随之变化：旁支消息不属于活跃分支，不会出现在重放中（见 §2.7）。

#### 历史回放分页 `alk.cxykevin.top/session/cursor`

一次 `session/resume` 最多回放 **200 条**消息（活跃分支按 `id` 升序，含 user 消息、agent 消息与工具结果）。回放**从最新（活跃分支末端）往更早的方向翻页**：首屏拿到的是最近 200 条，继续翻页才是更早的历史，与 `session/list` 的「新的在前」一致。还有更早的消息未回放时，响应携带扩展字段 `alk.cxykevin.top/session/cursor`；把它**原样**作为下一次 `session/resume` 请求的参数（同名扩展字段，位于 `params` 顶层）传入即可继续回放更早的一页。响应不含该字段表示已回放到活跃分支最早一条消息。

```jsonc
// 首页：省略游标，取活跃分支最新的 200 条
{ "jsonrpc": "2.0", "id": 1, "method": "session/resume",
  "params": { "sessionId": "sess_1:/path", "cwd": "/path", "replayFrom": { "type": "start" } } }

// 响应：本页为最近 200 条（最后一条即时间线末端），还有更早的消息 → 返回继续向前翻的游标
{ "jsonrpc": "2.0", "id": 1, "result": {
    "configOptions": [ /* … */ ],
    "alk.cxykevin.top/session/cursor": "eyJtIjoyMjF9" } }

// 下一页：原样回传游标，取更早的 200 条
{ "jsonrpc": "2.0", "id": 2, "method": "session/resume",
  "params": { "sessionId": "sess_1:/path", "cwd": "/path",
              "replayFrom": { "type": "start" },
              "alk.cxykevin.top/session/cursor": "eyJtIjoyMjF9" } }
```

规则：

- **页内仍按 `id` 升序**：每一页都是连续的时间序片段，首屏那页以时间线末尾结尾，会话头则落在翻到最后一页（最早那页）时；客户端把后续页接到时间线前端即可，与不分页相比只多了「先拿到最新一页」这一点。
- 游标**对客户端不透明**，只能原样回传；不是本服务端生成（格式非法）时返回 `invalid cursor` 错误，而不是静默回到最新一页重放。
- 游标指向本页**最早**一条消息，以它的**数据库消息 ID** 定位：下一页取严格早于该消息的一页，与分页大小、会话此后新增的消息都无关（新增消息只会出现在更新的一端，不会造成重复）。
- 页边界可能落在「agent 消息 → 它的工具结果」之间：该 agent 消息的工具调用在**工具结果所在的那一页**回放（整消息不重复回放），渲染出的 `toolCallId` 中的 messageId 仍是该 agent 消息，与不分页时逐条一致。
- 游标指向的消息被删除、或 `rewind` 后不再属于活跃分支时，仍按 ID 稳定地取更早的一页：不重复、不遗漏、不报错。
- 分页只作用于回放本身；`configOptions`、终端快照、plan、`available_commands_update` 等仍在每次 `session/resume` 时照常返回。

### 3.4. `session/request_permission`（服务端 → 客户端）

工具待审批（自动审批规则未命中）时，alkaid0 按 [ACP v2 权限](https://agentclientprotocol.com/protocol/v2/tool-calls#requesting-permission) 发起 `session/request_permission` 请求：

```json
{
  "jsonrpc": "2.0",
  "id": "perm_1",
  "method": "session/request_permission",
  "params": {
    "sessionId": "sess_1:/path",
    "title": "Approve tool call: edit",
    "subject": {
      "type": "tool_call",
      "toolCall": {
        "toolCallId": "call_1_2_tid",
        "title": "[Call edit]tid",
        "kind": "edit",
        "status": "pending",
        "content": [
          { "type": "alk.cxykevin.top/calling_info", "name": "edit", "args": { ... } }
        ]
      }
    },
    "options": [
      { "optionId": "allow_once", "name": "Allow once", "kind": "allow_once" },
      { "optionId": "reject_once", "name": "Reject once", "kind": "reject_once" }
    ]
  }
}
```

客户端回包（响应本请求的 id）：

```json
{ "jsonrpc": "2.0", "id": "perm_1", "result": { "outcome": "selected", "optionId": "allow_once" } }
```

语义：

- `outcome: "selected"` 且 `optionId: "allow_once"` → 批准，工具执行后继续。
- `optionId: "reject_once"` 或 `outcome: "cancelled"` → 拒绝（等价 cancel）：待审工具广播 `tool_call_update(status=cancelled)`，随后 `state_update idle(stopReason=cancelled)`，本轮结束，不执行工具。

### 3.5. `alk.cxykevin.top/config/reload`

重载配置文件。无参数，异步执行。成功时对带 ID 的请求返回 `result: null` 响应（不挂起客户端）。

### 3.6. `alk.cxykevin.top/config/get` `alk.cxykevin.top/config/set`

获取和设置配置。默认（`project=false`）操作进程全局配置；`project=true` 时按会话工作区操作项目 override 文件。

#### 3.6.1. `alk.cxykevin.top/config/get`

获取配置快照。

- **请求参数**：

  ```json
  {
    "project": false,
    "sessionId": "sess_1:/path/to/workspace"
  }
  ```

  - `project` ***bool***（可选，默认 `false`）：`true` 时返回该会话工作区的「全局 + override」生效配置。
  - `sessionId` ***string***：`project=true` 时必填，且必须是当前连接通过 `session/new` 或 `session/resume` 绑定过的会话。

- **响应**：

  ```json
  {
    "config": { ... },
    "project": {
      "path": "/path/to/workspace/.alkaid0/override.json",
      "override": { ... },
      "applied": true,
      "error": ""
    }
  }
  ```

  - `config` ***object***: 生效配置快照。`project=false` 时是全局配置，行为与历史版本一致。
  - `project` ***object***: 仅 `project=true` 时返回。`override` 是原始 override 文件内容（无文件为 `{}`）；`applied` 表示是否成功应用；`error` 为权限、符号链接、JSON 或 IO 错误。

> 响应是 JSON 快照，不是全局配置对象的指针；`project=true` 只影响当前会话所在工作区。

#### 3.6.2. `alk.cxykevin.top/config/set`

写入（部分更新）配置。默认写入全局配置并触发重载钩子；`project=true` 只更新会话工作区的 override，不触碰全局配置、不触发全局 reload hooks。

- **请求参数**：

  ```json
  {
    "config": { ... },
    "project": false,
    "sessionId": "sess_1:/path/to/workspace"
  }
  ```

  - `config` ***object***: 配置补丁。全局模式下为深层部分更新；项目模式下合并进现有 override（对象递归合并、map 同名 key 合并、`null` 删除 map key、**数组整段替换**）。
  - `project` ***bool***（可选，默认 `false`）。
  - `sessionId` ***string***：`project=true` 时必填，且必须绑定到当前连接。

- **响应**：成功时返回空对象 `{}`。

- **错误**：

  | 场景 | 错误信息 |
  |---|---|
  | `config` 缺失 / `null` | `"config is required"` |
  | `config` 不是合法 JSON | `"invalid JSON config"` |
  | `project=true` 缺少 sessionId | `"sessionId is required when project=true"` |
  | 会话未绑定到当前连接 | `"session ... is not bound to this connection"` |
  | 全局 config 字段不匹配 | `"failed to apply config: ..."` |
  | 项目 override 写失败 | `"failed to write project override: ..."` |

项目 override 写入使用同目录临时文件 + rename 原子替换，并强制 `0600`；Unix 上读取时同样要求严格 `0600`，符号链接/目录/非法 JSON 一律忽略并回退全局配置。`全局 + override` 合并时 slice 追加，而编辑 override 文件自身的 patch 中 slice 替换。

### 3.7. `alk.cxykevin.top/session/get_background` / `alk.cxykevin.top/session/get_effort`

- `sessionId` ***string***: 会话 ID。

查询会话后台运行模式（`background` 布尔）与当前推理强度（`effort`，`unset`/`low`/`medium`/`high`/`max`/`xhigh`）。推理强度也可经 `session/set_config_option`（`configId: "thought_level"`）修改。

> 后台模式已改为**主动推送**：`/background` 变更与建连时服务端都会广播 `alk.cxykevin.top/session/background`（§2.11）。`get_background` 仅为兼容旧客户端保留，新客户端不应再轮询它。

### 3.8. `alk.cxykevin.top/list_subagent`

- `sessionId` ***string***: 会话 ID。

列出当前项目所有的 Agents 和 Tags。

返回值：

- `agents` ***object[]***: 所有 Agents。
  - `name` ***string***: Agent 名称。
  - `tag` ***string***: 使用的 Agent Tag。
  - `path` ***string***: Agent 绑定到的路径。
- `tags` ***object[]***: 所有 Tags。
  - `name` ***string***: Agent Tag 名称。
  - `id` ***string***: Tag ID。
  - `modelID` ***number(int32)***: Tag 对应的 Model ID。
  - `color` ***string***: 展示颜色。Hex 格式。
  - `autoApproveExpr` ***string***: 自动批准表达式。`github.com/expr-lang/expr` 格式。
  - `autoRejectExpr` ***string***: 自动拒绝表达式。`github.com/expr-lang/expr` 格式。
  - `description` ***string***: Tag 描述。人类可读。
  - `prompt` ***string***: Agent Tag LLM 完整提示词。
  - `shortPrompt` ***string***: Agent Tag LLM 简短提示词。在 Agent 激活前使用。

### 3.9. `session/update`（客户端 → 服务端，双向扩展）

ACP v2 中 `session/update` 是服务端 → 客户端的通知（含 `session_info_update` 变体）。alkaid0 同时将其注册为客户端可调用的**请求方法**，用于重命名会话标题。请求体与标准通知同构：

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "session/update",
  "params": {
    "sessionId": "sess_293:/path/to/project",
    "update": {
      "sessionUpdate": "session_info_update",
      "title": "Implement user authentication"
    }
  }
}
```

语义：

- 当前仅支持 `session_info_update` 变体（标题更新）。其他变体返回错误。
- `title`：非空 = 设置用户标题（展示优先）；空串 = 清除用户标题（回退 AI 标题）；`null` 或省略 = 不修改。
- **会话无需预先 `session/new` / `session/resume`**：`sessionId` 未在内存注册表时，服务端按字符串解析 `cwd`+`id` 并经数据库校验会话真实存在后落库。
- 变更单列写入 `Chats.title`（`updated_at` 随之刷新），并向该会话所有已连接客户端广播标准 `session_info_update` 通知（含发起者）。
- 成功返回 `{}`。

### 3.10. `alk.cxykevin.top/session/msgqueue/*`

四个方法均要求 `sessionId` 已由当前连接通过 `session/new` / `session/resume` 绑定，返回当前队列快照 `{ revision, items }`（字段同 §2.8）。

| 方法 | 请求 | 说明 |
|---|---|---|
| `.../msgqueue/list` | `{ sessionId }` | 拉取全量队列 |
| `.../msgqueue/cancel` | `{ sessionId, itemId }` | 取消（删除）一条排队项 |
| `.../msgqueue/update` | `{ sessionId, itemId, text?, args? }` | 修改排队项：`prompt` 项改 `text`；`command` 项改 `args` 并据此重建 `text` |
| `.../msgqueue/clear` | `{ sessionId }` | 清空全部排队项 |

修改/取消都会向所有声明了 `alk.cxykevin.top/msgqueue` 能力的连接广播对应的 `msgqueue_update`（`reason` 为 `updated` / `removed` / `cleared`）。已经出队、正在派发的项不能再修改或取消（返回 `queue item ... not found`）。

### 3.11. `alk.cxykevin.top/session/cron/*`

查询与删除定时任务（`cron` 工具创建、`@cron` 虚拟对象展示的那些）。能力标记 `alk.cxykevin.top/cron` 表示服务端支持本组方法（纯请求-响应，无推送）。

两个方法都要求 `sessionId` 已由当前连接通过 `session/new` / `session/resume` 绑定。默认只返回该校验后的「工作目录 + 会话」下的任务；`cron/list` 传 `all: true` 时返回本机 `cron.sqlite` 中的全部任务（跨会话、跨工作目录，用于前端总览），此时 `sessionId` 仍用于连接绑定鉴权，但不再参与结果过滤。`delete` 只允许删除当前会话自己的任务；跨会话/跨目录的 `id` 一律返回 `cron <id> not found in this session`（不区分"无权限"，避免探测）。

| 方法 | 请求 | 响应 |
|---|---|---|
| `.../cron/list` | `{ sessionId, all? }` | `{ jobs: CronJob[] }` |
| `.../cron/delete` | `{ sessionId, id }` | `{ id }` |

`CronJob`：

- `id` ***number(uint32)***：任务 id，与 `@cron` 行首的数字、`cron` 工具的 `id` 参数一致。
- `sessionId` ***string***：任务所属会话（格式同 §5.1）。`all: true` 总览时用于区分不同会话下的任务。
- `cron` ***string***：标准 5 段 cron 表达式。`@daily` 等预定义简写也是合法输入，但**入库时已展开**，因此这里永远是 5 段写法。
- `prompt` ***string***：到点后投递到会话的提示词，**不含**投递时的 `[cronjob] ` 前缀。
- `runOnce` ***boolean***：`true` = 投递一次后自动删除；`false` = 周期任务（每会话最多 4 条）。
- `workdir` ***string***：任务所属工作目录（绝对路径）。
- `nextRuns` ***string[]***：接下来 4 次（`runOnce` 为 1 次）触发时间，`YYYY-MM-DD HH:MM:SS GMT±H[:MM]` 本地时区，与 `time` 工具同格式；表达式异常时为空数组。

```json
{
  "jobs": [
    {
      "id": 3,
      "sessionId": "sess_7:/path/to/project",
      "cron": "0 9 * * *",
      "prompt": "Summarize yesterday's commits",
      "runOnce": false,
      "workdir": "/path/to/project",
      "nextRuns": ["2026-10-23 09:00:00 GMT+8", "2026-10-24 09:00:00 GMT+8"]
    }
  ]
}
```

语义：

- 默认只列该会话自己的任务，按 `id` 升序；空会话返回 `{ "jobs": [] }`。
- `all: true` 时列出本机全部任务（同样按 `id` 升序，含其它会话与工作目录的任务），每项可用 `sessionId` / `workdir` 定位归属；`sessionId` 仍需是当前连接绑定过的会话。
- `delete` 成功返回 `{ "id": 3 }`；`id` 缺失或为 0 返回 `id must be a positive integer`。
- 删除不打断正在运行的回合。调度器通过数据库变更通知即时重载（跨进程写入由 10s 兜底重读覆盖），此后不再触发该任务。
- 任务列表不主动推送，客户端在进入会话、打开定时任务面板或删除成功后重新调用 `cron/list` 即可。
- 新增/修改任务不在本组方法中：仍由 AI 通过 `cron` 工具完成（避免前端与模型各自维护一套校验规则）。
- `cron` 存储不可用（例如本进程没有启动调度器）时返回 `cron is not available in this process`。

### 3.12. `alk.cxykevin.top/session/goal/*`

读写会话 goal。能力标记 `alk.cxykevin.top/goal` 表示服务端支持本组方法与 §2.9 的推送。

两个方法都要求 `sessionId` 已由当前连接通过 `session/new` / `session/resume` 绑定；允许冷会话（服务端重启后内存注册表为空），但 `sessionId` 中的工作目录必须是规范绝对路径且已存在 `.alkaid0`。

| 方法 | 请求 | 响应 |
|---|---|---|
| `.../session/goal/get` | `{ sessionId }` | `{ goal, updatedAt? }` |
| `.../session/goal/set` | `{ sessionId, goal }` | `{ goal, updatedAt? }` |

- `goal` ***string***：当前 goal；空字符串表示未设置，`set` 传空串即清除。
- `updatedAt` ***string?***：RFC 3339 最后活动时间。
- goal 上限 **1024 个字符**（按 Unicode 码点计），超出返回 `goal is too long: <n> runes (max 1024)`。
- 写入后立即落库并向会话所有连接广播 `alk.cxykevin.top/session/goal`（§2.9）；会话忙碌时也允许，同一回合的下一轮请求立即生效。
- 会话不存在或 `sessionId` 未绑定到当前连接时返回错误（`session not found` / `session ... is not bound to this connection`）。
- 本组方法只改会话元数据，不触发模型回合；AI 侧的等价入口是 `edit` 工具写 `@goal`（仅 goal 为空时允许一次）。
- goal-check 通过（任务完成）后服务端会自动清空 goal，此后 `goal/get` 返回空串；取消/请求失败不会清空。客户端应以 `alk.cxykevin.top/session/goal` 快照为准，不能假设 goal 会跨任务保留。

```jsonc
// 请求
{ "jsonrpc": "2.0", "id": 1, "method": "alk.cxykevin.top/session/goal/set",
  "params": { "sessionId": "sess_7:/path/to/project", "goal": "全部测试通过并提交" } }

// 响应
{ "jsonrpc": "2.0", "id": 1, "result": { "goal": "全部测试通过并提交",
  "updatedAt": "2026-11-05T12:00:00+08:00" } }
```

### 3.13. `alk.cxykevin.top/session/role/*`

读写会话级 role（agent tag）。能力标记 `alk.cxykevin.top/role` 表示服务端支持本组方法、`configOptions` 的 `role` 选项与 `session/new` 的 role 参数。

role 的取值是 `config.Agent.Agents` 或内置代理里的 tag 名（即 `<agent_tags>` 中的 `tag_name`）。非空时该会话的主 agent 改用对应 `AgentConfig`：提示词替换默认主 agent 提示词，模型（`AgentModel > 0` 时）、自动审批/拒绝规则、`DisableSandbox` 等也随 role 生效。优先级为 **活跃子代理 > 会话 role > 默认主 agent**。**Internal 代理不能作为 role**（例如内置的 `goal-check`）。

两个方法都要求 `sessionId` 已由当前连接通过 `session/new` / `session/resume` 绑定；允许冷会话（服务端重启后内存注册表为空），但 `sessionId` 中的工作目录必须是规范绝对路径且已存在 `.alkaid0`。

| 方法 | 请求 | 响应 |
|---|---|---|
| `.../session/role/get` | `{ sessionId }` | `{ role, roles: RoleOption[] }` |
| `.../session/role/set` | `{ sessionId, role }` | `{ role }` |

- `role` ***string***：当前 role tag；空字符串表示未设置（默认主 agent）。`set` 传空串即清除。
- `roles` ***RoleOption[]***：可选 role 列表，已过滤 Internal 代理，按 tag 名升序：`{ name, displayName, description, modelId }`。
- 未知 tag 返回 `role "<tag>" not found`；Internal 代理返回 `role "<tag>" is internal and cannot be used as a session role`。
- `set` 成功后立即落库（`chats.role` 单列更新）。会话在内存中时同步运行时配置并向该会话所有连接广播 `config_option_update`（`configOptions` 的 `currentValue` 随 `role` 与生效模型刷新）；冷会话只落库，下次加载会话时解析生效。广播失败只记日志，不影响写入结果。
- `get` 对冷会话只读取数据库中的 `role`，返回的 `roles` 由当前配置生成。
- `session/new` 支持根级私有参数 `"alk.cxykevin.top/session/role": "<tag>"`，也接受 `params.args` 内同名字段；根级优先，非字符串或空白按未设置处理。**role 在创建会话之前校验**：非法 tag 直接返回错误，不会留下一个空的会话（`cwd` 下不会创建 `.alkaid0`）。
- `session/list` 返回的每个 `SessionInfo` 可带 `role` ***string?***（空 role 省略），客户端列表页可直接展示。
- 会话忙碌时也允许修改，同一回合的下一轮请求立即生效；本组方法不触发模型回合。
- **role 覆盖模型时的改写限制**：若 `role` 的 `AgentModel > 0`，`session/set_config_option`（`configId: "model"`）会返回 `model is overridden by session role "<tag>"; clear the role first`，避免"设置成功但请求仍用 role 模型"的静默不一致。清除 role 后即可正常切换模型。

`RoleOption`：

```json
{
  "name": "reviewer",
  "displayName": "Reviewer",
  "description": "只读审查，不改代码",
  "modelId": 2
}
```

```jsonc
// 请求
{ "jsonrpc": "2.0", "id": 1, "method": "alk.cxykevin.top/session/role/set",
  "params": { "sessionId": "sess_7:/path/to/project", "role": "reviewer" } }

// 响应
{ "jsonrpc": "2.0", "id": 1, "result": { "role": "reviewer" } }
```

### 3.14. 进程级自身状态通知 `alk.cxykevin.top/notification`

报告 **alkaid0 进程自身**（而不是某个会话）的状态，例如 Python 虚拟环境初始化中 / 失败。能力标记 `alk.cxykevin.top/notification`（见 §1.1）。这类状态与具体会话无关，因此既不挂在某个 `sessionId` 下，也不使用 `session/update`。

**核心语义（“没有消息就是好消息”）**：只有「进行中 / 警告 / 失败」这类需要用户关注的状态才会出现在列表中；相关任务恢复正常后由生产者**立即移除**，列表为空即表示一切正常。通知是**进程内内存态**数据，不落库；服务进程重启后由各生产者重新上报。

#### 推送 `alk.cxykevin.top/notification`（服务端 → 客户端）

`initialize` 时显式声明了能力的连接会在以下时机收到推送（JSON-RPC 通知，无 `id`）：

- 任一通知新增 / 状态变化 / 被移除时，向所有声明能力的连接广播**全量快照**；
- `initialize` 返回后立即向该连接补推一次当前快照（空列表也推，客户端据此确认一切正常并清除旧缓存）。

```json
{
  "jsonrpc": "2.0",
  "method": "alk.cxykevin.top/notification",
  "params": {
    "revision": 3,
    "notifications": [
      {
        "api": "python.venv",
        "status": "error",
        "messageId": "python.venv.failed",
        "title": "Python environment",
        "message": "Python environment initialization failed",
        "detail": "pip install failed: connection reset",
        "createdAt": "2026-12-07T21:00:00Z",
        "updatedAt": "2026-12-07T21:00:12Z"
      }
    ]
  }
}
```

- `revision` ***number(uint64)***：每次变更递增，客户端可据此丢弃乱序 / 过期快照。
- `notifications` ***Notification[]***：**全量**列表，按 `api` 升序；空数组表示一切正常。

`Notification`：

| 字段 | 类型 | 说明 |
|---|---|---|
| `api` | ***string*** | 稳定标识，前端按它区分展示（当前内置 `python.venv`、`companion`）。 |
| `status` | ***string*** | `pending`（进行中）/ `warning`（降级）/ `error`（失败）。没有 `success`：成功的语义就是该通知被移除。 |
| `messageId` | ***string*** | 稳定的消息标识（`<api>.<event>`，如 `python.venv.failed`、`companion.auth_required`）。客户端据此查自己的本地化文案；同一 id 的语义不随版本改变。**所有通知必填。** |
| `args` | ***object?*** | 文案插值参数（`string` → `string`），如 `{"hostname": "alk-myhost", "file": "ts_url.txt"}`。客户端本地化时用它替换占位符。 |
| `title` | ***string?*** | 简短标题（**英文**兜底文本）。 |
| `message` | ***string*** | 面向用户的一句话说明（**英文**兜底文本）。 |
| `detail` | ***string?*** | 补充细节（**英文**，如错误原因）。 |
| `createdAt` | ***string*** | 首次出现时间（RFC 3339）。 |
| `updatedAt` | ***string*** | 最近更新时间（RFC 3339）。 |

#### 拉取 `alk.cxykevin.top/notification/list`

请求参数为空对象（或省略）。响应与推送的 `params` 同构（`{ revision, notifications }`）。纯请求-响应，**不要求**连接声明能力；晚建连、未声明能力的客户端可用它主动轮询，行为等价于推送的最后一条快照。

> 当前生产者与消息 id：
>
> | `api` | `messageId` | 含义 |
> |---|---|---|
> | `python.venv` | `python.venv.initializing` / `python.venv.failed` | 服务端启动时立即上报 `pending`（"Initializing the Python virtual environment…"）；初始化成功后**立即移除**（无消息），失败则保留 `error` 并附 `detail`。外部 `pythonenv` 依赖没有进度回调，服务端按固定间隔轮询。 |
> | `companion` | `companion.not_compiled` / `companion.server_key_missing` / `companion.auth_required` / `companion.auth_failed` / `companion.retrying` | 随行（§3.15）的状态：未编入、`Server.Key` 为空、等待登录、认证失败、连接重试中。`companion.auth_required` 的 `args` 含 `loginURL` 与 `file`（登录链接同时写入配置文件同级的 `ts_url.txt`）；`companion.retrying` 的 `args` 含 `backoff`。 |

#### 消息 id 与本地化

- 所有通知的 `title` / `message` / `detail` 一律是**英文兜底文案**；客户端应按 `messageId` 查自己的本地化词条，查不到时直接展示英文原文。
- 词条需要插值时用 `args`（`string` → `string`），例如 `{"hostname": "alk-myhost"}`、`{"backoff": "8s"}`。
- `messageId` 的语义不随版本改变；文案调整请新增 id 或改 `args`，不要改变既有 id 的含义。

### 3.15. 随行状态 `alk.cxykevin.top/companion/status`

查询本机「随行」（cloud/companion）的运行状态。随行会把 ACP HTTP 服务（`/`、`/info`、`/gc`、`/debug/pprof`、`Server.Path`）在应用内 7 层直接监听 tailnet 的 `Server.Port`，客户端可在任意网络下直连（见 README「云 / 随行」）。能力标记 `alk.cxykevin.top/companion`（见 §1.1）。

请求参数为空对象（或省略）。纯请求-响应，不要求会话绑定，也不要求连接声明能力。

```json
{
  "compiled": true,
  "enabled": true,
  "running": true,
  "hostname": "alk-myhost",
  "dnsName": "alk-myhost.tailnet.ts.net",
  "tailnetIPs": ["100.64.0.5"],
  "url": "http://alk-myhost.tailnet.ts.net:7433/acp?key=<key>",
  "loginURL": "",
  "error": ""
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `compiled` | ***boolean*** | 当前二进制是否编入随行（需要 `enable_companion` 编译标签）。 |
| `enabled` | ***boolean*** | 配置 `Cloud.Companion.Enable`。 |
| `running` | ***boolean*** | 节点是否已连上 tailnet 并在监听。 |
| `hostname` | ***string?*** | 节点主机名，默认 `alk-<主机名>`；客户端按 `alk-` 前缀探测随行节点。 |
| `dnsName` | ***string?*** | tailnet DNS 名（需开启 MagicDNS；未开启时为空，地址退化到 `tailnetIPs`）。 |
| `tailnetIPs` | ***string[]?*** | 节点 tailnet 地址（IPv4 在前）。 |
| `url` | ***string?*** | 客户端可直接使用的完整地址（含 `key`）。 |
| `loginURL` | ***string?*** | 需要交互登录时的登录链接；同时写入配置文件同级的 `ts_url.txt`。 |
| `error` | ***string?*** | 最近一次失败原因（认证类失败不重试，其它错误按指数退避无限重试）。 |

> 状态变化通过 `alk.cxykevin.top/notification`（§3.14）上报，`api` 为 `companion`，`messageId` 见 §3.14 的表。

## 4. 字段扩展

### 4.1. [Tool Calls 的 Content 字段](https://agentclientprotocol.com/protocol/v2/tool-calls#content)

`tool_call_update` 的 `content` 为 `ToolCallContent[]` 数组。alkaid0 每个元素为：

- `type="content"` 的标准内容块（`content` 内为 `{ "type": "text", "text": ... }`）。
- `type="alk.cxykevin.top/calling_info"` ***object*** 对工具原始调用参数的对象格式的表示。该字段对于 alkaid0 工具调用 **必然存在**——工具自身没有写展示内容时（无 OnHook 的工具、或因 scope 未启用的 hook），服务端会按同一格式补一份参数推送，因此任何一次工具调用（直播与回放）都能拿到完整参数，协议里不存在单独的 `rawInput`/`rawOutput` 字段。

  - `name` ***string***: 工具原始名称。
  - `messageID` ***number(uint64)***: 工具原始调用消息 ID。
  - `args` ***object***: 工具调用的**完整原始参数**。协议不发 `rawInput`（见 §2.1），参数只从这里与文本块给出。

**参数不省略**：文本块与 `args` 都按模型实际发出的**全部**参数生成，不会因为"面向 AI 的
历史回放会截断参数"（`provider/request/build` 的 `maxReplayArgRunes`，超阈值的历史参数
对 AI 显示为 `...`）而对人省略任何一个参数。

**直播与回放逐字节一致**：服务端在工具调用进入最终状态时，用同一份渲染规范化展示 content
（文本块 = 完整参数的 `Key: value` 行、键排序；`calling_info.args` = 完整参数），
再随消息落库（`messages.tool_calling_content`，按工具调用 ID 索引）；
`session/resume` 按 ID 原样重放，早期数据（该列为空）则用同一个渲染函数从落库参数重建。
`streaming` 预览、最终状态、`cancelled` 与 `session/resume` 回放四条路径产出的 `content`
完全相同，客户端无需区分来源。

> 注：ACP v2 约定实现自定义 type 以 `_` 开头，`alk.cxykevin.top/calling_info` 不含 `_`。因该字段为 alkaid0 自有客户端消费，维持现状（已知合规性问题）。

### 4.2. 配置选项（`configId` / `role` / `thought_level`）

`session/new` / `session/resume` 响应与 `config_option_update` 中的 `configOptions` 遵循 ACP v2：`configId`（非 `id`）、`name`、`description`、`category`、`type`、`currentValue`、`options`。当前提供：

- `model`（category `model`）：模型选择。`currentValue` 是**实际生效**的模型：会话 role 配置了 `AgentModel > 0` 时显示 role 的模型；此时通过 `session/set_config_option` 改模型会报错（见 §3.13）。
- `role`（category `role`）：会话角色（agent tag）。`options` 首项是 `{ "value": "", "name": "Default", "description": "Default main agent" }`（清除 role），其余为可用 tag（已过滤 Internal 代理）；`currentValue` 为空串表示默认主 agent。经 `session/set_config_option`（`configId: "role"`）修改，**允许空 `value`**（清除角色），其余配置项仍要求非空。
- `thought_level`（category `thought_level`）：推理强度，可选值 `unset`/`low`/`medium`/`high`/`max`/`xhigh`，经 `session/set_config_option`（`configId: "thought_level"`，`type: "id"`）修改。

修改 `model` / `role` / `thought_level` 后服务端都会广播 `config_option_update`，`configOptions` 随之刷新（role 改变时模型 `currentValue` 也可能变化）。`role` 的语义、校验与私有 RPC 见 §3.13。

### 4.3. 图片内容（`alk.cxykevin.top/alkaid0/v0.7`）

服务端在 `initialize` 的 `capabilities` 中声明扩展版本能力 `alk.cxykevin.top/alkaid0/v0.7`，表示支持 prompt 里的 image 内容块；图片相关能力不单独声明能力标记（`session.prompt.image` 仍按 ACP v2 基线声明）。

- 请求：`session/prompt` 的 `prompt` 数组可包含 `{"type":"image","mimeType":"image/png","data":"<base64>"}`，或等价的 `{"type":"image","uri":"data:image/png;base64,..."}`；单条 prompt 最多 4 张图片。
- 存储：服务端按模型配置 `VisionMaxImageDimension`（默认 1568）缩放后写入工作区 `.alkaid0/images/{sha256}.{ext}`（内容寻址），模型只收到缩放后的字节；原图不落库、不写 transcript。
- 引用：AI 与客户端只看到 `@image/{id}`（base36 id）。`read` 工具可读取工作区图片文件或 `@image/{id}`，图片以 `image_url` 内容块注入模型上下文；`alk.cxykevin.top/fs/read` 传 `path="@image/{id}"`（需 `sessionId`）返回 `{type:"image", mimeType, data(base64), width, height, size, "alk.cxykevin.top/image_id"}`。
- 广播：`user_message` 的 `content` 在文本块之后追加 image 块（`data` 为缩略图 base64，`alk.cxykevin.top/image_id` 指向原图），客户端可据此显示缩略图并在需要时用 `fs/read` 取原图。
- `file` 工具可用 `src="@image/{id}"` 把图片原样复制到工作区路径（二进制，不做文本转换）。

## 5. ID 生成逻辑

> 本部分说明了 alkaid0 中对应 ACP 各部分 ID 的生成逻辑。

### 5.1. `sessionId`

sessionID 遵从以下格式：

```text
sess_<realSessionID>:<sessionPath>
```

- `realSessionID` ***number(uint64)***: 实际数据库中的 session ID。
- `sessionPath` ***string***: session 对应工作区的路径。

> 服务端只使用 `realSessionID` 进行操作，但会校验 `sessionPath`。

### 5.2 `modelId`

modelId 遵从以下格式：

```text
<realModelID>/<modelConfigID>
```

- `realModelID` ***number(int32)***: 配置文件中指定的 model ID (key)。
- `modelConfigID` ***number(int32)***: 配置文件中指定的用于实际请求 model ID (value 中 `modelID` 字段)。

> 服务端只使用 `realModelID` 进行操作。`modelConfigID` 会被忽略但其必须不为空。如 `1/a` 是合法的（哪怕其实际的模型 ID 为 `echo-flash`）。

### 5.3 `messageId`

- DB 消息（用户/Agent/Thought）：`msg_<dbID>`，`dbID` 为 `Messages` 表自增 ID。直播与 `session/resume` 回放使用同一推导，客户端据此 upsert。
- 斜杠命令消息：命令文本与命令回复默认使用合成 ID `cmd_<chatID>_<seq>`（`seq` 为服务端递增序号），**不入库**——仅在直播中作为独立消息出现，`session/resume` 回放不包含。例外：`/init` 与 `/s` 的命令消息会持久化为真实用户消息，直播与回放均使用 `msg_<dbID>`（`/init` 入库内容为命令字符串本身，`/s` 为展开后的短语原文）。

### 5.4 `terminalId` / run id（统一标识）

终端 ID 与 run id 是**同一个标识**，格式统一为：

```text
@temp/run/<seq>     例如 @temp/run/7
```

- **workspace 指工作目录，不是会话**：序号（base36）在同一工作目录内从 1 递增，换工作目录重新从 1 开始，因此同名 ID 可能出现在不同工作目录。一个工作目录下可以有多个会话，它们共享同一序号空间（同一目录内的 ID 互不相同）。
- 所有终端查询接口都要求带 `sessionId`（`session/terminal/list` / `status` / `stop` / `history` 与 workflow 控制方法均是如此）：服务端由 `sessionId` 得到该会话的工作目录，在该目录内匹配 ID，并校验终端归属该会话——不会跨工作目录命中其它同名终端。
- 服务端**校验前缀**：ID 必须是 `@temp/run/<n>`（序号非空、不含路径分隔符）。前缀不符时查询接口返回 `invalid terminalId "...": expected @temp/run/<n>`；提交侧（`run` 工具显式指定 run id 时）由 `Submit` 直接拒绝。
- 该 ID 同时是终端内容的持久化位置：temp obj 的内部路径为 `run/<seq>`（数据库 `ReferFiles` 的 `ChatID` + `run/<seq>`，对外即 `@temp/run/<seq>`）。终端结束时 `run` 工具把输出写入该路径，因此服务端重启后仍可按该 ID 取回内容（见 §3.1 `terminal/history`）。内容随会话（ChatID）落库，跨会话只共享 ID 空间、不共享内容。
- 出现位置：`terminal_update` 的 `terminalId`、`terminal/list` / `status` / `stop` / `history`、`tool_call_update` 的 `alk.cxykevin.top/run_id` 与 `alk.cxykevin.top/terminal_id`、`run` 工具结果的 `path` / `run_id`、`wait` / `kill` 的 `command` 参数、`shell_stop` 的 `runId` / `terminalId`。
