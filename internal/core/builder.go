package core

import (
	"log/slog"
	"os"

	"github.com/estonshi/aperture-potatos/ext/subagent"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/std"
	"github.com/estonshi/aperture-potatos/store/jsonl"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/tools/compat"
	"github.com/estonshi/aperture-glados/internal/tools/fs"
	"github.com/estonshi/aperture-glados/internal/tools/plan"
	"github.com/estonshi/aperture-glados/internal/tools/search"
	"github.com/estonshi/aperture-glados/internal/tools/shell"
)

// Build 装配 agent；extra 排在最后。审批 Broker、skills / memory / MCP 分别在 M3、M6 加。
func Build(cfg *config.Config, extra ...kernel.Option) (*kernel.Agent, error) {
	p, err := NewProvider(cfg.Model)
	if err != nil {
		return nil, err
	}
	return BuildWithProvider(cfg, p, extra...)
}

// BuildWithProvider 让测试换上脚本化的 provider，主循环和子 agent 的档都用它，且都经过 compat 改名。
func BuildWithProvider(cfg *config.Config, p provider.Provider, extra ...kernel.Option) (*kernel.Agent, error) {
	p = compat.Wrap(p)
	caps, err := capabilityOptions()
	if err != nil {
		return nil, err
	}
	ws, err := fs.NewWorkspace(cfg.Workdir, cfg.SessionsDir())
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.SessionsDir(), 0o700); err != nil {
		return nil, err
	}

	opts := []kernel.Option{
		std.Defaults(std.With(subagent.New(subagentOptions(cfg, p)))),
		kernel.WithModel(provider.ModelRef{Provider: p, Model: cfg.Model.Name}),
		kernel.WithStore(jsonl.New(cfg.SessionsDir())),
		kernel.WithStorePolicy(kernel.StoreStrict), // 落盘失败就让这一轮失败，不然 Resume 回来的会话会缺内容
		kernel.WithLogger(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))),
		kernel.WithLimits(kernel.Limits{MaxSteps: 200}),
		kernel.WithTool(fs.Read(ws)),
		kernel.WithTool(fs.Write(ws)),
		kernel.WithTool(fs.Edit(ws)),
		kernel.WithTool(search.Glob(ws)),
		kernel.WithTool(search.Grep(ws)),
		kernel.WithTool(plan.TodoWrite()),
		kernel.WithTool(plan.AskUserQuestion()),
		kernel.WithTool(plan.ExitPlanMode()),
		ws.PromptHook(),
	}
	if cfg.EnableBash {
		sh := shell.NewManager(cfg.Workdir)
		opts = append(opts, kernel.WithTool(sh.Bash()), kernel.WithTool(sh.BashOutput()), kernel.WithTool(sh.KillShell()), sh.SessionEndHook())
	}
	opts = append(opts, caps...)
	opts = append(opts, promptOptions(cfg)...)
	return kernel.New(append(opts, extra...)...)
}

// SessionOptions 是每个会话（新建和 Resume）都要带的选项。
func SessionOptions(cfg *config.Config) []kernel.SessionOption {
	if cfg.Model.ContextWindow > 0 {
		return []kernel.SessionOption{kernel.SessionContextWindow(cfg.Model.ContextWindow)}
	}
	return nil
}
