# GLaDOS

GLaDOS 是一个用 Go 写成的编码 agent。把它放进你的项目目录，用平常说话的方式交代任务，它就会自己去读代码、改文件、跑测试、查资料，直到把事情做完。整个过程中，每一步做了什么都看得见；每一个可能有风险的动作，都由你来决定放不放行。

你可以在终端里直接和它对话，也可以把它当成引擎，嵌进自己的桌面应用、IDE 插件或内部平台。

## 为什么用它

- **一个二进制，开箱即用**。不依赖运行时，编译出来拷到哪台机器上都能跑。
- **模型随你选**。支持 Anthropic Messages、OpenAI Chat Completions、OpenAI Responses 三种接口，官方服务和各类兼容网关都能接。还可以给子任务配置更小、更便宜的模型。
- **权限收放自如**。五种权限模式，从「只看不动」到「放手去做」，配合细到单条命令、单个文件的放行和拦截规则；团队和公司层面的策略也能统一下发。
- **越用越顺手**。项目说明、长期记忆、技能（skills）、自定义子 agent、斜杠命令、插件、MCP 外部工具，都可以沉淀下来，跟着项目走、和团队共享。
- **好嵌入**。`glados serve --stdio` 提供一套简洁的 JSON-RPC 协议：界面和会话管理交给你的应用，干活交给 GLaDOS。

## 五分钟上手

```bash
# 编译并安装到 ~/bin（需要 Go 1.25+）
make install

# 配好模型
export GLADOS_API_KEY=sk-...
export GLADOS_BASE_URL=https://your-gateway.example.com   # 走网关时填；直连官方服务可以不设
export GLADOS_MODEL=claude-opus-5-5                       # Anthropic 接口可省略，默认就是它

# 进入项目，开始对话
cd ~/code/my-project
glados
```

几种常见的用法：

```bash
glados -p "总结一下这个项目的结构"                   # 问一句、拿到答案就退出，适合脚本
glados --enable-bash --permission-mode acceptEdits   # 允许它跑命令，改文件不再逐个确认
glados --continue                                    # 接着这个目录里上一次的对话
```

模型接口默认是 Anthropic Messages。要用 OpenAI 接口，变量还是这三个，加上 `--api openai.chat` 或 `--api openai.responses` 就行；注意这时 `GLADOS_BASE_URL` 末尾要带 `/v1`，而且必须设 `GLADOS_MODEL`。更多细节见 [快速开始](document/04-getting-started.md)。

## 它能做什么

| | |
|---|---|
| **动手干活** | 读写和编辑文件、按名字或内容搜索代码、执行 shell 命令（需手动开启）、抓取网页、联网搜索、拆分待办、向你提问，以及把任务派给子 agent 并行去做 |
| **掌握分寸** | `default`、`acceptEdits`、`plan`、`bypassPermissions`、`rules` 五种模式；allow / ask / deny 三类规则，拦截永远优先；项目信任；公司策略；hooks |
| **了解项目** | 自动读取 `GLADOS.md` 或 `AGENTS.md` 里的项目说明，记住你的偏好和长期事实 |
| **持续扩展** | skills、自定义子 agent、斜杠命令、插件、MCP 外部工具（支持 OAuth 登录） |
| **管理对话** | 随时恢复、分叉、回退、压缩上下文，或者在不打断主线的情况下顺便问一句 |

## 文档

完整的使用和开发文档都在 [`document/`](document/README.md) 目录下，推荐这样读：

- **第一次使用**：[项目概览](document/01-overview.md) → [快速开始](document/04-getting-started.md) → [最佳实践](document/08-best-practices.md)
- **深入配置**：[配置](document/05-configuration.md)、[权限与安全](document/06-permissions.md)、[扩展](document/07-extensions.md)
- **嵌入自己的应用**：[serve 协议](document/09-serve-protocol.md)，以及一个真实案例：[用 GLaDOS 做桌面端 harness](document/10-case-aperture-desktop.md)
- **参与开发**：[架构](document/02-architecture.md)、[模块说明](document/03-modules.md)、[开发指南](document/11-development.md)

其中 [最佳实践](document/08-best-practices.md) 最值得一读。它按场景讲了怎么选模型、写项目说明、配权限、管理上下文、沉淀扩展，以及怎么在脚本、CI 和团队里用好 GLaDOS。

## 目前的限制

- Windows 上可以编译，但暂时不能执行 shell 命令。
- shell 命令还没有系统级沙箱，所以默认关闭，需要时用 `--enable-bash` 打开。
- `/usage` 会统计 token、耗时和改动行数，但不估算花费。
