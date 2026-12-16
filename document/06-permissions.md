# 权限与安全

一个编码 agent 会改你的文件、跑你的命令，所以「什么能做、什么要先问你、什么绝对不能做」必须说得清清楚楚。这一篇讲 GLaDOS 是怎么把关的，以及你可以怎么调整。

## 三道防线

1. **硬边界**：文件工具默认只能读写工作目录，以及用 `--add-dir` 加进来的目录。读工作区外不审批，写工作区外会先问你（`bypassPermissions` 除外），符号链接逃逸这类绕法仍会被直接挡住。
2. **规则和审批**：每次工具调用都先过 hooks 和规则，结果有三种：直接放行、问你、直接拒绝。
3. **公司策略**：管理员统一下发的规则和开关，优先于一切个人设置，用户自己改不了。

需要提醒的是，规则匹配的是工具的参数。对 shell 命令这种自由文本，规则只能决定「要不要先问你」，不能当作安全边界。GLaDOS 目前还没有给 shell 命令加系统级沙箱，所以默认不开启，需要时用 `--enable-bash` 打开。

## 五种权限模式

用 `--permission-mode` 选择，对话中也可以随时切换。`--dangerously-skip-permissions` 等同于 `bypassPermissions`。

| 模式 | 直接放行 | 先问你 | 直接拒绝 |
|---|---|---|---|
| `default` | 只读工具（Read、Glob、Grep、BashOutput），以及待办、子 agent、技能这类编排工具 | 写文件、执行命令、抓网页、联网搜索、写长期记忆、MCP 工具 | — |
| `acceptEdits` | 同上，再加上写文件和编辑文件 | 其余和 `default` 一样 | — |
| `plan` | 只读工具和编排工具 | 抓网页、联网搜索；提交方案（你批准后才离开 plan 模式） | 写文件、执行命令等一切会改动东西的操作 |
| `bypassPermissions` | 全部 | 向你提问的工具，以及配置里明确写了「要问」的规则 | — |
| `rules` | 判断为安全的操作 | 判断为有风险的操作，风险原因会显示在审批卡片上 | 直接删除文件的命令（如 `rm`、`find -delete`），并建议改成移到废纸篓 |

无论哪种模式，下面三条都成立：

- 拦截规则和公司策略始终有效，`bypassPermissions` 也不例外；
- 向你提问的工具总会真的问你；
- 配置里明确写了「要问」的规则总会问你。

## 规则怎么写

规则可以出现在几个地方：命令行的 `--allowedTools` / `--disallowedTools`，`settings.json` 里的 `permissions.allow / ask / deny`，以及审批时选择「以后都允许」自动生成的规则。

| 写法 | 含义 |
|---|---|
| `Edit` | 这个工具的所有调用 |
| `Bash(npm test:*)` | 以 `npm test` 开头的命令 |
| `Bash(git push *)` | 通配写法，匹配 `git push` 后面跟任意参数 |
| `Read(./.env)`、`Edit(src/**)` | 按文件路径匹配，支持 gitignore 风格的通配，`./` 表示相对工作目录 |
| `WebFetch(domain:docs.python.org)` | 按域名匹配 |
| `mcp__github`、`mcp__github__create_issue` | 某个 MCP 服务的全部工具，或者其中某一个 |

几个要点：

- **复合命令拆开判断**。用 `&&`、`;`、`|` 连起来的 shell 命令会拆成一条条子命令：放行要求每一条都命中放行规则；「要问」和「拦截」只要有一条命中就算。
- **文件规则也管 shell 命令**。对文件的「要问」和「拦截」规则，也会作用到读写同一个文件的部分 shell 命令上。
- **优先级是：拦截 > 要问 > 放行**，和规则写在哪里、写得多具体都没有关系。比如同时有 `allow: Bash` 和 `ask: Bash(git push *)`，执行 push 时照样会问你。

## 审批时的选项

| 选项 | 效果 |
|---|---|
| 允许一次 | 只放行这一次 |
| 本会话内总是允许 | 在这个会话里，同类操作不再问。恢复会话后依然有效；用 `--fork-session` 分出的会话会继承，在对话里用 `/fork` 分出的不会 |
| 以后都允许 `<规则>` | 把建议的规则写进 `.glados/settings.local.json`，以后再也不问。建议的规则是这样生成的：shell 命令取每条子命令的前两个词，写文件取所在目录，抓网页取域名 |
| 拒绝 | 这次不做，模型会换个办法 |

不管是「本会话内总是允许」还是「以后都允许」，都盖不过配置里明确写了「要问」的规则。

## 项目信任

第一次在某个项目里启动对话界面时，GLaDOS 会问你是否信任这个项目，选择不信任就会退出。信任按仓库根目录记录；不在仓库里时，按工作目录记录；工作目录是 home 目录时，只对本次有效。

信任只影响以下几项，因为它们会**放宽**权限：

- 项目设置里的放行规则（`permissions.allow`）；
- 项目设置里的额外目录（`additionalDirectories`）；
- 团队共享的项目设置里放行的 MCP 服务。

其余的，包括 hooks、环境变量、拦截和「要问」规则、项目说明、技能，**不管信不信任都会生效**。

无头模式（`-p`）和 serve 不会弹出信任确认。在没有信任过的项目里，上面那几项放宽不生效，并会给出一条警告。

## 没人在场时

- **无头模式（`-p`）**：没有人能回答确认，需要确认的操作一律拒绝。命中「要问」规则的也是如此，`bypassPermissions` 下也一样。
- **serve**：审批请求发给宿主，由宿主的界面去问用户。5 分钟内没有回答，按拒绝处理；时长可以用 `GLADOS_APPROVAL_TIMEOUT_MS` 改，设成 `0` 一直等（见[环境变量](05-configuration.md#环境变量)）。
- **旁路提问**：不会打扰你。只是权限模式本身要求确认的操作（比如 `default` 模式下抓网页）直接放行；配置里明确写了「要问」的，或者 hook 要求问人的，直接拒绝。

## 公司策略

公司策略由管理员统一下发，GLaDOS 会**完整读取**其中的权限规则、环境变量、hooks、公告和各项开关。

| 平台 | GLaDOS 自己的策略文件 | 兼容模式下额外读取 |
|---|---|---|
| macOS | `/Library/Managed Preferences/com.aperture.glados.plist`、`/Library/Application Support/GLaDOS/managed-settings.json` | `/Library/Managed Preferences/com.anthropic.claudecode.plist`、`/Library/Application Support/ClaudeCode/managed-settings.json`、`~/.claude/remote-settings.json` |
| Linux | `/etc/glados/managed-settings.json` | `/etc/claude-code/managed-settings.json`、`~/.claude/remote-settings.json` |
| Windows | `C:\Program Files\GLaDOS\managed-settings.json` | `C:\Program Files\ClaudeCode\managed-settings.json`、`~/.claude/remote-settings.json` |

- **多份策略并存时**：规则和 hooks 取并集，开关取更严格的那个；`defaultMode`、`env` 这类只能有一个值的设置，以 GLaDOS 自己的为准。
- **常用的开关**：
  - `disableBypassPermissionsMode`：禁止「全部放行」模式；
  - `allowManagedPermissionRulesOnly`：只认公司下发的规则，个人的放行规则和「以后都允许」都不再生效；
  - `allowManagedHooksOnly`：只运行公司下发的 hooks；
  - MCP 服务的允许和禁止名单。
- **策略文件写错时**，GLaDOS 会直接拒绝启动，不会当作没有策略继续运行。
