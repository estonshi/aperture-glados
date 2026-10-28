package perm

import (
	"context"
	"encoding/json"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

// decide 照内核的优先级算结果：deny > allow > ask，没有规则命中就是放行。
func decide(rules []kernel.ApprovalRule, name, input string) string {
	var deny, allow, ask bool
	for _, r := range rules {
		if ok, _ := path.Match(r.Tool, name); !ok {
			continue
		}
		if r.Match != nil && !r.Match(kernel.ToolCallView{Name: name, Input: json.RawMessage(input)}) {
			continue
		}
		switch r.Action {
		case kernel.RuleDeny:
			deny = true
		case kernel.RuleAllow:
			allow = true
		case kernel.RuleAsk:
			ask = true
		}
	}
	switch {
	case deny:
		return "deny"
	case allow:
		return "allow"
	case ask:
		return "ask"
	}
	return "allow"
}

func TestModeRules(t *testing.T) {
	calls := []struct{ tool, input string }{
		{"Read", `{"file_path":"a"}`}, {"Write", `{"file_path":"a"}`}, {"Bash", `{"command":"ls"}`}, {"Bash", `{"command":"ls && rm -rf x"}`},
		{"WebFetch", `{}`}, {"subagent", `{}`}, {"mcp__github__x", `{}`}, {"AskUserQuestion", `{}`}, {"ExitPlanMode", `{}`},
	}
	want := map[Mode][]string{
		//                 Read     Write    Bash    Bash+rm  WebFetch subagent mcp     Ask    ExitPlan
		Default:     {"allow", "ask", "ask", "ask", "ask", "allow", "ask", "ask", "deny"},
		AcceptEdits: {"allow", "allow", "ask", "ask", "ask", "allow", "ask", "ask", "deny"},
		Plan:        {"allow", "deny", "deny", "deny", "ask", "allow", "deny", "ask", "ask"},
		Bypass:      {"allow", "allow", "allow", "allow", "allow", "allow", "allow", "ask", "deny"},
		Rules:       {"allow", "allow", "allow", "deny", "allow", "allow", "allow", "ask", "deny"},
	}
	for mode, row := range want {
		rules := modeRules(mode, []string{"/repo"})
		for i, c := range calls {
			if got := decide(rules, c.tool, c.input); got != row[i] {
				t.Errorf("%s: %s %s = %s, want %s", mode, c.tool, c.input, got, row[i])
			}
		}
		seen := map[string]bool{}
		for _, r := range rules {
			if seen[r.ID] || !strings.HasPrefix(r.ID, "sess:mode:"+string(mode)+":") {
				t.Errorf("%s: bad or duplicate id %s", mode, r.ID)
			}
			seen[r.ID] = true
		}
	}
	for _, r := range modeRules(Rules, nil) {
		if strings.HasSuffix(r.ID, "no-rm") && !strings.Contains(r.Reason, "trash") {
			t.Errorf("the rm rule should point to the trash: %q", r.Reason)
		}
	}
	if _, err := ParseMode("auto"); err == nil {
		t.Error("auto is not a mode")
	}
}

// 真内核里切模式：新规则从下一次 gate 生效，退出 plan 回到之前的模式。
func TestModeSwitching(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var asked []string
	writes := 0
	write := kernel.NewTool(kernel.ToolSpec{Name: "Write", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, tc *kernel.ToolContext, in struct{}) (kernel.ToolResult, error) {
			writes++
			return kernel.TextResult("ok"), nil
		})
	steps := func(id string) [][]providertest.Step {
		return [][]providertest.Step{toolSteps(id, "Write", `{}`), textSteps("ok")}
	}
	var scripts [][]providertest.Step
	for _, id := range []string{"w1", "w2", "w3", "w4"} {
		scripts = append(scripts, steps(id)...)
	}
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, scripts...)
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}), kernel.WithTool(write),
		kernel.WithApprover(func(ctx context.Context, req kernel.ApprovalRequest) (kernel.ApprovalDecision, error) {
			asked = append(asked, req.Call.CallID)
			return kernel.ApprovalDecision{Verdict: kernel.VerdictApprove}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	modes := NewModes()
	modes.DisableBypass = true
	turn := func() {
		for _, err := range sess.Run(ctx, kernel.Text("go")) {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := modes.Set(sess, Default); err != nil {
		t.Fatal(err)
	}
	turn() // w1：default 下写文件要问
	if err := modes.Set(sess, AcceptEdits); err != nil {
		t.Fatal(err)
	}
	turn() // w2：acceptEdits 直接放行
	if err := modes.Set(sess, Plan); err != nil {
		t.Fatal(err)
	}
	turn() // w3：plan 下拒绝
	if err := modes.LeavePlan(sess); err != nil || modes.Get(sess.Info().SessionID) != AcceptEdits {
		t.Fatalf("leave plan: %v, mode %s", err, modes.Get(sess.Info().SessionID))
	}
	turn() // w4：回到 acceptEdits
	if strings.Join(asked, ",") != "w1" || writes != 3 {
		t.Errorf("asked %v, writes %d", asked, writes)
	}
	if err := modes.Set(sess, Bypass); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("bypass should be refused: %v", err)
	}
	if n := len(sess.ApprovalRules()); n != len(modeRules(AcceptEdits, nil)) {
		t.Errorf("old mode rules not removed: %d rules", n)
	}
}
