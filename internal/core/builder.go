package core

import (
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
	subOpts, agentOpts, w := subagentOptions(cfg, p, custom)
	sd, w2 := skillDirs(cfg)
	for _, w := range slices.Concat(warnings, w, w2) {
		fmt.Fprintf(os.Stderr, "glados: %s\n", w)
	}
	sd = append(sd, plugins.skills...)
	mem := newMemStore(cfg)
	exts := []kernel.Extension{
		subagent.New(subOpts),
		memory.New(memory.Options{Instructions: instructionFiles{cfg}, Store: mem, ScopeFunc: mem.scope}),
	}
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
		kernel.WithTool(fs.Read(ws)),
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
	a := &Agent{Agent: ag, cfg: cfg, permissions: perms, ws: ws, prov: p, skills: sd, mcp: mcpSt, plugins: plugins.info, agents: agentInfos(subOpts.Defs, custom)}
	if len(mcpServers) > 0 {
		if err := a.watchMCP(); err != nil {
			return nil, err
		}
	}
	return a, nil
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
