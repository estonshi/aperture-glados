# 开发指南

写给想要修改 GLaDOS 本身的开发者。

## 准备环境

```bash
go env -w GOPRIVATE=github.com/estonshi   # potatOS v0.5.0 的版本标签移动过，必须直连拉取
go build ./...
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
```

- **Go 版本**：1.25 或更新。
- **potatOS 版本**：固定在 `v0.5.0`。上游不会再发新版，就使用这个移动后的标签（commit `f393079`）。

## 分层规矩

详见[架构](02-architecture.md#分层)，简单来说：

- **宿主层**（`cmd`、`internal/cli`、`internal/protocol`、`internal/stdio`）只能使用 `internal/potat` 和 `internal/config`。
- **内核层**（`internal/core`、`internal/perm`、`internal/tools`）直接使用 potatOS。
- **`internal/config`** 只放数据，不依赖 potatOS。

`golangci-lint run` 中的 depguard 会检查这些规矩，违反了就会报错。新功能如果要用到 potatOS 的东西，先在 `internal/potat` 里包装一层，再交给宿主层使用。

## 运行测试

```bash
go test ./...                                   # 全量测试，不需要真实模型
go test -race ./... -count=10                   # 改动了并发相关的代码之后跑一遍
go test -race ./... -count=20 -cpu 1,8          # 更严格的不稳定测试排查
golangci-lint run ./... && gofmt -l .           # 应当是 0 个问题、没有任何输出
```

**日常测试不需要真实模型：**

- 工具和权限的单元测试直接调用代码；
- agent 循环用 potatOS 的 `providertest.NewScriptProvider` 按脚本回放；
- 终端和协议的端到端测试用 `internal/fakemodel` 提供的假接口。它能回放文字、工具调用、思考过程和错误；设置 `Cut` 还能让回复流到一半就断开。

**真实模型测试**：每完成一批改动，三种接口（`anthropic.messages`、`openai.chat`、`openai.responses`）都要用真实模型各跑一遍。凭据通过环境变量注入，不要写进仓库。另外，有些网关会缓存完全相同的请求、直接回放结果，所以测试用的提示词里最好加几个随机词。

## 契约测试和黄金文件

serve 协议的方法和事件要和接入方的类型定义逐字段对齐，靠两类测试来守护。

**契约 Schema**

`internal/protocol/glados/testdata/gen-schema.sh` 会读取 aperture-desktop 的 `events.ts` 和 `kernel.ts`，生成三份 JSON Schema：事件、`SessionInfo`、`RewindResult`。测试中每一个事件，以及每一次 `session/info` 和 `session/rewind` 的返回值，都会拿去校验。接入方的类型有变化时，重新生成一遍：

```bash
sh internal/protocol/glados/testdata/gen-schema.sh /path/to/aperture-desktop
```

GLaDOS 自己扩展的事件（`side_event`、`notice`、`anomaly`）和字段（`session/info` 里的 `plugins`、`agents`）在 `contract_test.go` 中单独列出，校验时会跳过或剔除。

**黄金文件**

`golden_test.go` 运行三段典型对话，把产生的事件序列和 `testdata/golden/*.jsonl` 里的快照逐行比对。比对前，每次运行都会变化的内容会被替换掉：

- id 按出现顺序编号；
- 临时目录替换成 `<work>`；
- 耗时清零。

如果你是有意改动了事件序列，就重新生成快照，确认 diff 无误后再提交：

```bash
go test ./internal/protocol/glados -run TestGolden -update
git diff internal/protocol/glados/testdata/golden
```

## 修改时请留意

- **谨慎对待给模型看的文字。** 系统提示词、工具说明、子 agent 的指令，以及原样返回给模型的拒绝理由，都会直接影响模型的行为。改之前想清楚，改完之后用三种接口的真实模型都验证一遍。文字尽量简洁。
- **权限行为的变化要先讨论。** 尤其是想让某项检查变得更严格时，先说明理由再动手。
- **公司策略不能被削弱。** 任何改动都不能让公司策略里的拦截规则和开关失效。
- **不替厂商打补丁。** 某家网关的返回不够标准时，优先如实告诉模型或用户，而不是替它补全。
- **serve 模式下 stdout 只放协议消息。** 所有日志一律写 stderr。

## 改哪里

| 想改的东西 | 去这里找 |
|---|---|
| 某个工具的行为 | `internal/tools/<包名>` |
| 权限模式、规则匹配、审批流程 | `internal/perm` |
| 提示词、项目说明、技能、子 agent、插件、MCP 装配 | `internal/core` |
| 命令行参数、对话界面、无头模式 | `cmd/glados`、`internal/cli` |
| serve 协议的方法和事件 | `internal/protocol/glados` |
| 配置从哪里读取 | `internal/config` |
| 内核事件和宿主层之间的转换 | `internal/potat` |
