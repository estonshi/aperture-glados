# 嵌入你的应用：serve 协议

`glados serve --stdio` 把 GLaDOS 变成你应用里的 agent 引擎：你的应用负责界面、会话列表和模型配置，GLaDOS 负责把活干完。双方通过标准输入输出交换 JSON-RPC 2.0 消息。这一篇是协议说明；一个完整的真实接入过程，可以看[接入案例](10-case-aperture-desktop.md)。

## 启动

```bash
GLADOS_API_KEY=... glados serve --stdio --enable-bash --config-dir ~/.config/glados
```

- **一个进程对应一个会话。** 需要几个会话就启动几个进程，彼此独立，一个出问题不会连累别的。
- **Key 通过环境变量 `GLADOS_API_KEY` 传入**，不分接口。不要放在命令行参数里，否则本机其他用户用 `ps` 就能看到。
- **启动前清理环境变量。** 把从父进程继承来的 `GLADOS_*` 变量清掉，否则 GLaDOS 会把它们当成配置读进去，和你在 `session/open` 里传的打架。
- **stdout 只用来传协议消息**，每行一条 JSON-RPC 消息；日志和警告都写在 stderr。建议把 stderr 的最后几十行留着，进程意外退出时，可以拿来给用户报错。
- 需要同时遵守公司下发给 Claude Code 的策略时，加上 `--claude-code-policy`，见[兼容 Claude Code 的配置](05-configuration.md#兼容-claude-code-的配置)。

## 握手

```jsonc
// 宿主 → GLaDOS
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"client":{"name":"my-app"},
  "options":{"promptSuggestions":true,"messageRead":true,"rawEvents":false}}}
// GLaDOS → 宿主
{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"glados":"…","potatos":"v0.5.0","spec":"0.5",
  "capabilities":{"rewind":true,"toBackground":true,"stopTasks":true,"interject":true}}}
```

接着用 `session/open` 打开会话：

```jsonc
{"jsonrpc":"2.0","id":2,"method":"session/open","params":{
  "cwd":"/path/to/project","configDir":"/Users/me/.config/glados",
  "provider":{"api":"anthropic.messages","baseUrl":"https://gateway.example.com","model":"your-model","effort":"high"},
  "aliasModels":{"haiku":"small-model","opus":"large-model"},
  "permissionMode":"default","allowRules":["Bash(npm test:*)"],
  "mcpServers":[], "pluginPaths":[], "subagents":[]
}}
// ← {"jsonrpc":"2.0","id":2,"result":{"sessionId":"ses_…"}}
```

| 参数 | 说明 |
|---|---|
| `cwd`、`extraDirs`、`configDir` | 工作目录、额外可用的目录、配置目录 |
| `provider` | 模型设置：`api`（三选一；不传时用 `--api` 的值，都没有就是 `anthropic.messages`）、`baseUrl`、`model`（加 `[1m]` 使用 1M 窗口）、`effort`、`contextWindow` |
| `aliasModels` | 模型分档，键是 `haiku` / `sonnet` / `opus` / `fable`，作用和 `GLADOS_MODEL_MINI` 等分档环境变量相同（`haiku` 对应 mini，`sonnet` 对应 standard，`opus` 对应 grand，`fable` 对应 titan） |
| `permissionMode`、`allowRules` | 权限模式，以及额外的放行规则 |
| `agent` | 整个会话用哪个子 agent 来跑：它的提示词、工具限制和模型，见[把子 agent 设成主 agent](07-extensions.md#自定义子-agent)。不传就用 settings 的 `agent`；名字不存在时返回错误 `-32602` |
| `systemPrompt` | 替换提示词里的「身份」部分（默认是「GLaDOS，在用户仓库里工作的编码 agent」），其余提示词保持不变 |
| `mcpServers`、`pluginPaths`、`subagents` | 宿主自带的 MCP 服务、插件目录和子 agent，叠加在配置文件之上 |
| `promptSuggestions` | 每轮结束后要不要预测用户的下一句话 |
| `resume: {sessionId, at?}` | 恢复一个会话；`at` 写成 `{before: 消息 id}` 或 `{upTo: 消息 id}`，恢复后把对话截断到那里。没传 `agent` 时用这个会话自己记下的主 agent |
| `fork: {sessionId, before?, upTo?}` | 从某个会话分叉出一个新会话，分叉出来的会话照旧用它记下的主 agent |

## 方法

| 方法 | 作用 |
|---|---|
| `session/send` | 参数 `{messageId, text, images?, interrupt?}`，发送一条消息。`messageId` 由你生成，回退、分叉、已读状态都按它来对应；`interrupt: true` 表示先打断当前这一轮再发送 |
| `session/respondPermission` | 参数 `{requestId, outcome}`，回答审批请求。`outcome` 是 `{outcome: "selected"\|"cancelled", optionId?, answers?, updatedInput?}`：`answers` 是提问的回答（问题原文 → 选中项），`updatedInput` 是修正后的调用参数，两者会合在一起交给工具 |
| `session/cancel` | 停止当前这一轮 |
| `session/setPermissionMode` | 切换权限模式；被公司策略禁止时返回错误 `-32001` |
| `session/setConfig` | 参数 `{kind: "model" \| "effort" \| "window", value}`。换模型和思考强度从下一轮生效，换窗口从下一次模型调用生效 |
| `session/contextUsage` | 返回 `{used, max, autoCompactAt}` |
| `session/info` | 返回上下文构成、MCP 状态、技能列表（另外还会给出 `plugins`、`agents`，指定了主 agent 时还有 `agent`） |
| `session/mcpReconnect` | 参数 `{serverName}`，让一个 MCP 服务立刻重连。只是发起重连、不等结果，连没连上用 `session/info` 查。服务不存在、被策略禁止、项目里没放行、已停用、需要登录时返回错误 `-32602` |
| `session/mcpToggle` | 参数 `{serverName, enabled}`，启用或停用一个 MCP 服务，按项目记住，下次启动照旧。停用会撤掉它的工具和命令，随后推送新的 `commands` 事件。拒绝的情形同上 |
| `session/rewind` | 参数 `{at: {before}, dryRun, files}`。回退对话，也可以同时把改过的文件还原；`dryRun` 可以先看看会动到哪些文件 |
| `session/toBackground`、`session/stopTask`、`session/taskOutput` | 把正在执行的工具调用转到后台、停止后台任务、获取后台任务的输出 |
| `session/sideQuestion`、`session/cancelSideQuestion` | 旁路提问：带着当前上下文问一句，答案不进入主对话；传入 `live` 编号时，会把过程中的工具卡片推送过来 |
| `session/close` | 关闭会话，随后进程退出 |

斜杠命令（`/compact`、`/usage`、插件命令等）就用 `session/send` 当普通文本发送，GLaDOS 会自己识别。

## 事件

GLaDOS 通过 `event` 通知推送事件，`params` 就是一个事件对象：

```jsonc
{"jsonrpc":"2.0","method":"event","params":{"type":"text_delta","text":"我先看一下"}}
{"jsonrpc":"2.0","method":"event","params":{"type":"tool_call","id":"toolu_1","name":"Read","kind":"read","title":"Read: a.txt","input":{"file_path":"a.txt"},"status":"in_progress"}}
{"jsonrpc":"2.0","method":"event","params":{"type":"permission_request","requestId":"…","toolCallId":"toolu_2","toolName":"Edit","title":"Edit: a.txt","options":[…]}}
{"jsonrpc":"2.0","method":"event","params":{"type":"done","stopReason":"end_turn"}}
```

**常见的事件，按用途分组：**

- 会话和消息：`session`、`user_anchor`、`message_read`
- 文字输出：`text_delta`、`thinking`、`text_retract`
- 工具和待办：`tool_call`、`tool_result`、`plan`
- 审批：`permission_request`、`permission_resolved`、`allow_rules`
- 用量和任务：`usage`、`context`、`tasks`、`task_done`、`auto_turn`
- 其他：`card`（`/context`、`/usage` 的结果）、`title`、`suggestion`、`commands`、`config_options`、`capabilities`、`status`、`error`、`done`

**几个需要特别处理的：**

- **`text_retract`**：模型输出到一半出错、需要重试时，GLaDOS 会撤回已经发出去的那半段文字（`thinking: true` 表示撤回的是思考过程）。你需要从末尾把这段删掉，否则界面上会多出半截话。
- **GLaDOS 的扩展事件**，宿主不认识的可以直接忽略：
  - `side_event`：带 `live` 编号的旁路提问里产生的工具卡片，结构是 `{rid, event}`；
  - `notice`：结构化通知，比如公司公告；
  - `anomaly`：模型的输出疑似在重复。
- **审批**：收到 `permission_request` 后，把它挂到 `toolCallId` 对应的工具卡片上去问用户，再调用 `session/respondPermission` 回答。5 分钟内没有回答，按拒绝处理；时长由 `GLADOS_APPROVAL_TIMEOUT_MS` 决定，`0` 表示一直等。被拒绝、取消的调用随后会收到一条 `tool_result`（`status: "failed"`，内容是「已拒绝」或「已取消，未执行」），工具卡不会停在执行中；用户取消提问或审批时，这一轮的 `done` 里 `stopReason` 是 `cancelled`，不会报「被 hook 拦下」。
- **原生事件**：`initialize` 时开启了 `rawEvents`，还会额外收到 `potatos/event` 通知，内容是内核的原生事件，供调试使用。

## 错误码

除了 JSON-RPC 的标准错误码，还有这几个：

| 错误码 | 含义 |
|---|---|
| `-32001` | 被公司策略拒绝，比如尝试切换到 `bypassPermissions` |
| `-32002` | 这个会话做不到，比如要回退到上一次压缩之前 |
| `-32003` | 会话还没打开，或者已经关闭 |

## 给宿主的建议

- **把事件原样保存下来**，重新打开时按顺序回放，就能还原界面。`text_retract` 也要保存，这样回放的结果才会一致。
- **流式文字攒一攒再存。** `text_delta` 非常碎，可以在事件类型切换时，或者每隔几秒，合并成一条再写入存储，不然一轮对话可能就有几千条记录。
- **一轮结束时，给工具卡片收尾。** 收到 `done` 之后，还没到终态的卡片不会再收到任何事件，需要你自己把它们标成完成或者取消。
- **审批请求一定要回答。** 即使用户关掉了界面或者切去了别处，也要在会话结束前回一个取消，否则那一轮会一直等到超时。
- **用测试守住约定。** GLaDOS 用接入方的类型定义生成 JSON Schema，来校验事件和返回值。你在自己的应用里扩展了类型，记得照[开发指南](11-development.md#契约测试和黄金文件)重新生成一遍。
