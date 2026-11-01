# 最佳实践

这一篇按使用场景整理经验，目标是让 GLaDOS 用起来既顺手又放心。具体参数可以随时查阅[配置](05-configuration.md)、[权限与安全](06-permissions.md)和[扩展](07-extensions.md)。

## 一、选对模型和接口

**按模型的「母语」选接口。**

- Claude 系列用 `anthropic.messages`；
- GPT 系列优先用 `openai.responses`，网关不支持时再用 `openai.chat`；
- 其他模型看网关文档，一般是 `openai.chat`。

同一个网关上，不同的模型可能要走不同的接口，以网关说明为准。

**地址最容易填错**：`GLADOS_BASE_URL` 在 Anthropic 接口下末尾不带 `/v1`，在 OpenAI 接口下末尾要带 `/v1`。

**配上模型分档，让小模型干杂活：**

```bash
export GLADOS_MODEL_MINI=your-small-model    # mini：找文件、读代码
export GLADOS_MODEL_GRAND=your-large-model   # grand：啃硬骨头
```

主对话用强一些的模型。配好分档之后，GLaDOS 派子 agent 时会按活的难易挑档位，找文件、读代码这类活自然会落到 mini 上。你也可以直接点名：「用 mini 档的 Explore 帮我找……」。

**1M 上下文窗口按需开启**（`--model 'xxx[1m]'`）。窗口越大，每次请求带上的内容越多，花费也越高。日常用默认窗口，配合 `/compact` 通常就够了。

## 二、写好项目说明

在项目根目录放一份 `GLADOS.md` 或 `AGENTS.md`，它就像给新同事的入职须知，每次对话都会带上。

**值得写的：**

- 怎么构建、怎么跑测试，给出确切的命令；
- 代码约定，以及明确不要做的事；
- 目录结构里不那么一目了然的地方。

**不必写的**：读代码就能知道的东西，以及大段的背景介绍。

**保持精炼**：长文档用 `@docs/architecture.md` 引用；按主题拆开的规则放进 `.glados/rules/`。

**同一层目录只会读一个说明文件**，优先级是 `GLADOS.md` > `AGENTS.md`。两份都有时，`AGENTS.md` 会被忽略。如果团队里好几种 agent 共用 `AGENTS.md`，那就只放 `AGENTS.md`；确实需要给 GLaDOS 单独补几句时，可以建一个 `GLADOS.md`，第一行写 `@AGENTS.md` 把共用的部分引进来，下面再写专属的内容。

**个人习惯不要写进团队文件。** 可以写在用户级的 `~/.config/glados/GLADOS.md`，或者直接对 GLaDOS 说「记住……」，它会存成长期记忆。

## 三、权限：先收紧，再按需放开

**按任务挑模式：**

| 任务 | 推荐模式 |
|---|---|
| 读代码、做调研、先出方案再动手 | `plan` |
| 平时写代码，想看着每一步 | `default` |
| 改动多、你也信得过的编码任务 | `acceptEdits` |
| 长时间自主运行，不想被频繁打断 | `rules`：只在有风险时问你，直接删除文件的命令一律拦下 |
| 一次性容器、CI 沙箱 | `bypassPermissions`：只在这类可以随时丢弃的环境里用，不要在自己的工作电脑上用 |

**把团队常用、安全的命令放行。** 写进 `.glados/settings.json` 并提交，大家就都不用反复点确认了：

```json
{
  "permissions": {
    "allow": ["Bash(go test:*)", "Bash(go build:*)", "Bash(git status)", "Bash(git diff:*)", "Bash(git log:*)"],
    "ask": ["Bash(git push *)", "Bash(git commit *)", "Read(./.env)"],
    "deny": ["Read(./secrets/**)", "Edit(./migrations/**)", "Bash(curl * | bash)"]
  }
}
```

- **放行要窄**：写 `Bash(go test:*)`，而不是整个 `Bash`。复合命令要每一段都在放行范围内才会放行，所以像 `go test && rm -rf …` 这样的拼接不会被漏放过去。
- **敏感的东西一律拦截**：密钥、生产配置、数据库迁移脚本。拦截在任何模式下都有效，包括 `bypassPermissions`。
- **需要人把关的设为「要问」**：推送、发版、读取 `.env` 等。「要问」优先于任何放行，选了「本会话内总是允许」也盖不过它。
- **个人的放行写进 `.glados/settings.local.json`**，并把这个文件加进 `.gitignore`。审批时选「以后都允许」也会写到这里。隔一段时间回头看一看，把放得太宽的删掉。
- **shell 命令按需开启**：`--enable-bash` 打开之后，主要靠上面这些规则把关。目前还没有系统级沙箱，别指望规则能挡住所有花样写法。

## 四、管好对话和上下文

- **一个会话只做一件事。** 换到不相干的任务时，用 `/clear` 清空，或者新开一个会话。无关内容留在上下文里，既拖慢速度，也容易把模型带偏。
- **上下文快满时用 `/compact`**，还可以顺手交代要保留什么，比如 `/compact 保留接口设计和未解决的问题`。不确定是什么占了空间，先用 `/context` 看一眼。
- **大改动先出方案。** 切到 `plan` 模式，让它先读代码、给出方案。它提交方案时，你批准了它才会开始动手。
- **大范围搜索交给子 agent。** 比如让它「用 Explore 找出所有调用 X 的地方」，子 agent 只把结论带回来，主对话不会被大量文件内容塞满。
- **走偏了就回退。** `/rewind` 能撤回最近几轮对话；它只撤回对话本身，文件上的改动请用 git 还原。如果想换个思路试试，又不想丢掉当前的进展，就用 `/fork` 分出一个新会话。
- **接着上次的工作。** `glados --continue` 接着这个目录里最近一次对话，`--resume` 可以从列表里挑；想在旧会话的基础上另起一条线，加上 `--fork-session`。

## 五、把重复的事沉淀下来

| 如果你发现自己… | 不妨做成 |
|---|---|
| 反复输入同一段提示词 | 斜杠命令：`.glados/commands/<名字>.md` |
| 反复教它同一套做法，而且每次都要先跑几条命令拿信息 | 技能：`SKILL.md` + `` !`命令` `` + `allowed-tools` |
| 需要一个专门的角色，比如审查、写测试、查日志 | 子 agent：`.glados/agents/<名字>.md`，限定可用的工具，选一个合适的模型档位 |
| 需要接入外部系统，比如 issue、数据库、内部 API | MCP 服务 |

- **`description` 要写成「做什么、什么时候用」**。模型靠这句话判断要不要用它，写得含糊就很少被用上。
- **技能里的 `` !`命令` `` 只放只读命令**，并用 `allowed-tools` 精确放行，比如 `Bash(git log *)`。
- **子 agent 的工具给得越少越好**。审查类的只给 `Read, Grep, Glob` 就够了。
- **团队通用的放进 `.glados/` 并提交**，个人用的放在 `~/.config/glados/`。

## 六、用好 MCP

- **项目要用的服务**写进 `.glados/mcp.json`。
- **凭据一律用 `${VAR}` 引用**，不要把 token 直接写进文件。
- **先查看，再登录**：配好之后先跑一下 `glados mcp list` 看看状态；需要登录的，执行一次 `glados mcp login <服务名>` 就行，凭据会保存下来，以后自动使用。
- **放行要谨慎**：MCP 工具默认需要确认。只有完全信任的服务，才在放行规则里写 `mcp__<服务名>` 整体放行；只放行几个只读工具会更稳妥，比如 `mcp__github__get_issue`。
- **优先用 stdio 或 Streamable HTTP**（`"type": "http"`）。`sse`、`ws` 类型会被跳过，`glados mcp list` 里能看到原因。

## 七、脚本和 CI

```bash
echo "修好 TestParseConfig 失败的测试，跑 go test ./internal/config 确认通过" | \
  glados -p --enable-bash --permission-mode acceptEdits \
    --allowedTools "Bash(go test:*)" --output-format json \
    --config-dir "$RUNNER_TEMP/glados" > result.json
jq -e '.is_error == false' result.json
```

- **提示词通过标准输入传入。** `--allowedTools` 这类参数后面可以跟多个值，紧跟在它后面的提示词会被当成规则吞掉。
- **把权限提前说清楚。** 无头模式下没有人能回答确认，需要确认的操作一律拒绝。用权限模式加 `--allowedTools` 把要放行的列全；确实需要跑命令时，才加 `--enable-bash`。
- **别指望项目里的放行规则。** 无头模式不会弹出信任确认，没有信任过的项目里，项目设置的放行规则不生效（会给出警告）。CI 上请用命令行参数把权限给全。
- **隔离配置目录。** 用一个单独的 `--config-dir`，避免读到构建机上别人的个人配置、记忆和会话。
- **用 JSON 判断结果。** `--output-format json` 输出一个 `result` 对象：
  - 看 `is_error` 和 `subtype`（`success`、`error_max_turns`、`error_during_execution`）判断成败；
  - `result` 字段是最后一条回复。
- **构建机上记得设置 `GOPRIVATE=github.com/estonshi`**，原因见[快速开始](04-getting-started.md#1-编译)。

## 八、已经在用 Claude Code

- **直接复用现有配置**：加上 `--claude-code-policy`，就能用上 `~/.claude`、项目 `.claude/`、`CLAUDE.md`、`.mcp.json` 里已经攒下的技能、MCP 服务和规则。GLaDOS 只读取、不修改。
- **两边有冲突时，以 GLaDOS 的为准**。想让 GLaDOS 的行为和 Claude Code 不一样，就把设置写在 `.glados/` 或 `~/.config/glados/` 里。
- **公司策略要求所有 agent 遵守时**，务必加上这个参数，GLaDOS 才会读取下发给 Claude Code 的那份策略。

## 九、在团队和公司里推广

- **统一下发策略**：
  - macOS：用域名为 `com.aperture.glados` 的配置描述文件，或者放一份 `/Library/Application Support/GLaDOS/managed-settings.json`；
  - Linux：放 `/etc/glados/managed-settings.json`。
- **常用的组合**：
  - `disableBypassPermissionsMode`：禁止「全部放行」；
  - 公司级的拦截规则：挡住敏感路径和命令；
  - `allowManagedPermissionRulesOnly`：让个人的放行规则失效；
  - MCP 服务的允许和禁止名单：控制能连接哪些外部系统。
- **下发前先找一台机器试一试。** 策略文件写错时，GLaDOS 会直接拒绝启动，不会在没有策略的情况下继续运行。

## 十、遇到问题时

| 现象 | 排查方向 |
|---|---|
| 拉依赖时报 `SECURITY ERROR`，或者编出来的程序行为不对 | 没有设置 `GOPRIVATE=github.com/estonshi` |
| 报 `no base URL` 或 `no model` | 地址和模型都没有默认值，设置 `GLADOS_BASE_URL`、`GLADOS_MODEL`，或者用 `--base-url`、`--model` |
| 模型说自己没法执行命令 | 没有加 `--enable-bash` |
| 项目里的放行规则不生效 | 项目还没信任（无头模式和 serve 不会弹出信任确认），或者被拦截、「要问」规则压住了 |
| MCP 工具没有出现 | 用 `glados mcp list` 查看状态：`needs-auth` 需要登录，`failed` 看 stderr 里的原因，`sse` 类型暂不支持 |
| 联网搜索搜不到东西 | 模型接口或网关没有开放联网搜索 |
| 无头模式下操作都被拒绝了 | 这是正常行为，没有人能回答确认。用权限模式和 `--allowedTools` 提前放行 |
| 想看更多细节 | 日志和警告都在 stderr 里 |
