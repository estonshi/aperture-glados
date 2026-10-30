package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

func toolNames(req *provider.Request) []string {
	var names []string
	for _, td := range req.Tools {
		names = append(names, td.Name)
	}
	return names
}

func schemaOf(req *provider.Request, name string) string {
	for _, td := range req.Tools {
		if td.Name == name {
			return string(td.InputSchema)
		}
	}
	return ""
}

// 模型看到和调用的都是 Claude Code 的 Agent / subagent_type / run_in_background，子会话用档里的模型和调用给的强度。
func TestAgentThroughCompat(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := testConfig(t)
	cfg.EnableBash = true
	cfg.Model.Tiers = map[string]string{"haiku": "m-haiku", "opus": "m-opus"}
	if err := os.WriteFile(filepath.Join(cfg.Workdir, "notes.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("p1", "Agent", `{"subagent_type":"Explore","description":"read notes","prompt":"Read notes.txt","model":"mini","effort":"low"}`),
		toolCallSteps("k1", "Read", `{"file_path":"notes.txt"}`),
		textSteps("notes.txt says alpha"),
		textSteps("done"))
	ag, err := BuildWithProvider(cfg, sp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	outcome := ""
	for ev, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := ev.Data.(*event.TurnCompleted); ok && len(ev.Path) == 0 {
			outcome = d.Outcome
		}
	}
	reqs := sp.Requests()
	if outcome != "completed" || len(reqs) != 4 {
		t.Fatalf("outcome %q after %d requests", outcome, len(reqs))
	}

	main := reqs[0]
	names := toolNames(main)
	if !slices.Contains(names, "Agent") || slices.Contains(names, "subagent") {
		t.Errorf("main tools: %v", names)
	}
	agentSchema := schemaOf(main, "Agent")
	for _, want := range []string{`"subagent_type"`, `"run_in_background"`, `"mini"`, `"grand"`, `"inherit"`, `"xhigh"`, "Explore", "Plan", "general-purpose"} {
		if !strings.Contains(agentSchema, want) && !strings.Contains(main.Tools[slices.Index(names, "Agent")].Description, want) {
			t.Errorf("Agent definition lacks %s", want)
		}
	}
	// 分档说明只列配了的档，模型看不到 Claude 的别名和具体模型名。
	sys := systemText(main)
	if !strings.Contains(sys, "- mini: fast and cheap") || !strings.Contains(sys, "- grand: hard problems") || strings.Contains(sys, "- standard") {
		t.Errorf("tier note: %s", sys)
	}
	for _, leak := range []string{"haiku", "opus", "m-haiku", `"sonnet"`} {
		if strings.Contains(sys, leak) || strings.Contains(agentSchema, leak) {
			t.Errorf("the model sees %q", leak)
		}
	}
	if strings.Contains(agentSchema, `"agent_type"`) || !strings.Contains(schemaOf(main, "Bash"), `"run_in_background"`) {
		t.Errorf("kernel field names leaked: Agent %s / Bash %s", agentSchema, schemaOf(main, "Bash"))
	}

	child := reqs[1]
	if child.Model != "m-haiku" || child.Params.Reasoning.Effort != "low" {
		t.Errorf("child model %q effort %q", child.Model, child.Params.Reasoning.Effort)
	}
	for _, n := range toolNames(child) {
		if !slices.Contains([]string{"Read", "Glob", "Grep", "WebFetch", "WebSearch", "ask_parent"}, n) {
			t.Errorf("Explore got tool %s", n)
		}
	}

	var sentCall *message.ToolCallBlock
	for _, m := range reqs[3].Messages {
		for _, b := range m.Content {
			if c, ok := b.(*message.ToolCallBlock); ok && c.ID == "p1" {
				sentCall = c
			}
		}
	}
	if sentCall == nil || sentCall.Name != "Agent" || !strings.Contains(string(sentCall.Input), `"subagent_type":"Explore"`) {
		t.Errorf("history sent back to the model: %+v", sentCall)
	}
}

// 子 agent 改的文件记到根会话、发起这一轮的那条消息下，回滚那条消息时能一起退。
func TestSubagentSnapshotUnderRootMessage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := testConfig(t)
	cfg.PermissionMode = "acceptEdits" // default 下写文件要审批，测试里没人批
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("p1", "Agent", `{"subagent_type":"general-purpose","description":"write","prompt":"Create made.txt"}`),
		toolCallSteps("k1", "Write", `{"file_path":"made.txt","content":"x\n"}`),
		textSteps("created"),
		textSteps("done"))
	ag, err := BuildWithProvider(cfg, sp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range sess.Run(ctx, kernel.Text("go"), kernel.WithMetadata(map[string]string{"uuid": "m1"})) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.Workdir, "made.txt")); err != nil {
		t.Fatal("subagent did not write the file")
	}
	idx, err := os.ReadFile(filepath.Join(cfg.SessionsDir(), sess.Info().SessionID+".files", "m1", "index.json"))
	if err != nil {
		t.Fatalf("no snapshot under the root session's message: %v", err)
	}
	var parsed struct {
		Files []struct {
			Path    string `json:"path"`
			Existed bool   `json:"existed"`
		} `json:"files"`
	}
	if err := json.Unmarshal(idx, &parsed); err != nil || len(parsed.Files) != 1 || parsed.Files[0].Path != filepath.Join(cfg.Workdir, "made.txt") || parsed.Files[0].Existed {
		t.Errorf("snapshot index: %s", idx)
	}
}

// 托管设置在装配时生效：defaultMode、禁用 bypass、env 并入进程、Grep 不把 Read 规则挡住的文件内容漏出来。
func TestManagedPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := testConfig(t)
	policy := filepath.Join(t.TempDir(), "managed.json")
	if err := os.WriteFile(policy, []byte(`{"permissions":{"deny":["Read(**/.env)"],"defaultMode":"acceptEdits","disableBypassPermissionsMode":"disable"},
		"env":{"GLADOS_TEST_MANAGED":"on"},"companyAnnouncements":["hello"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.PolicyPaths = []string{policy}
	if err := os.WriteFile(filepath.Join(cfg.Workdir, ".env"), []byte("SECRET=needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Workdir, "app.go"), []byte("// needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GLADOS_TEST_MANAGED", "off")

	bypass := *cfg
	bypass.PermissionMode = "bypassPermissions"
	if _, err := BuildWithProvider(&bypass, providertest.NewScriptProvider(provider.APIAnthropicMessages)); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("bypass must be refused: %v", err)
	}

	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("g1", "Grep", `{"pattern":"needle","output_mode":"content"}`),
		toolCallSteps("r1", "Read", `{"file_path":".env"}`),
		toolCallSteps("w1", "Write", `{"file_path":"new.txt","content":"x"}`),
		textSteps("done"))
	ag, err := BuildWithProvider(cfg, sp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	if os.Getenv("GLADOS_TEST_MANAGED") != "on" || strings.Join(ag.Announcements(), "") != "hello" {
		t.Errorf("env %q announcements %v", os.Getenv("GLADOS_TEST_MANAGED"), ag.Announcements())
	}
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ag.SetMode(sess, "bypassPermissions"); err == nil {
		t.Error("switching to bypass must be refused too")
	}
	for _, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
	}
	results := map[string]string{}
	for _, m := range sp.Requests()[3].Messages {
		for _, b := range m.Content {
			if r, ok := b.(*message.ToolResultBlock); ok {
				results[r.CallID] = string(r.Outcome) + ": " + (message.Message{Content: r.Content}).Text()
			}
		}
	}
	if !strings.Contains(results["g1"], "app.go:1:") || strings.Contains(results["g1"], "SECRET") {
		t.Errorf("grep leaked a denied file: %q", results["g1"])
	}
	if !strings.HasPrefix(results["r1"], "denied") || !strings.Contains(results["r1"], "organization") {
		t.Errorf("read of .env: %q", results["r1"])
	}
	if !strings.HasPrefix(results["w1"], "success") {
		t.Errorf("defaultMode acceptEdits should let Write run: %q", results["w1"])
	}
}

// settings.json 的 hook 在装配时接上：allow 免掉 default 模式的审批、退出码 2 拦下调用、UserPromptSubmit 的输出进上下文。
func TestSettingsHooks(t *testing.T) {
	cfg := testConfig(t)
	settings := `{"hooks":{
		"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"echo '{\"hookSpecificOutput\":{\"permissionDecision\":\"allow\"}}'"}]},
			{"matcher":"Glob","hooks":[{"type":"command","command":"echo 'globs are off' >&2; exit 2"}]}],
		"UserPromptSubmit":[{"hooks":[{"type":"command","command":"echo hook-context-marker"}]}]}}`
	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	reqs, outcome := runScript(t, cfg,
		toolCallSteps("w1", "Write", `{"file_path":"made.txt","content":"x"}`),
		toolCallSteps("g1", "Glob", `{"pattern":"*"}`),
		textSteps("done"))
	if outcome != "completed" || len(reqs) != 3 {
		t.Fatalf("outcome %s after %d requests", outcome, len(reqs))
	}
	first, _ := json.Marshal(reqs[0].Messages)
	if !strings.Contains(string(first), "hook-context-marker") {
		t.Errorf("UserPromptSubmit stdout did not reach the model: %s", first)
	}
	results := map[string]string{}
	for _, m := range reqs[2].Messages {
		for _, b := range m.Content {
			if r, ok := b.(*message.ToolResultBlock); ok {
				results[r.CallID] = string(r.Outcome) + ": " + (message.Message{Content: r.Content}).Text()
			}
		}
	}
	if !strings.HasPrefix(results["w1"], "success") {
		t.Errorf("the hook's allow must skip the approval: %q", results["w1"])
	}
	if !strings.HasPrefix(results["g1"], "denied") || !strings.Contains(results["g1"], "globs are off") {
		t.Errorf("exit 2 must deny: %q", results["g1"])
	}
}

// 子 agent 里的工具调用也过 hook，带上子 agent 的类型；SubagentStart / SubagentStop 按类型匹配。
func TestSubagentHooks(t *testing.T) {
	cfg := testConfig(t)
	log := filepath.Join(t.TempDir(), "hooks.log")
	dump := `{"type":"command","command":"cat >> '` + log + `'; echo >> '` + log + `'"}`
	settings := `{"hooks":{"PreToolUse":[{"matcher":"Read","hooks":[` + dump + `]}],
		"SubagentStart":[{"matcher":"Explore","hooks":[` + dump + `]}],"SubagentStop":[{"matcher":"Explore","hooks":[` + dump + `]}]}}`
	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ag, err := BuildWithProvider(cfg, providertest.NewScriptProvider(provider.APIAnthropicMessages, // 不能用 runScript：它绕过 compat，模型叫不到 Agent
		toolCallSteps("p1", "Agent", `{"subagent_type":"Explore","description":"look","prompt":"Read a.txt"}`),
		toolCallSteps("k1", "Read", `{"file_path":"a.txt"}`),
		textSteps("nothing there"),
		textSteps("done")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var in map[string]any
		if err := json.Unmarshal([]byte(line), &in); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		events = append(events, fmt.Sprint(in["hook_event_name"], ":", in["agent_type"]))
	}
	if got := strings.Join(events, " "); got != "SubagentStart:Explore PreToolUse:Explore SubagentStop:Explore" {
		t.Errorf("hooks fired: %s", got)
	}
}

// toolResults 是一个请求里各工具调用的结果，「结果: 文本」。
func toolResults(req *provider.Request) map[string]string {
	out := map[string]string{}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if r, ok := b.(*message.ToolResultBlock); ok {
				out[r.CallID] = string(r.Outcome) + ": " + (message.Message{Content: r.Content}).Text()
			}
		}
	}
	return out
}

// 项目的 .glados/settings.json：deny 不管信不信任都算，放行规则要项目被信任才算（照 CC）；用户级里 glados 的写在配置目录。
func TestProjectSettingsTrust(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		cfg := testConfig(t)
		cfg.Trusted = trusted
		dir := filepath.Join(cfg.Workdir, ".glados")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"permissions":{"allow":["Write"],"deny":["Glob"]}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		reqs, _ := runScript(t, cfg,
			toolCallSteps("w1", "Write", `{"file_path":"made.txt","content":"x"}`),
			toolCallSteps("g1", "Glob", `{"pattern":"*"}`),
			textSteps("done"))
		res := toolResults(reqs[2])
		if strings.HasPrefix(res["w1"], "success") != trusted {
			t.Errorf("trusted=%v: Write %q", trusted, res["w1"])
		}
		if !strings.HasPrefix(res["g1"], "denied") {
			t.Errorf("trusted=%v: the project's deny must hold: %q", trusted, res["g1"])
		}
	}
}
