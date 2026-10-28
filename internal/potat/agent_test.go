package potat

import (
	"context"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"

	"github.com/estonshi/aperture-glados/internal/config"
)

func TestSessionRunCancelable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg, err := config.Load(config.Flags{Workdir: t.TempDir(), ConfigDir: t.TempDir()}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.PolicyPaths = nil // 不读本机的公司策略
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, textSteps("hello"))
	ag, err := newAgent(cfg, nil, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ag.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ID() == "" {
		t.Error("empty session id")
	}
	var text string
	var done *TurnCompleted
	for ev, err := range sess.RunCancelable(ctx, "hi") {
		if err != nil {
			t.Fatal(err)
		}
		switch d := ev.Data.(type) {
		case *MessageDelta:
			text += d.Text
		case *TurnCompleted:
			done = d
		}
	}
	if text != "hello" || done == nil || done.Outcome != OutcomeCompleted {
		t.Errorf("text %q, turn.completed %+v", text, done)
	}
}
