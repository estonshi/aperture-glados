package plan

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

func call(t *testing.T, tool kernel.Tool, in string) (kernel.ToolResult, string) {
	t.Helper()
	res, err := tool.Call(context.Background(), &kernel.ToolContext{}, json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	return res, (message.Message{Content: res.Content}).Text()
}

func TestTodoWrite(t *testing.T) {
	res, text := call(t, TodoWrite(), `{"todos":[
		{"content":"Read the code","status":"completed","activeForm":"Reading the code"},
		{"content":"Fix the bug","status":"in_progress","activeForm":"Fixing the bug"},
		{"content":"Run the tests","status":"pending","activeForm":"Running the tests"}]}`)
	if res.IsError || text != "Todo list updated." || res.Pin == nil || res.Pin.Key != "todos" ||
		res.Pin.Content != "Current todo list:\n1. [completed] Read the code\n2. [in_progress] Fix the bug\n3. [pending] Run the tests" {
		t.Fatalf("%+v %q", res.Pin, text)
	}
	for in, want := range map[string]string{
		`{"todos":[{"content":"a","status":"in_progress","activeForm":"A"},{"content":"b","status":"in_progress","activeForm":"B"}]}`: "keep exactly one in_progress",
		`{"todos":[{"content":"a","status":"done","activeForm":"A"}]}`:                                                                "must be pending, in_progress or completed",
		`{"todos":[{"content":" ","status":"pending","activeForm":"A"}]}`:                                                             "content is empty",
	} {
		if res, text := call(t, TodoWrite(), in); !res.IsError || !strings.Contains(text, want) {
			t.Errorf("%s: %q", in, text)
		}
	}
	if res, _ := call(t, TodoWrite(), `{"todos":[]}`); res.Pin.Content != "The todo list is empty." {
		t.Errorf("empty list pin: %q", res.Pin.Content)
	}
}

// 走真内核：TodoWrite 的 pin 进了会话的 pin 集，压缩后会被放回上下文。
func TestTodoPinReachesSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolSteps("c1", "TodoWrite", `{"todos":[{"content":"Ship it","status":"in_progress","activeForm":"Shipping it"}]}`), textSteps("ok"))
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}), kernel.WithTool(TodoWrite()))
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
	pins := sess.Pins()
	if len(pins) != 1 || pins[0].Key != "todos" || !strings.Contains(pins[0].Content, "[in_progress] Ship it") {
		t.Fatalf("pins: %+v", pins)
	}
}

const twoQuestions = `"questions":[
	{"question":"Which database?","header":"DB","multiSelect":false,"options":[{"label":"Postgres","description":"p"},{"label":"MySQL","description":"m"}]},
	{"question":"Add tests?","header":"Tests","multiSelect":false,"options":[{"label":"Yes","description":"y"},{"label":"No","description":"n"}]}]`

func TestAskUserQuestion(t *testing.T) {
	res, text := call(t, AskUserQuestion(), `{`+twoQuestions+`,"answers":{"Which database?":"Postgres"}}`)
	if res.IsError || text != "The user answered:\n- Which database? → Postgres\n- Add tests? → (no answer)" {
		t.Errorf("answered: %q", text)
	}
	if res, text := call(t, AskUserQuestion(), `{`+twoQuestions+`}`); !res.IsError || !strings.Contains(text, "No one answered") {
		t.Errorf("unanswered: %q", text)
	}
	bad := map[string]string{
		`{"questions":[]}`: "Ask 1 to 4 questions",
		`{"questions":[{"question":"q","header":"h","multiSelect":false,"options":[{"label":"a","description":"a"}]}]}`:                                                   "needs 2 to 4 options",
		`{"questions":[{"question":"q","header":"far too long header","multiSelect":false,"options":[{"label":"a","description":"a"},{"label":"b","description":"b"}]}]}`: "longer than 12 characters",
	}
	for in, want := range bad {
		if res, text := call(t, AskUserQuestion(), in); !res.IsError || !strings.Contains(text, want) {
			t.Errorf("%s: %q", in, text)
		}
	}
}

func TestExitPlanMode(t *testing.T) {
	if res, text := call(t, ExitPlanMode(), `{"plan":"1. do it"}`); res.IsError || !strings.Contains(text, "approved") {
		t.Errorf("%q", text)
	}
	if res, _ := call(t, ExitPlanMode(), `{"plan":"  "}`); !res.IsError {
		t.Error("empty plan should be an error")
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

func toolSteps(id, name, input string) []providertest.Step {
	b := &message.ToolCallBlock{ID: id, Name: name, Input: json.RawMessage(input)}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStart, Index: 0, BlockType: message.TypeToolCall, ToolCallID: id, ToolName: name}},
		{Event: provider.StreamEvent{Kind: provider.SEToolArgsDelta, Index: 0, ToolCallID: id, Text: input}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStop, Index: 0, Block: b}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopToolUse, message.Content{b}), Stop: &provider.Stop{Reason: provider.StopToolUse, Raw: "tool_use"}, Usage: &scriptUsage}},
	}
}
