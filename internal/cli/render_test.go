package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/estonshi/aperture-glados/internal/potat"
)

func TestRenderer(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out, t.TempDir())
	ev := func(d any) { r.handle(potat.Event{Data: d}) }
	delta := func(s string) { ev(&potat.MessageDelta{MessageID: "m1", BlockIndex: 0, Channel: "text", Text: s}) }

	ev(&potat.TurnStarted{})
	if !r.busy.Load() {
		t.Error("busy after turn.started")
	}
	delta("line one\nhal")
	if out.String() != "⏺ line one\n" {
		t.Errorf("only whole lines are written: %q", out.String())
	}
	delta("f a line") // 后面的增量丢了，完整内容补上
	ev(&potat.MessageCompleted{MessageID: "m1", Role: "assistant", Content: []potat.Block{{Type: "text", Text: "line one\nhalf a line, and more"}}})
	ev(&potat.ToolCallCompleted{Name: "Bash", Input: json.RawMessage(`{"command":"ls  -la\n"}`)})
	ev(&potat.ToolCompleted{Outcome: "success", Content: []potat.Block{{Type: "text", Text: "a\nb\nc"}}})
	ev(&potat.ToolCompleted{Outcome: "denied", IsError: true, Content: []potat.Block{{Type: "text", Text: "Denied by rule"}}})
	ev(&potat.TurnCompleted{Outcome: potat.OutcomeInterrupted})
	want := "⏺ line one\n  half a line, and more\n⏺ Bash(ls -la)\n" + dim + "  ⎿  " + reset + "a … (+2 lines)\n" + red + "  ⎿  Denied: Denied by rule" + reset + "\n" + dim + "  ⎿  Interrupted" + reset + "\n"
	if out.String() != want {
		t.Errorf("got\n%q\nwant\n%q", out.String(), want)
	}
	if r.busy.Load() {
		t.Error("still busy after turn.completed")
	}

	out.Reset()
	ev(&potat.MessageDelta{MessageID: "m2", Channel: "text", Text: "wrong start\n"})
	ev(&potat.MessageCompleted{MessageID: "m2", Role: "assistant", Content: []potat.Block{{Type: "text", Text: "right start\n"}}})
	if !strings.Contains(out.String(), "reprinted in full") || !strings.HasSuffix(out.String(), "⏺ right start\n") {
		t.Errorf("mismatch: %q", out.String())
	}

	out.Reset()
	ev(&potat.MessageCompleted{MessageID: "m9", Role: "assistant", Copy: true, Content: []potat.Block{{Type: "text", Text: "kept from before\n"}}})
	if out.Len() != 0 {
		t.Errorf("a copied line was printed again: %q", out.String()) // 回滚把留下的行复制进新 epoch
	}

	out.Reset()
	ev(&potat.MessageDelta{MessageID: "m3", Channel: "text", Text: "draft\n"})
	ev(&potat.MessageDiscarded{MessageID: "m3", Reason: "retry"})
	if !strings.Contains(out.String(), "discarded") {
		t.Errorf("discard: %q", out.String())
	}
}

func TestPickLabels(t *testing.T) {
	label := func(i int) string { return []string{"Go", "Rust", "Zig"}[i] }
	for _, c := range []struct {
		in    string
		multi bool
		want  string
	}{{"2", false, "Rust"}, {"1, 3", true, "Go, Zig"}, {"1,3", false, "1,3"}, {"9", false, "9"}, {"my own", false, "my own"}} {
		if got := pickLabels(c.in, 3, c.multi, label); got != c.want {
			t.Errorf("%q multi=%v: %q, want %q", c.in, c.multi, got, c.want)
		}
	}
}
