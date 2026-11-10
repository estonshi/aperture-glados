# 模块说明

按[架构](02-architecture.md)里的分层，从外往里介绍每个包。

## 宿主层

### `cmd/glados`

程序入口。

- `args.go`：解析命令行参数。`-p` 是一个开关，提示词放在最后，或者从标准输入读；`--allowedTools` 这类参数可以重复写，也可以一次跟多个值。
- `main.go`：按子命令分发到终端界面、无头模式、`serve`、`version`。
- `mcp.go`、`manage.go`：管理命令。`glados mcp` 的 list、get、add、add-json、remove、login、logout，以及 `glados plugin`（含市场和安装）、`glados agents`、`glados skills`。这些命令只读写配置，不调模型。

### `internal/cli`

终端前端。

- `repl.go`：对话循环。负责处理输入、斜杠命令的 Tab 补全、Shift-Tab 切换权限模式、Ctrl-C 打断和审批提问，还管着提示符：忙的时候提示符前面显示在做什么、用了多久。第一次进入某个项目时，会问你是否信任它；项目里配了 MCP 服务时，会逐个问你要不要启用。
- `cli.go`：`-p` 无头模式。文本输出只打印最后一条回复，JSON 输出是一个结构化的 `result` 对象。
- `render.go`：终端渲染。把流式片段拼成完整内容，清掉被撤回的半段文字；工具调用和结果各显示成一行摘要，Edit 显示改动，TodoWrite 显示成清单。
- `markdown.go`：逐行渲染回复里的 Markdown。标题、粗体、行内代码、列表、引用照格式显示，代码块原样输出，表格收齐后对齐画出。
- `diff.go`：行级 diff，审批 Edit、Write 时和 Edit 的结果里用。

### `internal/protocol/glados`

`glados serve --stdio` 使用的协议，详见 [serve 协议](09-serve-protocol.md)。

- `server.go`：握手和打开会话，包括新建、恢复、分叉，以及把 `session/open` 的参数覆盖到配置上。
- `control.go`：会话中的各种方法，比如切换模式、换模型、回退、旁路提问、查询后台任务输出、获取会话信息。
- `events.go`：pump，把内核事件翻译成协议事件。工具卡片的类别和标题、用量、上下文占用、后台任务、撤回、`/usage` 补充的数字都在这里算出来。
- `cards.go`：把 `/context`、`/usage` 的结果整理成卡片数据。
- `asker.go`：审批。发出 `permission_request` 事件，然后等宿主回答。
- `uuids.go`：宿主给每条消息分配的 id 和内核内部 id 的对照表，回退和分叉都靠它定位。

### `internal/market`

插件市场和安装，给 `glados plugin marketplace`、`install`、`uninstall`、`update` 用。

- `market.go`：市场的添加、列表、更新、删除，登记在 `known_marketplaces.json`。
- `catalog.go`：读市场里的 `marketplace.json`，把每个插件的来源翻译成安装步骤，列出能装的插件。
- `directory.go`：Anthropic 在线插件目录：分页拉取、给每个插件起安装用的短名、本地缓存。
- `install.go`：装、卸、更新插件，维护 `installed_plugins.json` 和 settings 里的开关，清理没人用的缓存。
- `git.go`：调本机 `git` 拉取指定提交，复制插件目录。

写出来的目录和文件就是插件加载时读的那些，加载那边不需要知道插件是怎么装进来的。

### `internal/stdio`

按行读写 JSON-RPC 2.0 消息，处理请求、响应、通知，以及需要较长时间、异步返回结果的方法。

## 适配层

### `internal/potat`

宿主层接触内核的唯一入口。

- `agent.go`：用 `New(cfg, asker)` 装配 agent，再把会话包装成宿主好用的样子：新建、恢复、分叉、发送、打断、回退、旁路、MCP 登录和状态等。
- `events.go`：把 potatOS 的事件展平成 GLaDOS 自己的事件类型，宿主层不需要了解 potatOS 的事件结构。
- `approval.go`：审批问答的中性结构，以及 `Asker` 接口。
- `blocks.go`、`types.go`：内容块、回合结果等中性类型。
- `version.go`：读取实际链接的 potatOS 版本和规范版本。

## 内核层

### `internal/core`

按配置装配一个可用的 potatOS agent。

- `builder.go`、`model.go`：创建 agent；按 `--api` 创建对应的模型接入；处理 1M 上下文窗口和思考强度。
- `prompt.go`：系统提示词，以及旁路提问、会话标题、下一句预测用的提示词。
- `instructions.go`：查找并注入项目说明文件，处理 `@` 引用和 `rules/` 目录。
- `memstore.go`：长期记忆，分全局和项目两级。
- `skills.go`、`skillshell.go`：加载技能；处理技能正文里嵌入的 `` !`命令` ``，这些命令同样受 `allowed-tools` 和权限规则约束。
- `agents.go`：子 agent，包括内置的 general-purpose、Explore、Plan 和你自定义的；模型分档也在这里处理。
- `commands.go`：自定义斜杠命令（`commands/*.md`）。
- `plugins.go`：插件，加载其中的命令、技能、子 agent、hooks、MCP 和 `bin/` 目录。
- `mcp.go`、`mcpauth.go`：MCP 服务的装配、状态和 OAuth 登录。
- `permissions.go`：把配置里的模式和规则组装成审批者、模式管理和全局规则，并挂上 hooks。
- `manage.go`：管理命令用的列表和增删。不建 agent、不连 MCP，列表的算法和会话里一样。
- `sessions.go`、`control.go`、`extras.go`：会话的恢复、分叉、回退，旁路提问，标题生成和下一句预测。

### `internal/perm`

权限，详见[权限与安全](06-permissions.md)。

- `rules.go`、`bash.go`、`bashfiles.go`：解析规则。复合 shell 命令会拆成一条条子命令分别判断；文件类规则也会作用到 shell 命令中提到的文件上。
- `mode.go`：五种权限模式各自对应的规则。
- `danger.go`：`rules` 模式下的危险判断，直接删除文件的命令一律拦下。
- `askrules.go`：确保配置里写明「要问」的规则优先于任何放行。
- `broker.go`：审批者，处理 hook 放行、「总是允许」、超时和旁路会话。
- `hooks.go`：执行 hooks。
- `settings.go`、`managed.go`、`store.go`：读取分层的 settings 和公司策略，保存「总是允许」。
- `mcp.go`：公司策略对 MCP 服务的允许和禁止名单。

### `internal/tools`

各类工具的实现。

| 包 | 工具 | 要点 |
|---|---|---|
| `fs` | Read、Write、Edit | 用 `os.Root` 把读写限制在工作目录和 `--add-dir` 内；改文件前先存快照，回退时能把文件退回去；要求先读后改，读过之后文件被别人改了会提醒重读；累计记录增删行数 |
| `search` | Glob、Grep | 跳过 `.gitignore` 里的文件，以及被读取拦截规则挡住的文件 |
| `shell` | Bash、BashOutput、KillShell | 每个会话一个长驻的 shell，`cd` 和导出的环境变量在多次调用之间保持；命令可以放到后台运行；仅支持 Unix |
| `web` | WebFetch、WebSearch | WebFetch 不会跟随跳转到别的主机，网页转成 Markdown 后交给小模型按要求作答；WebSearch 使用模型接口自带的联网搜索 |
| `plan` | TodoWrite、AskUserQuestion、ExitPlanMode | 待办清单、向用户提问、提交方案 |
| `compat` | — | 工具名和参数在模型与内核之间的映射 |

## 共享

### `internal/config`

纯数据的配置，不依赖 potatOS。

- `config.go`：把命令行参数和环境变量加载成 `Config`，包括模型、接口、地址、Key、配置目录、模型分档和公司策略的位置。
- `sources.go`：各类配置文件从哪里读、按什么优先级合并，以及项目信任。
- `mcp.go`：解析 MCP 配置，展开 `${VAR}` 变量，规整服务名。
- `plugins.go`：读取插件安装清单。

## 测试用

### `internal/fakemodel`

一个假的 Anthropic Messages 接口，按顺序回放预先写好的回复。它能回文字、工具调用、思考过程和错误，还能让回复流到一半就断开。终端和协议的端到端测试都用它，不需要连真实模型。
