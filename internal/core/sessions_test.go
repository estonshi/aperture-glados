package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

func TestSessionsAndFork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := testConfig(t)
	cfg.SessionID = "ses_given"
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, textSteps("one"), textSteps("two"))
	ag, err := Build(cfg, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close(ctx)

	empty, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id := empty.Info().SessionID; id != "ses_given" {
		t.Errorf("--session-id gave %s", id)
	}
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close(ctx)
	for _, text := range []string{"first question\nmore", "second"} {
		for _, err := range sess.Run(ctx, kernel.Text(text)) {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	list, err := ag.Sessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != sess.Info().SessionID || list[0].Title != "first question" || list[0].Updated.IsZero() {
		t.Fatalf("sessions %+v (the session nobody talked to is left out)", list)
	}

	id := sess.Info().SessionID
	if err := os.WriteFile(filepath.Join(cfg.SessionsDir(), id+".allow.json"), []byte(`["Edit(./**)"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := len(sess.Messages())
	if err := sess.Close(ctx); err != nil {
		t.Fatal(err)
	}
	fork, err := ag.ResumeFork(ctx, id, "")
	if err != nil {
		t.Fatal(err)
	}
	defer fork.Close(ctx)
	b, err := os.ReadFile(filepath.Join(cfg.SessionsDir(), fork.Info().SessionID+".allow.json"))
	if err != nil || string(b) != `["Edit(./**)"]` {
		t.Errorf("the fork's always-allow rules: %s %v", b, err)
	}
	if got := fork.Info().Labels; got[labelTitle] != "first question" || got[labelCwd] != cfg.Workdir {
		t.Errorf("fork labels %v", got)
	}
	if len(fork.Messages()) != lines {
		t.Errorf("the fork has %d lines, the source %d", len(fork.Messages()), lines)
	}
	if fork.Info().SessionID == id {
		t.Error("the fork reused the source's id")
	}

	if _, err := Build(cfg); err == nil {
		t.Error("reusing a session id should fail") // ses_given 已经存过
	}
}
