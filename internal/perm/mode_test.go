package perm

import (
	"context"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"

	"github.com/estonshi/aperture-glados/internal/tools/fs"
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
		{"Read", `{"file_path":"/elsewhere/a"}`}, {"Write", `{"file_path":"../a"}`},
	}
	want := map[Mode][]string{
		//                 Read     Write    Bash    Bash+rm  WebFetch subagent mcp     Ask    ExitPlan ReadOut WriteOut
		Default:     {"allow", "ask", "ask", "ask", "ask", "allow", "ask", "ask", "deny", "allow", "ask"},
		AcceptEdits: {"allow", "allow", "ask", "ask", "ask", "allow", "ask", "ask", "deny", "allow", "ask"},
		Plan:        {"allow", "deny", "deny", "deny", "ask", "allow", "deny", "ask", "ask", "allow", "deny"},
		Bypass:      {"allow", "allow", "allow", "allow", "allow", "allow", "allow", "ask", "deny", "allow", "allow"},
		Rules:       {"allow", "allow", "allow", "deny", "allow", "allow", "allow", "ask", "deny", "allow", "ask"},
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
		func(ctx context.Context, tc *kernel.ToolContext, in json.RawMessage) (kernel.ToolResult, error) {
			writes++
			return kernel.TextResult("ok"), nil
		})
	steps := func(id string) [][]providertest.Step {
		return [][]providertest.Step{toolSteps(id, "Write", `{"file_path":"a.txt"}`), textSteps("ok")}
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
	modes.Roots = []string{"/repo"}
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

// 真内核 + 真 fs.Write：acceptEdits 下工作区里直接写，工作区外要问人，批准后两边都写出来。
func TestAcceptEditsOutsideAsks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	ws, err := fs.NewWorkspace(dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeIn := func(file, content string) string {
		b, err := json.Marshal(map[string]string{"file_path": file, "content": content})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	inside := filepath.Join(dir, "inside.txt")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolSteps("w1", "Write", writeIn("inside.txt", "in")),
		toolSteps("w2", "Write", writeIn(outside, "out")),
		textSteps("ok"))
	var asked []string
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}), kernel.WithTool(fs.Write(ws)),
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
	modes.Roots = []string{dir}
	if err := modes.Set(sess, AcceptEdits); err != nil {
		t.Fatal(err)
	}
	for _, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(asked, ",") != "w2" {
		t.Errorf("asked %v, want only w2", asked)
	}
	for p, want := range map[string]string{inside: "in", outside: "out"} {
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", p, b, err, want)
		}
	}
}
