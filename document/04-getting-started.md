# 快速开始

## 1. 编译

需要 Go 1.25 或更新的版本。先执行这一行：

```bash
go env -w GOPRIVATE=github.com/estonshi
```

**这一步不能省。** GLaDOS 依赖的 potatOS `v0.5.0` 这个版本标签曾经被移动过，而 Go 的公共代理和校验库里缓存的还是旧内容。不设置的话，要么拉到旧代码，要么报 `SECURITY ERROR`。换了机器、上 CI 时也别忘了。

然后编译：

```bash
cd aperture-glados
go build -o ~/bin/glados ./cmd/glados
glados --version
```

## 2. 配置模型

GLaDOS 支持三种模型接口，用 `--api` 选择，默认是 `anthropic.messages`。Key 和地址都从环境变量读取。

**Anthropic Messages**：Anthropic 官方服务，或者兼容这种接口的网关。

```bash
export ANTHROPIC_API_KEY=sk-...
export ANTHROPIC_BASE_URL=https://your-gateway.example.com   # 可选，地址末尾不带 /v1
export ANTHROPIC_MODEL=claude-opus-5-5                       # 可选，默认就是它
```

**OpenAI Chat Completions / Responses**：OpenAI 官方服务，或者兼容这两种接口的网关。

```bash
export OPENAI_API_KEY=sk-...
export OPENAI_BASE_URL=https://api.example.com/v1   # 末尾要带 /v1
export OPENAI_MODEL=gpt-5.6-sol                      # 必填，没有默认值
glados --api openai.chat          # 或者 --api openai.responses
```

几点说明：

- 命令行的 `--model`、`--base-url` 会覆盖环境变量。
- 在模型名后面加上 `[1m]`，就会使用 1M 的上下文窗口，例如 `--model 'claude-opus-5-5[1m]'`。
- 同一个网关上，不同的模型可能要走不同的接口，以网关自己的文档为准。

## 3. 第一次运行

```bash
cd ~/code/my-project
glados
```

- **信任确认**：第一次在某个项目里启动时，GLaDOS 会问你是否信任这个项目。选择不信任就会退出。只有信任过的项目，项目设置里的放行规则和额外目录才会生效，见[项目信任](06-permissions.md#项目信任)。
- **开始对话**：直接输入你想做的事，回车即可。遇到需要确认的操作，终端里会给出几个选项：允许一次、本会话内总是允许、以后都允许、拒绝。
- **常用按键**：`/help` 查看所有斜杠命令，`/exit` 退出，Ctrl-C 打断当前这一轮。

**执行 shell 命令默认是关闭的。** 目前还没有系统级沙箱，需要时请显式打开：

```bash
glados --enable-bash
```

## 4. 无头模式

```bash
glados -p "总结一下 README 讲了什么"
git diff | glados -p "帮我看看这个改动有没有明显的 bug"
glados -p --output-format json "列出所有 TODO" | jq -r .result
```

- **提示词来源**：可以写在参数里，也可以通过管道传入；两者都有时，会拼成「参数、换行、管道内容」。
- **无人审批**：无头模式下没有人能回答确认，需要确认的操作一律拒绝。所以要提前用权限模式和 `--allowedTools` 说清楚放行哪些，见[脚本和 CI](08-best-practices.md#七脚本和-ci)。

## 5. 接着上次的对话

```bash
glados --continue                     # 接着这个目录里最近的一次
glados --resume                       # 从列表里挑一个
glados --resume <会话 id>
glados --resume <id> --fork-session   # 在新会话里接着聊，原来的会话保持不变
```

会话保存在 `~/.config/glados/store/` 下。

## 常用斜杠命令

| 命令 | 作用 |
|---|---|
| `/clear` | 清空上下文，重新开始 |
| `/compact [说明]` | 把对话压缩成摘要，腾出上下文空间；可以附上说明，告诉它要保留什么 |
| `/context` | 查看上下文由哪些部分组成、各占多少 |
| `/usage` | 查看 token 用量和上下文大小 |
| `/rewind [n]` | 撤回最近 n 轮对话（默认 1 轮）；只撤回对话，不会还原已经改过的文件 |
| `/fork [n]` | 把当前对话复制到一个新会话，可以去掉最后 n 轮 |
| `/mcp [login <服务名>]` | 查看 MCP 服务状态，或者登录某个服务 |
| `/help`、`/exit` | 列出所有命令、退出 |

你自定义的命令、技能，以及插件带来的命令也会出现在 `/help` 里，见[扩展](07-extensions.md)。
