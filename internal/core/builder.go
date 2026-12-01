package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/estonshi/aperture-potatos/ext/mcp"
	"github.com/estonshi/aperture-potatos/ext/memory"
	"github.com/estonshi/aperture-potatos/ext/skills"
	"github.com/estonshi/aperture-potatos/ext/subagent"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/std"
	"github.com/estonshi/aperture-potatos/store/jsonl"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
	"github.com/estonshi/aperture-glados/internal/tools/compat"
	"github.com/estonshi/aperture-glados/internal/tools/fs"
	"github.com/estonshi/aperture-glados/internal/tools/plan"
	"github.com/estonshi/aperture-glados/internal/tools/search"
	"github.com/estonshi/aperture-glados/internal/tools/shell"
	"github.com/estonshi/aperture-glados/internal/tools/web"
)

// Build 装配 agent；extra 排在最后。
func Build(cfg *config.Config, extra ...kernel.Option) (*Agent, error) {
	p, err := NewProvider(cfg.Model)
	if err != nil {
		return nil, err
	}
	return BuildWithProvider(cfg, p, extra...)
}

// BuildWithProvider 让测试换上脚本化的 provider，主循环和子 agent 的档都用它，且都经过 compat 改名。
func BuildWithProvider(cfg *config.Config, p provider.Provider, extra ...kernel.Option) (*Agent, error) {
	p = compat.Wrap(p)
	caps, err := capabilityOptions()
	if err != nil {
		return nil, err
	}
	plugins := loadPlugins(cfg)
	for _, w := range plugins.warnings {
		fmt.Fprintf(os.Stderr, "glados: %s\n", w)
	}
	perms, permOpts, err := newPermissions(cfg, plugins.hooks)
	if err != nil {
		return nil, err
	}
	ws, err := fs.NewWorkspace(cfg.Workdir, cfg.SessionsDir(), cfg.ExtraDirs...)
	if err != nil {
		return nil, err
	}
	ws.SetHidden(perm.ReadBlocked(perms.rules)) // 规则只看得到 Grep / Glob 的 path 参数，遍历到的文件要在工具里再挡一次
	if err := os.MkdirAll(cfg.SessionsDir(), 0o700); err != nil {
		return nil, err
	}
	st := jsonl.New(cfg.SessionsDir())
	sessOpts, err := sessionOptions(cfg, st)
	if err != nil {
		return nil, err
	}

	mcpServers, mcpSt, warnings := mcpSetup(cfg, perms, newTokenStore(cfg), plugins.mcp)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "glados: mcp: %s\n", w)
	}
	// 在 newPermissions 之后：settings 的 additionalDirectories 也带 skills、commands、agents
	custom, warnings := customAgents(cfg, plugins.agents)
	custom, resolvedWarnings := resolveCustom(cfg, custom) // 先换好档名：主 agent 和子 agent 用同一份，告警只报一次
	subOpts, agentOpts, w := subagentOptions(cfg, p, custom)
	sd, w2 := skillDirs(cfg)
	for _, w := range slices.Concat(warnings, resolvedWarnings, w, w2) {
		fmt.Fprintf(os.Stderr, "glados: %s\n", w)
	}
	main, err := buildMainAgent(cfg, perms.layered.Agent, custom)
	if err != nil {
		return nil, err
	}
	sd = append(sd, plugins.skills...)
	mem := newMemStore(cfg)
	sa := subagent.New(subOpts)
	var exts []kernel.Extension
	if main.def.Name == "" { // 指定了主 agent 时不装在父 agent 上：它把定义存在 agent 级状态里，Derive 出来的那一层看不到
		exts = append(exts, sa)
	}
	exts = append(exts, memory.New(memory.Options{Instructions: instructionFiles{cfg}, Store: mem, ScopeFunc: mem.scope}))
	var shellEnv []string
	if len(plugins.bin) > 0 { // 照 CC：启用的插件的 bin/ 在 Bash 的 PATH 上
		shellEnv = []string{"PATH=" + strings.Join(append(slices.Clone(plugins.bin), os.Getenv("PATH")), string(os.PathListSeparator))}
	}
	var skillOpts []kernel.Option
	if len(sd) > 0 {
		srcs := make([]skills.Source, len(sd))
		for i, d := range sd {
			srcs[i] = d.src
		}
		sk := newSkillShell(cfg, perms, sd, shellEnv)
		exts = append(exts, skills.New(skills.Options{Sources: []skills.Source{skills.Merge(srcs...)}, Rewrite: sk.rewrite}))
		skillOpts = sk.options()
	}
	if len(mcpServers) > 0 {
		ext := mcp.New(mcpOptions(cfg, mcpServers)) // agent 级：子 agent 也能用（dev-docs/reminders.md 第 18 条）
		mcpSt.attach(ext)
		exts = append(exts, ext)
	}

	opts := []kernel.Option{
		std.Defaults(std.With(exts...)),
		kernel.WithModel(provider.ModelRef{Provider: p, Model: cfg.Model.Name, Params: ModelParams(cfg.Model.Effort)}),
		kernel.WithStore(st),
		kernel.WithStorePolicy(kernel.StoreStrict), // 落盘失败就让这一轮失败，不然 Resume 回来的会话会缺内容
		kernel.WithLogger(slog.New(mcpLogHandler{slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}), mcpSt})),
		kernel.WithLimits(kernel.Limits{MaxSteps: 200}),
		kernel.WithTool(fs.Read(ws, cfg.Images)),
		kernel.WithTool(fs.Write(ws)),
		kernel.WithTool(fs.Edit(ws)),
		kernel.WithTool(search.Glob(ws)),
		kernel.WithTool(search.Grep(ws)),
		kernel.WithTool(plan.TodoWrite()),
		kernel.WithTool(plan.AskUserQuestion()),
		kernel.WithTool(plan.ExitPlanMode()),
		kernel.WithTool(web.Fetch(miniModel(cfg, p), nil)),
		kernel.WithTool(web.Search()),
		ws.PromptHook(),
		kernel.WithCommand(mcpCommand(cfg, mcpSt)),
	}
	if cfg.Images.Enabled() { // 图片按 images 处理：工具结果的图走 PostToolUse，MCP prompt 的图走 UserPromptSubmit
		opts = append(opts, imageHook(cfg.Images), imagePromptHook(cfg.Images))
	}
	opts = append(append(opts, agentOpts...), skillOpts...)
	if cfg.EnableBash {
		sh := shell.NewManager(cfg.Workdir, cfg.ExtraDirs...)
		sh.Env = shellEnv
		opts = append(opts, kernel.WithTool(sh.Bash()), kernel.WithTool(sh.BashOutput()), kernel.WithTool(sh.KillShell()), sh.SessionEndHook())
	}
	opts = append(opts, caps...)
	opts = append(opts, sessOpts...)
	opts = append(opts, promptOptions(cfg)...)
	opts = append(opts, permOpts...)
	ag, err := kernel.New(append(opts, extra...)...)
	if err != nil {
		return nil, err
	}
	mcpSt.started.Store(true)
	a := &Agent{Agent: ag, cfg: cfg, permissions: perms, ws: ws, prov: p, skills: sd, mcp: mcpSt, plugins: plugins.info, agents: agentInfos(subOpts.Defs, custom),
		modelName: cfg.Model.Name, modelEffort: cfg.Model.Effort}
	if main.def.Name != "" {
		// 主 agent 照常装好再套一层：提示词、工具、模型换掉，其余路径一概不改。
		// subagent 装在这一层：它把定义和模型选项存在 agent 级状态里，Derive 出来的 agent 看不到父 agent 的状态；
		// 定义里没写 Agent 就不装，Tools 过滤对 Use 装进来的注册项不管用。
		var use []kernel.Extension
		if agentAllows(main.def, subagent.Name) {
			use = append(use, sa)
		}
		derived, err := ag.Derive(main.deriveOptions(cfg, p, use))
		if err != nil {
			_ = ag.Close(context.Background())
			return nil, err
		}
		a.parent, a.Agent, a.agentName = ag, derived, main.def.Name
		if ref := main.modelRef(cfg, p); ref != nil {
			a.modelName = ref.Model
			a.modelEffort = cmp.Or(main.effort, cfg.Model.Effort)
		}
	}
	if len(mcpServers) > 0 {
		if err := a.watchMCP(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// Close 关掉这个 agent；指定了主 agent 时连父 agent 一起关，MCP 连接这类扩展装在父 agent 上。
func (a *Agent) Close(ctx context.Context) error {
	err := a.Agent.Close(ctx)
	if a.parent != nil {
		err = errors.Join(err, a.parent.Close(ctx))
	}
	return err
}

// buildMainAgent 决定这次装配用哪个主 agent 并找到定义：会话标签里的名字没了照 CC 用默认的继续并警告，
// 显式给的（--agent、session/open）写错就报错，和 --model 写错一样早发现。
func buildMainAgent(cfg *config.Config, settingsAgent string, custom []customAgent) (mainAgent, error) {
	name, resumed := pickMainAgent(cfg, settingsAgent)
	if name == "" {
		return mainAgent{}, nil
	}
	m, err := findMainAgent(custom, name)
	switch {
	case err != nil && resumed:
		fmt.Fprintf(os.Stderr, "glados: this session was running agent %q, which is no longer available; using the default agent\n", name)
		return mainAgent{}, nil
	case err != nil:
		return mainAgent{}, err
	}
	return m, nil
}

// miniModel 是 WebFetch 提炼网页用的小模型：配置了 haiku 档就用它，否则用会话当前的模型。
func miniModel(cfg *config.Config, p provider.Provider) *provider.ModelRef {
	if m, ok := cfg.Model.Tiers["haiku"]; ok {
		return &provider.ModelRef{Provider: p, Model: m}
	}
	return nil
}

// SessionOptions 是每个会话（新建和 Resume）都要带的选项。
func SessionOptions(cfg *config.Config) []kernel.SessionOption {
	if cfg.Model.ContextWindow > 0 {
		return []kernel.SessionOption{kernel.SessionContextWindow(cfg.Model.ContextWindow)}
	}
	return nil
}
