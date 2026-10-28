package potat

import (
	"context"
	"iter"

	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/core"
)

// Agent 包着 *kernel.Agent，宿主层通过它建会话，看不到 potatOS 类型。
type Agent struct {
	ag  *kernel.Agent
	cfg *config.Config
}

func New(cfg *config.Config) (*Agent, error) { return newAgent(cfg) }

// newAgent 的 extra 只给测试换模型用。
func newAgent(cfg *config.Config, extra ...kernel.Option) (*Agent, error) {
	ag, err := core.Build(cfg, extra...)
	if err != nil {
		return nil, err
	}
	return &Agent{ag: ag, cfg: cfg}, nil
}

func (a *Agent) NewSession(ctx context.Context) (*Session, error) {
	s, err := a.ag.NewSession(ctx, core.SessionOptions(a.cfg)...)
	if err != nil {
		return nil, err
	}
	return &Session{s: s}, nil
}

func (a *Agent) Close(ctx context.Context) error { return a.ag.Close(ctx) }

type Session struct {
	s *kernel.Session
}

func (s *Session) ID() string { return s.s.Info().SessionID }

// RunCancelable 给 -p 用：提前结束迭代或 ctx 取消会停掉这一轮；REPL 和 stdio 不用它（dev-docs/07-cli.md §7.1）。
func (s *Session) RunCancelable(ctx context.Context, text string) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		for ev, err := range s.s.RunCancelable(ctx, kernel.Text(text)) {
			if err != nil {
				yield(Event{}, err)
				return
			}
			if !yield(fromEvent(ev), nil) {
				return
			}
		}
	}
}
