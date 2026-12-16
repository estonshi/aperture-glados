package perm

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

// 配置写明的 ask 规则照 CC 先于任何 allow：模式自带的、配置的、「本会话总是允许」的都盖不过，bypass 也问；deny 照旧先拦。
func TestAskRulesBeatAllow(t *testing.T) {
	var agent []kernel.ApprovalRule
	for i, r := range []struct {
		action kernel.RuleAction
		rule   string
	}{{kernel.RuleAsk, "Read(./.env)"}, {kernel.RuleAsk, "Grep"}, {kernel.RuleAsk, "Bash(git push:*)"}, {kernel.RuleAsk, "Edit(src/**)"},
		{kernel.RuleAllow, "Bash"}, {kernel.RuleDeny, "Read(./secret)"}} {
		parsed, err := ParseRule("agent:test:"+string(r.action)+":"+string(rune('a'+i)), r.rule, r.action, base)
		if err != nil {
			t.Fatal(err)
		}
		agent = append(agent, parsed...)
	}
	calls := [][3]string{
		{"c0", "Read", `{"file_path":"/repo/secret"}`},
		{"c1", "Read", `{"file_path":"/repo/.env"}`},
		{"c2", "Read", `{"file_path":"/repo/a.txt"}`},
		{"c3", "Grep", `{"pattern":"x"}`},
		{"c4", "Bash", `{"command":"git push origin main"}`},
		{"c5", "Bash", `{"command":"ls"}`},
		{"c6", "Edit", `{"file_path":"/repo/src/a.go"}`},
		{"c7", "Edit", `{"file_path":"/repo/b.go"}`},
		{"c8", "Read", `{"file_path":"/repo/.env"}`},
	}
	for mode, want := range map[Mode]string{
		Default:     "c1,c3,c4,c6,c7,c8",
		AcceptEdits: "c1,c3,c4,c6,c8",
		Bypass:      "c1,c3,c4,c6,c8",
	} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var mu sync.Mutex
			var asked []string
			modes := NewModes()
			modes.Roots = []string{"/repo"}
			b := &Broker{Modes: modes, Base: base, SessionsDir: t.TempDir(), Ask: func(_ context.Context, q Question) (Answer, error) {
				mu.Lock()
				defer mu.Unlock()
				asked = append(asked, q.CallID)
				return Answer{Option: "allow_always"}, nil
			}}
			var steps [][]providertest.Step
			for _, c := range calls {
				steps = append(steps, toolSteps(c[0], c[1], c[2]))
			}
			sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, append(steps, textSteps("done"))...)
			opts := []kernel.Option{kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}), kernel.WithApprover(b.Approve), kernel.WithApprovalRules(agent...)}
			for _, name := range []string{"Read", "Grep", "Bash", "Edit"} {
				opts = append(opts, kernel.WithTool(kernel.NewTool(kernel.ToolSpec{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)},
					func(context.Context, *kernel.ToolContext, json.RawMessage) (kernel.ToolResult, error) {
						return kernel.TextResult("ok"), nil
					})))
			}
			ag, err := kernel.New(append(opts, AskRules(agent)...)...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ag.Close(ctx) }()
			sess, err := ag.NewSession(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := modes.Set(sess, mode); err != nil {
				t.Fatal(err)
			}
			if err := b.Track(sess); err != nil {
				t.Fatal(err)
			}
			for _, err := range sess.Run(ctx, kernel.Text("go")) {
				if err != nil {
					t.Fatal(err)
				}
			}
			if got := strings.Join(asked, ","); got != want {
				t.Errorf("asked %s, want %s", got, want)
			}
		})
	}
}

// skill 正文里的 !`命令` 不能问人：命中 ask 规则就算要审批，配置的 allow 盖不过。
func TestVerdictAskBeatsAllow(t *testing.T) {
	var agent []kernel.ApprovalRule
	for i, r := range []string{"Bash", "Bash(git push:*)"} {
		action := []kernel.RuleAction{kernel.RuleAllow, kernel.RuleAsk}[i]
		parsed, err := ParseRule("agent:test:"+string(action), r, action, base)
		if err != nil {
			t.Fatal(err)
		}
		agent = append(agent, parsed...)
	}
	b := &Broker{Base: base}
	for cmd, want := range map[string]kernel.RuleAction{"git push": kernel.RuleAsk, "ls": kernel.RuleAllow} {
		in, _ := json.Marshal(map[string]string{"command": cmd})
		if got := b.Verdict("s", agent, nil, kernel.ToolCallView{Name: "Bash", Input: in}); got != want {
			t.Errorf("%s: %s, want %s", cmd, got, want)
		}
	}
}
