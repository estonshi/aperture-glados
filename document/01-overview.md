# 项目概览

## GLaDOS 是什么

GLaDOS 是一个编码 agent。你在项目目录里用自然语言交代一件事，比如「修好这个失败的测试」「给这个接口加上分页」，它会自己去读代码、找线索、改文件、跑命令验证，直到把事情做完，再告诉你它做了什么。

它有两种用法：

- **在终端里用**：运行 `glados` 进入对话界面；或者用 `glados -p "…"` 问一句、拿到答案就退出，很适合写进脚本和 CI。
- **嵌进你的应用**：运行 `glados serve --stdio`，它就变成一个通过标准输入输出通信的 agent 引擎。界面、会话列表、模型配置由你的应用负责，GLaDOS 专心干活。aperture-desktop 就是这么做的，见[接入案例](10-case-aperture-desktop.md)。

## 它是怎么搭起来的

GLaDOS 的 agent 内核是 [potatOS](https://github.com/estonshi/aperture-potatos)（`v0.5.0`）。和模型来回对话的循环、上下文压缩、会话存储、事件流、审批、子 agent、技能、MCP 客户端，都由 potatOS 提供。

在内核之外，GLaDOS 补齐了一个编码 agent 需要的全部外围能力：

- 一整套文件、搜索、命令、网页工具；
- 细粒度的权限体系；
- 项目说明和长期记忆；
- 丰富的扩展方式；
- 终端界面和嵌入用的协议。

它使用业界通行的配置格式（`settings.json`、`mcp.json`、`SKILL.md`、agent 文件、hooks）。如果你已经在用 Claude Code，现有的配置大多可以直接拿来用，见[兼容 Claude Code 的配置](05-configuration.md#兼容-claude-code-的配置)。

## 能力一览

| 能力 | 说明 |
|---|---|
| 模型接口 | Anthropic Messages、OpenAI Chat Completions、OpenAI Responses 三种接口协议，任何提供这些协议的模型服务或网关都能接，例如 LiteLLM、OpenRouter、DeepSeek、OpenCode |
| 工具 | 读写和编辑文件（Read、Write、Edit）、按名字和内容搜索（Glob、Grep）、执行 shell 命令（Bash，需手动开启）、抓取网页和联网搜索（WebFetch、WebSearch）、待办清单、向你提问、派子 agent、加载技能、长期记忆、历史检索、后台任务，以及各种 MCP 工具 |
| 权限 | 五种模式（`default`、`acceptEdits`、`plan`、`bypassPermissions`、`rules`）；allow / ask / deny 三类规则；项目信任；公司策略；hooks |
| 项目上下文 | `GLADOS.md` 或 `AGENTS.md` 里的项目说明、`rules/` 目录、长期记忆 |
| 扩展 | 技能（skills）、自定义子 agent、自定义斜杠命令、插件、MCP 服务（支持 stdio 和 Streamable HTTP，支持 OAuth 登录） |
| 会话 | 自动保存，随时恢复、分叉、回退、压缩，还能在不打断主线的情况下顺便问一句 |
| 模型分档 | 给子任务配置大小不同的模型，模型按活的难度在 mini / standard / grand / titan 四档里挑 |

## 目前的限制

- **Windows**：可以编译，但暂时不能执行 shell 命令。
- **shell 命令没有系统级沙箱**：目前靠审批、拦截规则和公司策略把关，所以默认关闭，需要时用 `--enable-bash` 打开。
- **联网搜索**依赖模型接口自带的搜索能力。网关没有放开时搜不到，GLaDOS 会把这种情况如实告诉模型。
- **还没做的**：自定义系统提示词的命令行参数，以及流式 JSON 输出。
- **花费**：`/usage` 统计 token、耗时和改动行数，但不估算花费，因为 GLaDOS 不知道各家模型的价格。

## 接下来读什么

- **第一次用**：[快速开始](04-getting-started.md) → [最佳实践](08-best-practices.md)
- **想了解它怎么工作**：[架构](02-architecture.md) → [模块说明](03-modules.md)
- **想嵌进自己的应用**：[serve 协议](09-serve-protocol.md) → [接入案例](10-case-aperture-desktop.md)
