# 扩展

用得越久，你越会发现有些事反复在做：同样的提示词、同样的排查步骤、同样要接的外部系统。GLaDOS 提供了几种方式，把这些沉淀下来：

- 个人的扩展放在配置目录（默认 `~/.config/glados/`）下；
- 项目的扩展放在仓库的 `.glados/` 下，可以提交进去和团队共享。

## 技能（Skills）

技能是一份「做某件事的方法」，模型在需要时会自己调用，你也可以用斜杠命令直接触发。一个技能就是一个目录，里面放一个 `SKILL.md`：

```
.glados/skills/release-notes/SKILL.md
```

```markdown
---
description: 根据最近的提交写发布说明。用户要写 release notes 时用。
allowed-tools: Bash(git log *)
---
最近的提交：
!`git log --oneline -20`

按「新功能 / 修复 / 其他」三类整理，写成中文的发布说明。$ARGUMENTS
```

- **`description`** 决定模型什么时候想到用它，要把「做什么、什么时候用」写清楚。
- **直接触发**：输入 `/release-notes 只要修复`，后面的文字会填进 `$ARGUMENTS`。
- **加载时先跑命令**：正文里的 `` !`命令` ``（或者 ` ```! ` 代码块）会在技能加载时执行，用输出替换掉原文。这些命令受以下约束：
  - 只有 `allowed-tools` 放行了的才会执行，拦截规则照样有效；
  - 有一条没放行，这次加载就会失败；
  - 搜索类命令（如 `grep`）没搜到、返回 1，不算失败；
  - `allowed-tools` 只在加载这个技能的那一轮生效；
  - 在 `settings.json` 里设置 `"disableSkillShellExecution": true` 可以关掉这个功能，命令会被替换成一段占位文字。
- **查找范围**：项目技能从工作目录往上一直找到仓库根目录，沿途每一层的 `.glados/skills/` 都算。

**用命令管理：**

```bash
glados skills list                                   # 列出生效的技能、来源和说明（--json 输出 JSON）
glados skills create release-notes -d "根据最近的提交写发布说明。用户要写 release notes 时用。"   # 默认建在项目的 .glados/skills/ 下，-s user 建在配置目录下
glados skills remove release-notes                   # 只删 GLaDOS 自己的用户级、项目级技能
```

## 自定义子 agent

子 agent 是一个有专门分工的助手，比如代码审查员、测试编写员。主对话可以把活派给它，它干完把结论带回来。定义文件放在 `agents/<名字>.md`：

```markdown
---
name: reviewer
description: 审查代码改动，找 bug 和风险。改完代码后用它复查。
tools: Read, Grep, Glob
model: grand
---
你是严格的代码审查者。只报真实问题，按严重程度排序，每条给出文件和行号。
```

- **支持的字段**：`name`、`description`、`tools`、`disallowedTools`、`model`、`effort`、`maxTurns`、`background`，其他字段会被忽略。
- **`model`** 写档位名（mini / standard / grand / titan）或者 `inherit`，见[模型分档](05-configuration.md#模型分档)。写了没配置的档位时，会退回主对话的模型并给出警告。
- **内置三个子 agent**：general-purpose（通用）、Explore（只读，找代码）、Plan（只读，出方案）。你定义一个同名的，就会替换掉内置的。
- **同名时的优先级**：宿主应用传入的 > GLaDOS 项目级 > GLaDOS 用户级 > Claude Code 项目级 > Claude Code 用户级 > 插件 > 内置。

**用命令管理：**

```bash
glados agents list                                   # 列出生效的子 agent：来源、模型档位、说明（--json 输出 JSON）
glados agents create reviewer -d "审查代码改动，找 bug 和风险。" --tools "Read, Grep, Glob" --model grand
glados agents remove reviewer                        # 内置的、插件带的子 agent 删不掉
```

`create` 默认建在项目的 `.glados/agents/` 下，加 `-s user` 建在配置目录下；`--prompt` 可以直接写上指令，不写就生成只有头部的文件，你再自己补上。

**把子 agent 设成主 agent。** 想让整个会话都用某个 agent 来跑，启动时加 `--agent <名字>`，或者在 `settings.json` 里写 `"agent": "<名字>"`；两个都有时命令行赢。名字就是生效的那个子 agent 的名字（插件带的写 `插件:名字`），内置的 Explore、Plan、general-purpose 也能选。

- **提示词**：agent 正文整段替换 GLaDOS 自己的开发者指令；运行时约定、模型分档说明、`environment` 段和 `GLADOS.md` 这类说明文件照旧带上。
- **工具**：按定义里的 `tools` / `disallowedTools` 限制；没写 `tools` 就是全部工具。想让它还能派子 agent，`tools` 里要写 `Agent`。
- **模型和强度**：定义里的 `model`、`effort` 生效；写 `inherit` 或不写就跟主对话一样。
- **名字写错**：启动时直接报错，不会悄悄用默认的。
- **恢复会话**：会话记着自己用的哪个 agent，`--resume` / `--continue` 不带 `--agent` 也按它恢复（工具、模型和提示词都回来）。定义已经删掉了就退回默认工具继续，并警告一句。恢复时又显式给了 `--agent` 的，这一次的工具和模型按给的来，但会话里的系统提示词和记下的 agent 都不变，下次恢复还是原来那个。
- **昵称**：界面上还是 GLaDOS，命令行启动标题里多一个 `@名字`；宿主应用的 `session/open` 也能传 `agent`。

## 自定义斜杠命令

把常用的提示词存成文件 `commands/<名字>.md`，以后输入 `/名字` 就会把正文当作提示词发出去。子目录会成为名字的一部分，比如 `commands/frontend/component.md` 对应 `/frontend:component`。

- 支持 `$ARGUMENTS`、`allowed-tools`、`argument-hint`、`disable-model-invocation`。
- 命令名只能用小写，写成大写会自动转成小写并给出警告。
- 命令和技能共用一个列表。同一级里重名时，技能优先。

## 插件

插件把命令、技能、子 agent、hooks、MCP 服务打成一个包，方便分发和整体开关。插件安装在 `<配置目录>/plugins/` 下，在 `settings.json` 的 `enabledPlugins` 里决定开哪些；也可以用 `--plugin-dir` 临时加载一个目录，这种方式不受开关控制。

- **会加载的内容**：插件里的 `commands/`、`skills/`、`agents/`、`hooks/hooks.json`、`.mcp.json`，以及 `bin/`（会加进 shell 命令的 PATH）。
- **名字带上插件前缀**：`/插件:命令`、`插件:技能`、`插件:agent`；插件带的 MCP 工具叫 `mcp__plugin_<插件>_<服务>__<工具>`。
- **可用的变量**：hooks、MCP 配置和正文里可以用 `${CLAUDE_PLUGIN_ROOT}`、`${CLAUDE_PLUGIN_DATA}`、`${CLAUDE_PROJECT_DIR}`，会自动展开。
- **暂不支持**：`userConfig`、`.mcpb` 包、`lspServers`、`outputStyles`、`monitors`、`themes`、`workflows`、`dependencies`，以及插件自带的 `settings.json`。
**插件市场。** 插件从市场里装。GLaDOS 默认一个市场都没有，要先加，有两种：

- **市场仓库**：一个放了 `.claude-plugin/marketplace.json` 的 git 仓库（或本地目录），里面列着插件和各自的来源。比如 `anthropics/claude-plugins-official`。拉取用本机的 `git`，私有仓库的凭据由你自己的 git 配置提供。地址限 `https://`、`ssh://`、`file://` 和 `git@host:path`；明文 `http://` 会被中间人换掉市场内容，不支持。
- **Anthropic 在线插件目录**（`anthropic-plugin-directory`）：三千多个插件，带审核级别（anthropic / partner / community），每个插件都锁定到审核过的那个提交。数据从 `api.anthropic.com` 拉取后缓存在本地，更新时再拉。

```bash
glados plugin marketplace add anthropics/claude-plugins-official   # 也可以是 https／ssh／file 地址（可加 #分支）或本地目录
glados plugin marketplace add anthropic-plugin-directory
glados plugin marketplace list                       # --json 输出 JSON
glados plugin marketplace update [<市场>]             # 不写名字就全部更新
glados plugin marketplace remove <市场>               # 从这个市场装的插件会一起卸载；本地目录只去掉登记，不删目录
```

**安装和管理插件：**

```bash
glados plugin list --available                       # 各市场里能装的插件（--json 时同时给出已安装的）
glados plugin install frontend-design@claude-plugins-official   # 只有一个市场有这个名字时，可以不写 @市场
glados plugin install my-plugin -s project           # 装给这个项目，开关写进 .glados/settings.json
glados plugin update my-plugin@market                # 先更新市场，再装最新版
glados plugin uninstall my-plugin@market             # 同时装在多个范围时用 -s 指明；--keep-data 保留插件数据
glados plugin list                                   # 装了哪些插件、版本、安装范围，以及在当前项目里开没开
glados plugin disable my-plugin@market               # 关掉，写进插件安装范围对应的 settings.json
glados plugin enable my-plugin@market -s local       # 只在这个项目里为自己打开
```

- **范围**：`-s` 可以是 `user`（配置目录的 `settings.json`，默认）、`project`（`.glados/settings.json`）或 `local`（`.glados/settings.local.json`）。安装时会在对应范围里把插件打开，卸载时把开关一起去掉。
- **能装的来源**：市场内的相对路径、GitHub 仓库、git 地址、git 仓库的子目录；写了 sha 的会锁到那个提交。npm 之类的包、需要执行市场声明的安装命令的插件不支持，会直接报错。
- **装在哪**：`<配置目录>/plugins/cache/<市场>/<插件>/<版本>/`，登记在 `plugins/installed_plugins.json`。插件里的符号链接只能指向插件自己这棵树，指向外面的插件装不进来。
- **给程序用**：`install`、`uninstall`、`update` 加 `--json` 时输出一行结果，成功是 `"outcome":"ok"`，失败是 `"outcome":"error"` 加 `failureCode`（如 `not_found`、`unsupported_source`、`ambiguous`）。
- **第三方安装脚本**：有些插件或 MCP 的说明里让你跑 `npx …install`，这类脚本是往 Claude Code 的目录里装，GLaDOS 管不到。插件请改用 `glados plugin install`；MCP 服务用 `npx` 启动没问题，见下面的 `glados mcp add`。

## MCP 服务

MCP 让 GLaDOS 能用上外部系统的能力，比如 issue 跟踪、数据库、内部 API。配置写在 `mcp.json` 里：

```json
{
  "mcpServers": {
    "github": { "type": "http", "url": "https://api.githubcopilot.com/mcp/", "headers": { "Authorization": "Bearer ${GITHUB_TOKEN}" } },
    "db": { "command": "npx", "args": ["-y", "@example/db-mcp"], "env": { "DB_URL": "${DB_URL:-postgres://localhost/dev}" } }
  }
}
```

**用命令增删：**

```bash
glados mcp add db -e DB_URL='${DB_URL}' -- npx -y @example/db-mcp      # 本地进程
glados mcp add -t http github https://api.example.com/mcp -H "Authorization: Bearer \${GITHUB_TOKEN}"
glados mcp add-json local '{"type":"stdio","command":"my-mcp"}'
glados mcp get github                                                  # 看配置（密钥打码）和连接状态
glados mcp remove db
```

默认写进配置目录的 `mcp.json`，加 `-s project` 写进项目的 `.glados/mcp.json`。

- **连接方式**：支持本地进程（stdio）和 Streamable HTTP（`"type": "http"`）。`sse`、`ws` 类型会被跳过，并在状态里标出来。
- **变量**：支持 `${VAR}` 和 `${VAR:-默认值}`。为了安全，远程服务的 `url` 和 `headers` 不会展开模型接口 Key 这类凭据变量。
- **配置来源和优先级**：`--mcp-config`（可以给多个）> `.glados/mcp.json` > `<配置目录>/mcp.json` > 兼容模式下 Claude Code 的配置。加上 `--strict-mcp-config` 则只用 `--mcp-config` 给的。
- **项目里的服务**：对话界面第一次遇到时会逐个问你：启用、这个项目以后都启用、不启用。你的选择记在 `.glados/settings.local.json` 里。无头模式和 serve 不问，直接连接。
- **OAuth 登录**：对话中不会弹出浏览器，需要登录的服务会显示 `needs-auth`。在终端里完成登录：

  ```bash
  glados mcp list            # 查看各个服务的状态
  glados mcp login github    # 打开浏览器登录，凭据保存在 <配置目录>/mcp-credentials.json
  glados mcp logout github
  ```

  对话里也可以用 `/mcp login <服务名>`。登录后，正在运行的会话重连时会自动用上新的凭据。配置里已经写了 `headers.Authorization` 的服务不走 OAuth。
- **重连和停用**：对话里用 `/mcp reconnect <服务名>` 立刻重连（不用等自动重试），用 `/mcp disable <服务名>` / `/mcp enable <服务名>` 停用或启用。停用后它的工具和命令都会撤掉，并且和 Claude Code 一样按项目记在 `<配置目录>/projects.json` 的 `disabledMcpServers` 里，下次启动还是停用。兼容模式下 Claude Code 自己停用的服务也算停用，但要回 Claude Code 里启用。被公司策略禁止、项目里没放行的服务不能重连或启用。
- **审批**：`default` 模式下使用 MCP 工具需要确认。想放行某个服务的全部工具，在放行规则里写 `mcp__<服务名>`。
- **放到后台**：给服务加上 `"background": true` 后，它的工具会多一个 `run_in_background` 入参。模型传 `true` 时调用马上返回「已在后台开始」，对话继续，工具跑完再通知模型（会话空闲时会另起一轮把结果交给它）；正在前台跑的调用，宿主也可以调 `session/toBackground` 把它转到后台，不会重新执行。开关按服务生效，审批规则不变。后台任务同样受 `timeout`（毫秒）或环境变量 `MCP_TOOL_TIMEOUT` 限制，都没配时后台不限时。
- **子 agent 也能用**：MCP 服务对整个 agent 生效，子 agent 也能调用。工具数量多的时候按需搜索加载，不会一次全部塞进上下文。

## 长期记忆

你可以让 GLaDOS「记住」一些事，比如你的偏好、项目里的长期约定，它会用 `memory_save` 存下来，以后的对话都会带上；不再需要时用 `memory_forget` 删掉。记忆分两级：

- 全局：`<配置目录>/memory/`
- 项目：`<仓库根目录>/.glados/memory/`（不在仓库里时放在工作目录下）

每条记忆是一个 Markdown 文件，你可以直接打开编辑或删除。在 `default` 模式下写入记忆需要确认，在 `plan` 模式下不允许写入。

## Hooks

hooks 让你在特定时刻自动运行一段命令，比如改完文件后自动格式化、执行命令前做一道检查、对话结束时发个通知。配置写在 `settings.json` 的 `hooks` 里，支持这些时机：PreToolUse、PostToolUse、PostToolBatch、UserPromptSubmit、Stop、SubagentStart、SubagentStop、PreCompact、SessionStart、SessionEnd、Notification。

几点说明：

- **类型**：只支持 `type: "command"`；`prompt`、`agent`、`http` 类型会被跳过，并给出警告。
- **传给 hook 的内容**：`tool_response` 是工具结果的文本；`transcript_path` 指向 GLaDOS 的会话文件。
- **Notification**：只在有人能回应时（对话界面或者宿主应用）才会触发，无头模式下不会触发。
- **公司策略限制**：公司策略设置了 `allowManagedHooksOnly` 时，只运行公司下发的 hooks。
- **PreToolUse 的放行**：PreToolUse 返回「放行」时，跳过的只是权限模式本身要求的那次确认；配置里明确写了「要问」的规则照样会问。
- **Stop 的反馈**：Stop 类 hook 给出的反馈，模型会照着去做。
