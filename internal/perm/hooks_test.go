package perm

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
)

func TestHookMatcher(t *testing.T) {
	cases := []struct {
		m    string
		hits []string
		miss []string
	}{
		{"", []string{"Bash", "x"}, nil},
		{"*", []string{"Bash"}, nil},
		{"Edit|Write", []string{"Edit", "Write"}, []string{"NotebookEdit", "Edit|Write"}},
		{"Edit, Write", []string{"Write"}, []string{"Bash"}},
		{"Edit.*", []string{"Edit", "NotebookEdit"}, []string{"Write"}}, // 正则不锚定，和 Claude Code 一样
		{"^mcp__memory__.*", []string{"mcp__memory__save"}, []string{"Bash"}},
	}
	for _, c := range cases {
		match, err := hookMatcher(c.m)
		if err != nil {
			t.Fatalf("%q: %v", c.m, err)
		}
		for _, s := range c.hits {
			if match != nil && !match(s) {
				t.Errorf("%q should match %q", c.m, s)
			}
		}
		for _, s := range c.miss {
			if match == nil || match(s) {
				t.Errorf("%q should not match %q", c.m, s)
			}
		}
	}
	if _, err := hookMatcher("a("); err == nil {
		t.Error("bad regexp must fail")
	}
}

func writeSettings(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// fileHooks 读一份 settings.json 里的 hooks。
func fileHooks(t *testing.T, path string) []HookSource {
	t.Helper()
	l, w := LoadSettings([]SettingsFile{{Path: path}}, "", "")
	if len(w) > 0 {
		t.Fatal(w)
	}
	return l.Hooks
}

func TestNewHooks(t *testing.T) {
	policy := &Policy{Hooks: map[string][]json.RawMessage{
		"PreToolUse":   {json.RawMessage(`{"matcher":"*","hooks":[{"type":"command","command":"managed","timeout":150}]}`)},
		"Notification": {json.RawMessage(`{"matcher":"quota_auto_resume_fired","hooks":[{"type":"command","command":"n"}]}`)},
	}}
	user := writeSettings(t, `{"hooks":{
		"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"user"},{"type":"prompt","prompt":"x"}]}],
		"PermissionRequest":[{"hooks":[{"type":"command","command":"x"}]}],
		"Stop":[{"matcher":"ignored","hooks":[{"type":"command","command":"stop"}]}]}}`)
	b := &Broker{}
	h, warnings := NewHooks(policy, fileHooks(t, user), b)
	pre := h.events["PreToolUse"]
	if len(pre) != 2 || pre[0].command != "managed" || pre[1].command != "user" || pre[0].timeout != 150*time.Second || pre[1].timeout != 600*time.Second {
		t.Fatalf("PreToolUse hooks: %+v", pre)
	}
	if got := h.match("PreToolUse", "Write"); len(got) != 1 || got[0].command != "managed" {
		t.Errorf("Write matched %+v", got)
	}
	if got := h.match("Stop"); len(got) != 1 {
		t.Error("a matcher on Stop must be ignored")
	}
	if len(warnings) != 2 || !strings.Contains(strings.Join(warnings, "\n"), "PermissionRequest") {
		t.Errorf("warnings: %q", warnings)
	}
	if b.Notify == nil {
		t.Error("Notification hooks must hook into the broker")
	}

	policy.ManagedHooksOnly = true
	if h, _ := NewHooks(policy, fileHooks(t, user), &Broker{}); len(h.events["PreToolUse"]) != 1 || len(h.events["Stop"]) != 0 {
		t.Errorf("allowManagedHooksOnly must drop the user's hooks: %+v", h.events)
	}
}

// testHooks 用 sh 命令当 hook；dir 下的 <事件>.json 是 hook 收到的 stdin。
func testHooks(t *testing.T, hooks map[string]string) (*Hooks, *Broker, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := map[string]any{}
	for ev, cmd := range hooks {
		m, cmd, _ := strings.Cut(cmd, "=")
		cfg[ev] = []any{map[string]any{"matcher": m, "hooks": []any{map[string]any{"type": "command", "command": `cat > "` + dir + "/" + ev + `.json"; ` + cmd, "timeout": 5}}}}
	}
	raw, _ := json.Marshal(map[string]any{"hooks": cfg})
	modes := NewModes()
	b := &Broker{Modes: modes, Base: Base{Cwd: dir}, SessionsDir: filepath.Join(dir, "store")}
	h, w := NewHooks(&Policy{}, fileHooks(t, writeSettings(t, string(raw))), b)
	if len(w) > 0 {
		t.Fatal(w)
	}
	return h, b, dir
}

func stdinOf(t *testing.T, dir, event string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, event+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return m
}

func TestPreToolUseHook(t *testing.T) {
	ctx := context.Background()
	h, b, dir := testHooks(t, map[string]string{"PreToolUse": `Bash|Task=case "$(cat "$CLAUDE_PROJECT_DIR/PreToolUse.json")" in
		*rm*) echo "no rm" >&2; exit 2;;
		*Explore*) echo '{"hookSpecificOutput":{"permissionDecision":"allow","updatedInput":{"subagent_type":"Plan","prompt":"p"}}}';;
		*) exit 1;;
	esac`})
	child := kernel.HookEnv{SessionID: "child", Agent: "Explore", Path: []event.Hop{{Kind: "task", ID: "t1", SessionID: "root"}}}

	out, _ := h.preToolUse(ctx, kernel.PreToolUseInput{HookEnv: child, Call: message.ToolCallBlock{ID: "c1", Name: "Bash", Input: json.RawMessage(`{"command":"rm -rf x"}`)}})
	if out.Decision != kernel.Deny || out.Reason != "no rm" {
		t.Errorf("exit 2: %+v", out)
	}
	in := stdinOf(t, dir, "PreToolUse")
	if in["session_id"] != "root" || in["agent_id"] != "t1" || in["agent_type"] != "Explore" || in["tool_name"] != "Bash" || in["tool_use_id"] != "c1" || in["cwd"] != dir || in["hook_event_name"] != "PreToolUse" {
		t.Errorf("stdin: %v", in)
	}

	root := kernel.HookEnv{SessionID: "root"}
	out, _ = h.preToolUse(ctx, kernel.PreToolUseInput{HookEnv: root, Call: message.ToolCallBlock{ID: "c2", Name: "subagent", Input: json.RawMessage(`{"agent_type":"Explore","prompt":"p"}`)}})
	if out.Decision != kernel.Allow || string(out.UpdatedInput) != `{"agent_type":"Plan","prompt":"p"}` {
		t.Errorf("allow with updatedInput on Agent, matched by the old name Task: %+v %s", out, out.UpdatedInput)
	}
	if in := stdinOf(t, dir, "PreToolUse"); in["tool_name"] != "Agent" || in["tool_input"].(map[string]any)["subagent_type"] != "Explore" {
		t.Errorf("Agent must reach the hook under Claude Code names: %v", in)
	}
	req := kernel.ApprovalRequest{HookEnv: root, Call: kernel.ToolCallView{CallID: "c2", Name: "subagent"}}
	if dec, _ := b.Approve(ctx, req); dec.Verdict != kernel.VerdictApprove {
		t.Errorf("the broker must approve a call the hook allowed: %+v", dec)
	}
	if dec, _ := b.Approve(ctx, req); dec.Verdict == kernel.VerdictApprove {
		t.Error("a hook's allow is used once")
	}
	_, _ = h.preToolUse(ctx, kernel.PreToolUseInput{HookEnv: root, Call: message.ToolCallBlock{ID: "c3", Name: "subagent", Input: json.RawMessage(`{"agent_type":"Explore"}`)}})
	req.Call.CallID, req.Rules = "c3", []kernel.MatchedRule{{ID: "agent:managed:ask:0", Action: kernel.RuleAsk, Scope: "agent"}}
	if dec, _ := b.Approve(ctx, req); dec.Verdict == kernel.VerdictApprove {
		t.Error("a managed ask rule still asks")
	}

	out, _ = h.preToolUse(ctx, kernel.PreToolUseInput{HookEnv: root, Call: message.ToolCallBlock{ID: "c4", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)}})
	if out.Decision != kernel.NoDecision {
		t.Errorf("other exit codes do not block: %+v", out)
	}
	if out, _ := h.preToolUse(ctx, kernel.PreToolUseInput{HookEnv: root, Call: message.ToolCallBlock{ID: "c5", Name: "Read"}}); out.Decision != kernel.NoDecision {
		t.Errorf("Read is not matched: %+v", out)
	}
}

func TestPromptAndStopHooks(t *testing.T) {
	ctx := context.Background()
	h, _, dir := testHooks(t, map[string]string{
		"UserPromptSubmit": `=case "$(cat "$CLAUDE_PROJECT_DIR/UserPromptSubmit.json")" in *secret*) echo "has a secret" >&2; exit 2;; esac; echo "today is Monday"`,
		"Stop":             `=echo "run the tests first" >&2; exit 2`,
		"PostToolBatch":    `=echo '{"continue":false,"stopReason":"network down"}'`,
	})
	env := kernel.HookEnv{SessionID: "root"}
	in := kernel.UserPromptSubmitInput{HookEnv: env, Inputs: []kernel.PromptInput{
		{ID: "a", Text: "hello", Origin: message.Origin{Kind: message.OriginHuman}},
		{ID: "b", Text: "my secret", Origin: message.Origin{Kind: message.OriginHuman}},
	}}
	out, _ := h.userPromptSubmit(ctx, in)
	if strings.Join(out.BlockIDs, ",") != "b" || out.Reason != "has a secret" || out.AdditionalContext != "today is Monday" {
		t.Errorf("prompt: %+v", out)
	}
	in.Inputs = []kernel.PromptInput{{ID: "c", Text: "secret", Origin: message.Origin{Kind: message.OriginTask}}}
	if out, _ := h.userPromptSubmit(ctx, in); len(out.BlockIDs) != 0 {
		t.Errorf("task notifications are not prompts: %+v", out)
	}

	st, _ := h.stop(ctx, kernel.StopInput{HookEnv: env, LastAssistantText: "done"})
	if !st.Continue || st.Reason != "Stop hook feedback:\nrun the tests first" {
		t.Errorf("stop: %+v", st)
	}
	if in := stdinOf(t, dir, "Stop"); in["last_assistant_message"] != "done" || in["stop_hook_active"] != false {
		t.Errorf("stop stdin: %v", in)
	}

	batch, _ := h.postToolBatch(ctx, kernel.PostToolBatchInput{HookEnv: env,
		Calls:   []message.ToolCallBlock{{ID: "c1", Name: "Read", Input: json.RawMessage(`{"file_path":"a"}`)}},
		Results: []message.ToolResultBlock{{CallID: "c1", Content: message.Content{&message.TextBlock{Text: "1\tx"}}}}})
	if !batch.Halt || batch.SystemMessage != "network down" {
		t.Errorf("continue false: %+v", batch)
	}
	calls := stdinOf(t, dir, "PostToolBatch")["tool_calls"].([]any)
	if c := calls[0].(map[string]any); c["tool_name"] != "Read" || c["tool_response"] != "1\tx" {
		t.Errorf("batch stdin: %v", calls)
	}
}

func TestHookRun(t *testing.T) {
	dir := t.TempDir()
	h := &Hooks{broker: &Broker{Base: Base{Cwd: dir}}, Env: []string{"GLADOS_HOOK_TEST=yes"}}
	count := filepath.Join(dir, "count")
	same := hookCmd{command: `echo x >> "` + count + `"; echo "$GLADOS_HOOK_TEST"`, timeout: 5 * time.Second}
	slow := hookCmd{command: "sleep 5", timeout: 200 * time.Millisecond}
	start := time.Now()
	rs := h.run(context.Background(), "PreToolUse", []hookCmd{same, slow, same}, map[string]any{})
	if time.Since(start) > 3*time.Second {
		t.Error("a hook past its timeout must be killed")
	}
	if len(rs) != 2 || rs[0].code != 0 || rs[0].stdout != "yes" || rs[1].code != -1 {
		t.Errorf("results: %+v", rs)
	}
	if raw, _ := os.ReadFile(count); string(raw) != "x\n" {
		t.Errorf("the same command must run once, ran %q", raw)
	}
}
