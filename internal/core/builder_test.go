package core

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
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"

	"github.com/estonshi/aperture-glados/internal/config"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(config.Flags{Workdir: t.TempDir(), ConfigDir: t.TempDir()}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.PolicyPaths = nil // 不读本机的公司策略，测试结果才稳定
	return cfg
}

// runScript 用脚本化模型跑一轮，返回模型收到的每个请求和这一轮的结束状态。
func runScript(t *testing.T, cfg *config.Config, scripts ...[]providertest.Step) ([]*provider.Request, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, scripts...)
	ag, err := Build(cfg, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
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
	outcome := ""
	for ev, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := ev.Data.(*event.TurnCompleted); ok {
			outcome = d.Outcome
		}
	}
	return sp.Requests(), outcome
}

func systemText(req *provider.Request) string {
	var b strings.Builder
	for _, s := range req.System {
		b.WriteString(s.Text)
		b.WriteString("\n")
	}
	return b.String()
}

func TestReadThenAnswer(t *testing.T) {
	cfg := testConfig(t)
	if err := os.WriteFile(filepath.Join(cfg.Workdir, "notes.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reqs, outcome := runScript(t, cfg, toolCallSteps("c1", "Read", `{"file_path":"notes.txt"}`), textSteps("beta is on line 2"))
	if outcome != "completed" || len(reqs) != 2 {
		t.Fatalf("outcome %q after %d requests", outcome, len(reqs))
	}

	sys := systemText(reqs[0])
	if strings.Contains(sys, reminderRule) {
		t.Error("the runtime conventions still say reminders are never requests") // potatOS 改了原句时 systemCore 不换，这里和下面一起报
	}
	for _, want := range []string{"Your name is GLaDOS.", "# Instructions from the agent developer", "always tag code blocks with their language",
		"<environment>", "Working directory: " + cfg.Workdir, "Git repository: no", looseReminderRule} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	var hasRead bool
	for _, td := range reqs[0].Tools {
		hasRead = hasRead || td.Name == "Read"
	}
	if !hasRead {
		t.Error("Read not offered to the model")
	}

	var result string
	for _, m := range reqs[1].Messages {
		for _, b := range m.Content {
			if tr, ok := b.(*message.ToolResultBlock); ok && tr.CallID == "c1" {
				result = (message.Message{Content: tr.Content}).Text()
			}
		}
	}
	if result != "     1\talpha\n     2\tbeta\n" {
		t.Errorf("Read result = %q", result)
	}
	if _, err := os.Stat(cfg.SessionsDir()); err != nil {
		t.Errorf("sessions dir: %v", err)
	}
}

func TestHostSystemPrompt(t *testing.T) {
	cfg := testConfig(t)
	cfg.SystemPrompt = "You are the App's assistant."
	reqs, _ := runScript(t, cfg, textSteps("ok"))
	sys := systemText(reqs[0])
	if !strings.Contains(sys, "<identity>\nYou are the App's assistant.\n</identity>") {
		t.Errorf("host prompt not in identity:\n%s", sys)
	}
	for _, gone := range []string{"Your name is GLaDOS.", "# Instructions from the agent developer"} {
		if strings.Contains(sys, gone) {
			t.Errorf("system prompt still has %q", gone)
		}
	}
	for _, kept := range []string{"<runtime-conventions>", "<environment>", looseReminderRule} {
		if !strings.Contains(sys, kept) {
			t.Errorf("system prompt lost %q", kept)
		}
	}
	if strings.Contains(sys, "<model_tiers>") {
		t.Errorf("no tier is configured, so there should be no tier note: %s", sys)
	}

	cfg.Model.Tiers = map[string]string{"sonnet": "m-standard"}
	reqs, _ = runScript(t, cfg, textSteps("ok"))
	if sys := systemText(reqs[0]); !strings.Contains(sys, "<model_tiers>") || !strings.Contains(sys, "- standard: everyday work") {
		t.Errorf("the tier note should stay when the host replaces the prompt: %s", sys)
	}
}

func TestOneMillionWindow(t *testing.T) {
	cfg := testConfig(t)
	cfg.Model.ContextWindow = 1_000_000
	ctx := context.Background()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages)
	ag, err := Build(cfg, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if w := sess.Context().Window; w != 1_000_000 {
		t.Errorf("window = %d", w)
	}
}

func TestModelsTable(t *testing.T) {
	opts, err := capabilityOptions()
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) == 0 {
		t.Fatal("models.json is empty")
	}
}

var scriptUsage = message.Usage{InputTokens: 100, OutputTokens: 10}

func scriptMessage(stop provider.StopReason, c message.Content) *message.Message {
	return &message.Message{Role: message.RoleAssistant, Origin: message.Origin{Kind: message.OriginModel}, Content: c,
		Producer: &message.Producer{API: string(provider.APIAnthropicMessages), Endpoint: "script.invalid", Model: "m"}, Usage: &scriptUsage, StopReason: string(stop)}
}

func textSteps(s string) []providertest.Step {
	b := &message.TextBlock{Text: s}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStart, Index: 0, BlockType: message.TypeText}},
		{Event: provider.StreamEvent{Kind: provider.SETextDelta, Index: 0, Channel: "text", Text: s}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStop, Index: 0, Block: b}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopEndTurn, message.Content{b}), Stop: &provider.Stop{Reason: provider.StopEndTurn, Raw: "end_turn"}, Usage: &scriptUsage}},
	}
}

func toolCallSteps(id, name, input string) []providertest.Step {
	b := &message.ToolCallBlock{ID: id, Name: name, Input: json.RawMessage(input)}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStart, Index: 0, BlockType: message.TypeToolCall, ToolCallID: id, ToolName: name}},
		{Event: provider.StreamEvent{Kind: provider.SEToolArgsDelta, Index: 0, ToolCallID: id, Text: input}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStop, Index: 0, Block: b}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopToolUse, message.Content{b}), Stop: &provider.Stop{Reason: provider.StopToolUse, Raw: "tool_use"}, Usage: &scriptUsage}},
	}
}

func TestApprovalTimeout(t *testing.T) {
	for _, c := range []struct {
		val  string
		want time.Duration
	}{{"", 0}, {"0", -1}, {"90000", 90 * time.Second}, {" 1500 ", 1500 * time.Millisecond}, {"5m", 0}, {"-3", 0}} {
		t.Setenv("GLADOS_APPROVAL_TIMEOUT_MS", c.val)
		if got := approvalTimeout(); got != c.want {
			t.Errorf("%q: got %v, want %v", c.val, got, c.want)
		}
	}
}
