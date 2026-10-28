package compat

import (
	"context"
	"encoding/json"
	"iter"
	"testing"

	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
)

func TestNames(t *testing.T) {
	for k, m := range map[string]string{"subagent": "Agent", "skill": "Skill", "Read": "Read"} {
		if ModelName(k) != m || KernelName(m) != k {
			t.Errorf("%s <-> %s", k, m)
		}
	}
	if KernelName("Task") != "subagent" {
		t.Error("Task is the old name of Agent")
	}
}

func TestInputs(t *testing.T) {
	in := json.RawMessage(`{"agent_type":"Explore","description":"d","background":true,"prompt":"p"}`)
	got := ModelInput("subagent", in)
	if string(got) != `{"subagent_type":"Explore","description":"d","run_in_background":true,"prompt":"p"}` {
		t.Fatalf("to model: %s", got)
	}
	if back := KernelInput("Agent", got); string(back) != string(in) {
		t.Fatalf("round trip: %s", back)
	}
	if got := ModelInput("Bash", json.RawMessage(`{"command":"ls","background":true}`)); string(got) != `{"command":"ls","run_in_background":true}` {
		t.Errorf("Bash: %s", got)
	}
	same := json.RawMessage(`{ "file_path" : "a" }`)
	if got := ModelInput("Read", same); string(got) != string(same) {
		t.Errorf("untouched input should keep its bytes: %s", got)
	}
}

func TestSchema(t *testing.T) {
	s := json.RawMessage(`{"type":"object","properties":{"agent_type":{"type":"string"},"prompt":{"type":"string"},"background":{"type":"boolean"}},"required":["agent_type","prompt"],"additionalProperties":false}`)
	want := `{"type":"object","properties":{"subagent_type":{"type":"string"},"prompt":{"type":"string"},"run_in_background":{"type":"boolean"}},"required":["subagent_type","prompt"],"additionalProperties":false}`
	if got := modelSchema("subagent", s); string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

type fake struct {
	got    *provider.Request
	stream []provider.StreamEvent
}

func (f *fake) API() provider.API { return provider.APIAnthropicMessages }
func (f *fake) Endpoint() string  { return "fake" }
func (f *fake) Stream(ctx context.Context, req *provider.Request) iter.Seq2[provider.StreamEvent, error] {
	f.got = req
	return func(yield func(provider.StreamEvent, error) bool) {
		for _, ev := range f.stream {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

type fakeCounter struct{ fake }

func (f *fakeCounter) CountTokens(ctx context.Context, req *provider.Request) (int64, error) {
	f.got = req
	return 42, nil
}

func TestWrap(t *testing.T) {
	call := &message.ToolCallBlock{ID: "c1", Name: "subagent", Input: json.RawMessage(`{"agent_type":"Explore"}`)}
	req := &provider.Request{
		Tools: []message.ToolDef{{Name: "subagent", InputSchema: json.RawMessage(`{"properties":{"agent_type":{}},"required":["agent_type"]}`)}},
		Messages: []message.Message{{Role: message.RoleAssistant, Content: message.Content{call}},
			{Role: message.RoleUser, Content: message.Content{&message.ToolResultBlock{CallID: "c1", Name: "subagent"}}}},
	}
	f := &fake{stream: []provider.StreamEvent{
		{Kind: provider.SEBlockStart, ToolName: "Agent"},
		{Kind: provider.SEBlockStop, Block: &message.ToolCallBlock{ID: "c2", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"Plan","run_in_background":true}`)}},
		{Kind: provider.SEEnd, Message: &message.Message{Content: message.Content{&message.ToolCallBlock{ID: "c2", Name: "Agent", Input: json.RawMessage(`{"subagent_type":"Plan"}`)}}}},
	}}
	w := Wrap(f)
	var evs []provider.StreamEvent
	for ev, err := range w.Stream(context.Background(), req) {
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}

	if f.got.Tools[0].Name != "Agent" || string(f.got.Tools[0].InputSchema) != `{"properties":{"subagent_type":{}},"required":["subagent_type"]}` {
		t.Errorf("tools sent: %+v", f.got.Tools[0])
	}
	sent := f.got.Messages[0].Content[0].(*message.ToolCallBlock)
	if sent.Name != "Agent" || string(sent.Input) != `{"subagent_type":"Explore"}` || f.got.Messages[1].Content[0].(*message.ToolResultBlock).Name != "Agent" {
		t.Errorf("history sent: %+v", sent)
	}
	if call.Name != "subagent" || req.Tools[0].Name != "subagent" {
		t.Error("the kernel's own request and history must not be modified")
	}

	if evs[0].ToolName != "subagent" {
		t.Errorf("block start: %q", evs[0].ToolName)
	}
	if b := evs[1].Block.(*message.ToolCallBlock); b.Name != "subagent" || string(b.Input) != `{"agent_type":"Plan","background":true}` {
		t.Errorf("block stop: %+v", b)
	}
	if b := evs[2].Message.Content[0].(*message.ToolCallBlock); b.Name != "subagent" || string(b.Input) != `{"agent_type":"Plan"}` {
		t.Errorf("end message: %+v", b)
	}

	if _, ok := w.(provider.TokenCounter); ok {
		t.Error("a provider without CountTokens must not gain one")
	}
	fc := &fakeCounter{}
	wc, ok := Wrap(fc).(provider.TokenCounter)
	if !ok {
		t.Fatal("CountTokens must be forwarded")
	}
	if n, _ := wc.CountTokens(context.Background(), req); n != 42 || fc.got.Tools[0].Name != "Agent" {
		t.Errorf("count request not renamed: %d %+v", n, fc.got.Tools)
	}
}
