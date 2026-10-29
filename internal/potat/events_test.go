package potat

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

func TestOutcomeMatchesKernel(t *testing.T) {
	pairs := map[Outcome]kernel.Outcome{
		OutcomeCompleted:   kernel.OutcomeCompleted,
		OutcomeMaxSteps:    kernel.OutcomeMaxSteps,
		OutcomeMaxTokens:   kernel.OutcomeMaxTokens,
		OutcomeRefused:     kernel.OutcomeRefused,
		OutcomeHookStopped: kernel.OutcomeHookStopped,
		OutcomeInterrupted: kernel.OutcomeInterrupted,
		OutcomeError:       kernel.OutcomeError,
		OutcomeCanceled:    kernel.OutcomeCanceled,
		OutcomeDropped:     kernel.OutcomeDropped,
		OutcomeCommand:     kernel.OutcomeCommand,
	}
	for ours, theirs := range pairs {
		if string(ours) != string(theirs) {
			t.Errorf("Outcome %q drifted from kernel %q", ours, theirs)
		}
	}
}

func TestHostSeesClaudeCodeNames(t *testing.T) {
	in := json.RawMessage(`{"agent_type":"Explore","prompt":"p","background":true}`)
	got := fromPayload(&event.ToolCallCompleted{CallID: "c1", Name: "subagent", Input: in})
	if d := got.(*ToolCallCompleted); d.Name != "Agent" || string(d.Input) != `{"subagent_type":"Explore","prompt":"p","run_in_background":true}` {
		t.Errorf("tool_call.completed: %+v", d)
	}
	if d := fromPayload(&event.ApprovalRequested{CallID: "c1", Name: "subagent", Input: in}).(*ApprovalRequested); d.Name != "Agent" {
		t.Errorf("approval.requested: %+v", d)
	}
	blocks := fromContent(message.Content{&message.ToolCallBlock{ID: "c1", Name: "subagent", Input: in}, &message.ToolResultBlock{CallID: "c1", Name: "subagent"}})
	if blocks[0].Name != "Agent" || blocks[1].Name != "Agent" || !strings.Contains(string(blocks[0].Input), "subagent_type") {
		t.Errorf("blocks: %+v", blocks)
	}
}

func TestBlocks(t *testing.T) {
	got := fromContent(message.Content{
		&message.ReasoningBlock{Kind: message.ReasoningSummary, Text: "hmm", Native: &message.Native{
			API: string(provider.APIAnthropicMessages), Raw: json.RawMessage(`{"type":"thinking","thinking":"hmm","signature":"sig"}`)}},
		&message.ReminderBlock{Source: "time", Text: "now"},
		&message.ToolCallBlock{ID: "c1", Name: "Read", Input: json.RawMessage(`{"file_path":"a"}`)},
		&message.ToolResultBlock{CallID: "c1", Name: "Read", IsError: true, Content: message.Content{&message.TextBlock{Text: "no such file"}}},
	})
	want := []Block{
		{Type: "thinking", Text: "hmm", Signature: "sig"},
		{Type: "tool_use", ID: "c1", Name: "Read", Input: json.RawMessage(`{"file_path":"a"}`)},
		{Type: "tool_result", ID: "c1", Name: "Read", IsError: true, Content: []Block{{Type: "text", Text: "no such file"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// 冒烟：脚本化模型先调工具（要审批）再回答，整轮事件都能转成本包的类型。
func TestTurnEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, toolCallSteps("c1", "echo"), textSteps("done"))
	echo := kernel.NewTool(kernel.ToolSpec{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, tc *kernel.ToolContext, in struct{}) (kernel.ToolResult, error) {
			return kernel.TextResult("pong"), nil
		})
	ag, err := kernel.New(
		kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}),
		kernel.WithTool(echo),
		kernel.WithApprovalRules(kernel.ApprovalRule{ID: "agent:test:ask", Tool: "echo", Action: kernel.RuleAsk}),
		kernel.WithApprover(func(ctx context.Context, req kernel.ApprovalRequest) (kernel.ApprovalDecision, error) {
			return kernel.ApprovalDecision{Verdict: kernel.VerdictApprove}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ag.Close(ctx); err != nil {
			t.Error(err)
		}
	}()

	// Run 只给这一轮的事件，session.started 和 input.accepted 要靠会话级订阅拿。
	outside := make(chan Event, 2)
	sess, err := ag.NewSession(ctx, kernel.WithSessionFunc(func(ctx context.Context, ev event.Event) error {
		if ev.Type == event.TypeSessionStarted || ev.Type == event.TypeInputAccepted {
			outside <- fromEvent(ev)
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	var evs []Event
	for ev, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, fromEvent(ev))
	}

	for range 2 {
		select {
		case ev := <-outside:
			switch d := ev.Data.(type) {
			case *SessionStarted:
				if d.Model != "m" || d.SpecVersion != "0.4" {
					t.Errorf("session.started: %+v", d)
				}
			case *InputAccepted:
				if d.InputID == "" || d.Text != "go" {
					t.Errorf("input.accepted: %+v", d)
				}
			default:
				t.Errorf("%s not converted", ev.Type)
			}
		case <-ctx.Done():
			t.Fatal("session.started or input.accepted not delivered")
		}
	}

	byType := map[string]any{}
	for _, ev := range evs {
		raw, err := ev.Native()
		if err != nil {
			t.Fatalf("%s: Native: %v", ev.Type, err)
		}
		var head struct{ Type string }
		if err := json.Unmarshal(raw, &head); err != nil || head.Type != ev.Type {
			t.Fatalf("%s: Native gave type %q (%v)", ev.Type, head.Type, err)
		}
		if ev.Data != nil {
			byType[ev.Type] = ev.Data // 同类型取最后一个，正好是回答那一步
		}
	}
	for _, typ := range []string{"turn.started", "message.started", "message.delta", "message.completed",
		"tool_call.completed", "approval.requested", "approval.resolved", "tool.started", "tool.completed", "usage.updated", "turn.completed"} {
		if byType[typ] == nil {
			t.Errorf("%s missing or not converted", typ)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	if d := byType["tool_call.completed"].(*ToolCallCompleted); d.CallID != "c1" || d.Name != "echo" {
		t.Errorf("tool_call.completed: %+v", d)
	}
	if d := byType["approval.resolved"].(*ApprovalResolved); d.CallID != "c1" || d.Verdict != "approve" {
		t.Errorf("approval.resolved: %+v", d)
	}
	if d := byType["tool.completed"].(*ToolCompleted); d.Outcome != "success" || !reflect.DeepEqual(d.Content, []Block{{Type: "text", Text: "pong"}}) {
		t.Errorf("tool.completed: %+v", d)
	}
	if d := byType["message.completed"].(*MessageCompleted); d.Role != "assistant" || !reflect.DeepEqual(d.Content, []Block{{Type: "text", Text: "done"}}) {
		t.Errorf("message.completed: %+v", d)
	}
	if d := byType["usage.updated"].(*UsageUpdated); d.Total.InputTokens != 200 || d.Context.WindowTokens == 0 {
		t.Errorf("usage.updated: %+v", d)
	}
	if d := byType["turn.completed"].(*TurnCompleted); d.Outcome != OutcomeCompleted || d.Steps != 2 {
		t.Errorf("turn.completed: %+v", d)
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

func toolCallSteps(id, name string) []providertest.Step {
	b := &message.ToolCallBlock{ID: id, Name: name, Input: json.RawMessage(`{}`)}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStart, Index: 0, BlockType: message.TypeToolCall, ToolCallID: id, ToolName: name}},
		{Event: provider.StreamEvent{Kind: provider.SEToolArgsDelta, Index: 0, ToolCallID: id, Text: `{}`}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStop, Index: 0, Block: b}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopToolUse, message.Content{b}), Stop: &provider.Stop{Reason: provider.StopToolUse, Raw: "tool_use"}, Usage: &scriptUsage}},
	}
}
