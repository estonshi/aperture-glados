# 配置

GLaDOS 的配置分两级：**用户级**跟着你走，对所有项目生效；**项目级**跟着仓库走，可以提交进去和团队共享。

## 用户级：配置目录

配置目录默认是 `~/.config/glados`，可以用 `--config-dir` 参数或 `GLADOS_CONFIG_DIR` 环境变量换成别的位置。

| 路径 | 内容 |
|---|---|
| `settings.json` | 权限规则、hooks、环境变量、启用哪些插件等 |
| `mcp.json` | 你自己常用的 MCP 服务 |
| `GLADOS.md` | 个人说明，每个项目都会带上 |
| `rules/` | 更多说明文件，按目录递归读取 |
| `skills/<名字>/SKILL.md` | 个人技能 |
| `agents/*.md` | 自定义子 agent |
| `commands/*.md` | 自定义斜杠命令 |
| `plugins/` | 已安装的插件（`installed_plugins.json`）和插件数据 |
| `memory/` | 全局长期记忆 |
| `store/` | 会话记录（自动管理） |
| `mcp-credentials.json` | MCP 服务的登录凭据，权限 0600（自动管理） |
| `trusted-projects.json` | 信任过的项目（自动管理） |

## 项目级：`.glados/` 目录

| 路径 | 内容 | 是否提交 |
|---|---|---|
| `.glados/settings.json` | 团队共享的项目设置 | 提交 |
| `.glados/settings.local.json` | 你个人的项目设置；审批时选「以后都允许」会写到这里；从仓库根目录读取 | 不提交 |
| `.glados/mcp.json` | 项目要用的 MCP 服务 | 提交 |
| `.glados/skills/`、`agents/`、`commands/`、`rules/` | 项目的技能、子 agent、命令和说明 | 提交 |
| `.glados/memory/` | 项目的长期记忆，放在仓库根目录下 | 按团队习惯 |
| `GLADOS.md` 或 `AGENTS.md` | 项目说明 | 提交 |

## settings.json

一份常见的配置大概长这样：

```json
{
  "permissions": {
    "allow": ["Bash(npm test:*)", "Bash(git status)", "WebFetch(domain:docs.python.org)"],
    "ask": ["Read(./.env)", "Bash(git push *)"],
    "deny": ["Read(./secrets/**)", "Bash(curl * | bash)"],
    "defaultMode": "acceptEdits",
    "additionalDirectories": ["../shared-lib"]
  },
  "env": { "NODE_ENV": "development" },
  "hooks": {
    "PostToolUse": [{ "matcher": "Edit|Write", "hooks": [{ "type": "command", "command": "npx prettier --write \"$CLAUDE_PROJECT_DIR\"" }] }]
  },
  "enabledPlugins": { "my-plugin@my-marketplace": true },
  "disableSkillShellExecution": false
}
```

- 规则的写法见[规则怎么写](06-permissions.md#规则怎么写)，hooks 的说明见[扩展](07-extensions.md#hooks)。
- 出于安全考虑，项目级设置里的 `defaultMode: "bypassPermissions"` 不会生效，免得一个仓库替你打开「全部放行」。
- `"agent"` 指定整个会话用哪个子 agent 来跑（提示词、工具限制和模型都按它），见[把子 agent 设成主 agent](07-extensions.md#自定义子-agent)。命令行 `--agent <名字>` 优先于它；恢复会话时不看它，只认会话自己记下的 agent。

### 图片大小

可以给进模型的图片设一个「最长边」的像素上限（宽和高里大的那个，比如 Claude 要的 3000 px），超了怎么办自己选。**不写 `images` 就是不限制**（`Read` 工具照旧在 5 MiB 处拒绝，那是模型 API 的单张上限）：

```json
{
  "images": {
    "maxSide": 3000,
    "onExceed": "compress"
  }
}
```

| 字段 | 说明 |
|---|---|
| `maxSide` | 单张图片最长边的像素上限；`3000` 表示宽和高都不能超过 3000 px，4000×3000 的图会缩成 3000×2250 |
| `onExceed` | 超了怎么办：`compress` 等比缩小到上限以内，`split` 切成若干块、每块的最长边都在上限以内（6000×1000 的长图横着切两半，不是整张缩掉），`error` 直接报错、这张图不进上下文。不写等于 `error` |

- 对话里发进来的图、旁路提问带的图、`Read` 读的本地图片、MCP 工具返回的图片、MCP prompt（`/mcp__server__prompt`）带回的图片，都按这一条处理；工具结果在落盘之前就改好，历史里存的也是改过的图。
- 配了之后 `Read` 不再按 5 MiB 先拒绝文件，而是读进来交给这套处理（仍留一个 64 MiB 的解码保险丝）。
- 模型 API 对单张图片还有 5 MiB 的字节上限，所以**只超字节、没超最长边**的图也按同一动作处理，否则这张图落盘以后每次请求都会被拒。
- 压缩后有透明通道的图存成 PNG，没有的存成 JPEG；缩完如果还超过 5 MiB，会继续缩。
- 量不出尺寸的图（比如自己写的图片格式）原样放行。WebP 读得出宽高，但标准库改不了，所以配了 `compress` / `split` 对它只能按 `error` 处理。
- 这一项整条采用优先级最高的那一份，不和别的来源拼字段；公司策略里的 `images` 压过用户和项目的。
- Claude Code 的 `settings.json` 里有同名的 `images` 也不认（兼容模式下也一样），两边不会打架。
- 写错了怎么办：公司策略里的 `images` 读不懂就**不启动**（和别的托管设置一样，不能当它没写）；glados 自己的 `settings.json` 里写错会打一条警告并忽略这一项，同一份文件里别的设置照旧生效。

## 环境变量

| 变量 | 作用 |
|---|---|
| `GLADOS_API_KEY` | 模型服务的 Key |
| `GLADOS_BASE_URL` | 模型服务的地址，必填。Anthropic Messages 协议末尾不带 `/v1`，OpenAI 两种协议末尾带 `/v1` |
| `GLADOS_MODEL` | 模型名，必填 |
| `GLADOS_MODEL_MINI` / `_STANDARD` / `_GRAND` / `_TITAN` | 模型分档，见下文 |
| `GLADOS_CONFIG_DIR` | 配置目录 |
| `CLAUDE_CONFIG_DIR` | 兼容模式下 Claude Code 配置的位置（默认 `~/.claude`） |
| `GLADOS_APPROVAL_TIMEOUT_MS` | 审批和提问等人回答的时长，单位毫秒，不设为 5 分钟，`0` 表示一直等；也可以写在 settings 的 `env` 里 |

接口类型不由环境变量决定，用 `--api` 选择，默认 `anthropic.messages`。命令行的 `--model`、`--base-url` 会覆盖对应的环境变量。

## 项目说明文件

项目说明是写给 GLaDOS 看的「项目须知」，每次对话都会带上。

- **查找范围**：从工作目录开始，一层层往上找，直到根目录的下一层；用户级配置目录也算一层。
- **每层只取一个文件**，优先级是 `GLADOS.md` > `AGENTS.md` > `CLAUDE.md`。`CLAUDE.md` 只在兼容模式下才会读。`CLAUDE.local.md` 会跟着同一层的 `CLAUDE.md` 一起读。
- **引用别的文件**：说明文件里可以用 `@路径` 引用别的文件，最多嵌套 4 层。相对路径按引用它的那个文件来算，代码块里的 `@` 不算。项目说明引用工作目录以外的文件时，要先信任这个项目才会展开。
- **`rules/` 目录**里的文件也会被读进来，按目录递归读取。

## 模型分档

你可以给子任务准备大小不同的模型：小模型便宜、快，适合找文件、读代码这类杂活；大模型留给真正的难题。

| 环境变量 | 档位 | 适合做什么 |
|---|---|---|
| `GLADOS_MODEL_MINI` | mini | 快速、便宜，找文件、读文件这类简单活 |
| `GLADOS_MODEL_STANDARD` | standard | 日常工作 |
| `GLADOS_MODEL_GRAND` | grand | 难题和需要长链推理的任务 |
| `GLADOS_MODEL_TITAN` | titan | 最强也最贵，只用在最难的问题上 |

分档的模型和主模型走同一个服务、同一种接口。

- 只有配置了的档位才会出现在子 agent 的模型选项里，另外总有一个 `inherit`，表示和主对话用同一个模型。
- 自定义子 agent 文件里的 `model` 字段也写这几个档位名。
- 模型只知道档位名，看不到具体用的是哪个模型，它按活的难易来挑。

## 优先级

同一项设置有好几个来源时：

1. **公司策略**永远排第一，见[公司策略](06-permissions.md#公司策略)。
2. **GLaDOS 自己的配置**排在 Claude Code 的配置前面，不分用户级还是项目级。
3. **权限规则是个例外**：所有来源的规则合并在一起，按「拦截 > 要问 > 放行」生效。
4. **MCP 服务**按这个顺序：`--mcp-config` > `.glados/mcp.json` > `<配置目录>/mcp.json` > Claude Code 的配置。同名的服务整条采用优先级高的那份，不会逐个字段合并。
5. **同名技能**按这个顺序：公司下发 > GLaDOS 用户级 > GLaDOS 项目级 > Claude Code 用户级 > Claude Code 项目级。

## 兼容 Claude Code 的配置

如果你已经在用 Claude Code，可以加上 `--claude-code-policy` 参数打开兼容模式。这时 GLaDOS 会**额外**读取：

- 公司下发给 Claude Code 的托管策略；
- `~/.claude/` 和项目里 `.claude/` 下的设置、技能、子 agent、命令和插件；
- `CLAUDE.md`、`CLAUDE.local.md`；
- `~/.claude.json` 和 `.mcp.json` 里的 MCP 服务。

GLaDOS 只读不写，不会往 `~/.claude` 里写任何东西，插件数据也放在自己的配置目录下。两边设置冲突时，以 GLaDOS 自己的为准。

这个模式适合两种情况：一是想直接复用已经攒下的技能、MCP 服务和规则；二是公司给 Claude Code 下发了策略，并要求 GLaDOS 一样遵守。
