package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ergochat/readline"

	"github.com/estonshi/aperture-glados/internal/potat"
)

func TestLineDiff(t *testing.T) {
	old := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}
	nw := []string{"a", "B", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"}
	lines := lineDiff(old, nw, 10)
	if a, r := diffCount(lines); a != 2 || r != 1 {
		t.Fatalf("+%d -%d: %v", a, r, lines)
	}
	got := ansiRe.ReplaceAllString(strings.Join(formatDiff(lines, "", 0), "\n"), "")
	want := strings.Join([]string{
		"10   a", "11 - b", "11 + B", "12   c", "13   d", "14   e", // 改动前后各留三行
		"  ⋮",
		"18   i", "19   j", "20   k", "21 + l",
	}, "\n")
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if out := formatDiff(lines, "", 3); len(out) != 4 || !strings.Contains(out[3], "… +8 lines") {
		t.Errorf("limit: %q", out)
	}
	if out := formatDiff(lineDiff([]string{"x"}, []string{"y"}, 0), "", 0); ansiRe.ReplaceAllString(out[0], "") != "- x" {
		t.Errorf("no line numbers when the start is unknown: %q", out)
	}
	if lines := lineDiff(make([]string, 3000), append(make([]string, 2999), "z"), 1); len(lines) != 3001 {
		t.Errorf("a big file still diffs line by line after trimming: %d", len(lines))
	}
}

func TestFileDiff(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("one\ntwo\nthree\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := func(v map[string]any) json.RawMessage { b, _ := json.Marshal(v); return b }
	starts := func(lines []diffLine) []int {
		var out []int
		for _, l := range lines {
			out = append(out, max(l.oldNo, l.newNo))
		}
		return out
	}
	path, lines := fileDiff(dir, "Edit", in(map[string]any{"file_path": "a.go", "old_string": "three\n", "new_string": "3\n"}), true)
	if path != "a.go" || len(lines) != 2 || starts(lines)[0] != 3 {
		t.Errorf("edit before: %q %v", path, lines)
	}
	if _, lines := fileDiff(dir, "Edit", in(map[string]any{"file_path": "a.go", "old_string": "two", "new_string": "2", "replace_all": true}), true); starts(lines)[0] != 0 {
		t.Errorf("replace_all has no single line number: %v", lines)
	}
	if _, lines := fileDiff(dir, "Edit", in(map[string]any{"file_path": filepath.Join(dir, "a.go"), "old_string": "x", "new_string": "three"}), false); starts(lines)[0] != 3 {
		t.Errorf("edit after: found by the new text: %v", lines)
	}
	if _, lines := fileDiff(dir, "Write", in(map[string]any{"file_path": "a.go", "content": "one\nTWO\nthree\ntwo\n"}), true); len(lines) != 5 {
		t.Errorf("write over a file: %v", lines)
	}
	if _, lines := fileDiff(dir, "Write", in(map[string]any{"file_path": "new.go", "content": "x\ny\n"}), true); len(lines) != 2 || lines[0].op != '+' || lines[1].newNo != 2 {
		t.Errorf("write a new file: %v", lines)
	}
	if _, lines := fileDiff(dir, "Write", in(map[string]any{"file_path": "a.go", "content": "z"}), false); lines != nil {
		t.Errorf("after a write the old content is gone: %v", lines)
	}
	if _, lines := fileDiff(dir, "Read", in(map[string]any{"file_path": "a.go"}), true); lines != nil {
		t.Errorf("read: %v", lines)
	}
}

func TestMarkdown(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"## 改动", bold + "改动" + reset},
		{"- **render.go**：加了 `diff`", "• " + bold + "render.go\x1b[22m：加了 " + cyan + "diff\x1b[39m"},
		{"  * nested", "  • nested"},
		{"- [x] done", "☒ done"},
		{"> note", dim + "│ " + reset + "note"},
		{"snake_case_name and 2*3", "snake_case_name and 2*3"},
		{"_it_ and *it*", italic + "it\x1b[23m and " + italic + "it\x1b[23m"},
		{`\*not bold\*`, "*not bold*"},
		{"`a\\*b` stays", cyan + `a\*b` + "\x1b[39m stays"},
		{"[docs](https://x.dev)", underline + "docs\x1b[24m" + dim + " (https://x.dev)\x1b[22m"},
		{"---", dim + strings.Repeat("─", 40) + reset},
		{"1. first", "1. first"},
	} {
		if got := mdText(c.in); len(got) != 1 || got[0] != c.want {
			t.Errorf("%q: %q, want %q", c.in, got, c.want)
		}
	}

	var m markdown
	var got []string
	for _, l := range []string{"```go", "x := **y**", "```", "| 写法 | 显示 |", "|:--|--:|", "| a | 中文 |"} {
		got = append(got, m.line(l)...)
	}
	if len(got) != 3 || got[1] != "x := **y**" {
		t.Errorf("a code block is printed as is and the table waits: %q", got)
	}
	got = m.line("after")
	plain := ansiRe.ReplaceAllString(strings.Join(got, "\n"), "")
	want := "┌──────┬──────┐\n│ 写法 │ 显示 │\n├──────┼──────┤\n│ a    │ 中文 │\n└──────┴──────┘\nafter"
	if plain != want {
		t.Errorf("table:\n%s\nwant\n%s", plain, want)
	}
	if got := mdText("| not a table"); len(got) != 1 || got[0] != "| not a table" {
		t.Errorf("a lone pipe line: %q", got)
	}
}

func TestRendererTools(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x\nnew\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := newRenderer(&out, dir)
	ev := func(d any) { r.handle(potat.Event{Data: d}) }
	edit := json.RawMessage(`{"file_path":"a.txt","old_string":"old","new_string":"new"}`)

	ev(&potat.ToolCallCompleted{CallID: "c1", Name: "Edit", Input: edit})
	ev(&potat.ToolCompleted{CallID: "c1", Name: "Edit", Outcome: "success", Content: []potat.Block{{Type: "text", Text: "Edited a.txt"}}})
	want := "⏺ Edit(a.txt)\n" + dim + "  ⎿  " + reset + "Updated a.txt with 1 addition and 1 removal\n" + red + "      2 - old" + reset + "\n" + green + "      2 + new" + reset + "\n"
	if out.String() != want {
		t.Errorf("got\n%q\nwant\n%q", out.String(), want)
	}

	out.Reset()
	ev(&potat.ToolCallCompleted{CallID: "c2", Name: "Edit", Input: edit})
	ev(&potat.ApprovalRequested{CallID: "c2", Name: "Edit"})
	ev(&potat.ToolCompleted{CallID: "c2", Name: "Edit", Outcome: "denied", IsError: true, Content: []potat.Block{{Type: "text", Text: "no"}}})
	if !strings.HasSuffix(out.String(), red+"  ⎿  Denied: no"+reset+"\n") {
		t.Errorf("denied: %q", out.String())
	}

	out.Reset()
	ev(&potat.ToolCallCompleted{CallID: "c3", Name: "TodoWrite", Input: json.RawMessage(`{"todos":[{"content":"read","status":"completed"},{"content":"write","status":"in_progress"},{"content":"test","status":"pending"}]}`)})
	ev(&potat.ToolCompleted{CallID: "c3", Name: "TodoWrite", Outcome: "success", Content: []potat.Block{{Type: "text", Text: "Todo list updated."}}})
	want = "⏺ Update Todos\n" + dim + "  ⎿  " + reset + dim + "☒ " + strike + "read" + reset + "\n     " + bold + "◼ write" + reset + "\n     ☐ test\n"
	if out.String() != want {
		t.Errorf("todos:\n%q\nwant\n%q", out.String(), want)
	}

	out.Reset()
	ev(&potat.MessageDelta{MessageID: "m1", Channel: "text", Text: "| a | b |\n|---|---|\n| 1 | 2 |"})
	if out.Len() != 0 {
		t.Errorf("the table waits for its end: %q", out.String())
	}
	ev(&potat.MessageCompleted{MessageID: "m1", Role: "assistant", Content: []potat.Block{{Type: "text", Text: "| a | b |\n|---|---|\n| 1 | 2 |"}}})
	if plain := ansiRe.ReplaceAllString(out.String(), ""); !strings.HasPrefix(plain, "⏺ ┌───┬───┐\n  │ a │ b │\n") || !strings.HasSuffix(plain, "  └───┴───┘\n") {
		t.Errorf("table at the end of a reply:\n%s", plain)
	}
}

func TestStatusPrompt(t *testing.T) {
	var out bytes.Buffer
	r := newRenderer(&out, t.TempDir())
	calls := 0
	r.onBusy = func() { calls++ }
	if r.status() != "" {
		t.Error("idle has no status")
	}
	r.handle(potat.Event{Data: &potat.TurnStarted{}})
	r.handle(potat.Event{Data: &potat.ToolStarted{Name: "Bash"}})
	r.handle(potat.Event{Data: &potat.UsageUpdated{Step: potat.Usage{OutputTokens: 1200}}})
	r.handle(potat.Event{Data: &potat.UsageUpdated{Step: potat.Usage{OutputTokens: 300}}})
	r.mu.Lock()
	r.since = r.since.Add(-75 * time.Second)
	r.mu.Unlock()
	if s := r.status(); !strings.HasSuffix(s, " Running Bash · 1m 15s · ↓1.5k tokens") {
		t.Errorf("status %q", s)
	}
	r.handle(potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeCompleted}})
	if r.status() != "" || calls != 2 {
		t.Errorf("after the turn: %q, onBusy called %d times", r.status(), calls)
	}

	term := &terminal{in: &fakeTerminal{}, status: func() string { return "✻ Thinking · 3s" }}
	term.setMode("plan")
	if p := ansiRe.ReplaceAllString(term.shown, ""); p != "✻ Thinking · 3s · ⏸ plan mode > " {
		t.Errorf("busy prompt %q", p)
	}
	term.ask("Choose 1-3: ")
	term.refresh()
	if term.shown != "Choose 1-3: " {
		t.Errorf("the status does not cover a question: %q", term.shown)
	}
	term.unask()
	term.status = nil
	term.setMode("default")
	if term.shown != prompt {
		t.Errorf("idle default prompt %q", term.shown)
	}
	term.setCont(true)
	if term.shown != "  " {
		t.Errorf("continuation prompt %q", term.shown)
	}
}

func TestKeys(t *testing.T) {
	for _, c := range [][3]string{{"default", "default", "acceptEdits"}, {"acceptEdits", "default", "plan"}, {"plan", "default", "default"}, {"plan", "bypassPermissions", "bypassPermissions"}, {"bypassPermissions", "bypassPermissions", "default"}, {"", "rules", "acceptEdits"}, {"rules", "rules", "default"}} {
		if got := nextMode(c[0], c[1]); got != c[2] {
			t.Errorf("from %s (started %s): %s, want %s", c[0], c[1], got, c[2])
		}
	}

	k := &keys{}
	if got, _ := k.Do([]rune("/co"), 3); got != nil {
		t.Errorf("nothing before the session opens: %q", got)
	}
	cycled := make(chan bool, 1)
	k.target.Store(&keyTarget{
		commands: func() []potat.CommandInfo {
			return []potat.CommandInfo{{Name: "compact"}, {Name: "context"}, {Name: "clear"}}
		},
		cycle: func() { cycled <- true },
	})
	got, n := k.Do([]rune("/co"), 3)
	if n != 2 || len(got) != 2 || string(got[0]) != "mpact " || string(got[1]) != "ntext " {
		t.Errorf("complete /co: %q %d", got, n)
	}
	if got, _ := k.Do([]rune("/compact now"), 12); got != nil {
		t.Errorf("only the command name completes: %q", got)
	}
	if got, _ := k.Do([]rune("hi /co"), 6); got != nil {
		t.Errorf("only at the start of the line: %q", got)
	}
	k.listen(nil, 0, 'a')
	k.listen(nil, 0, readline.MetaShiftTab)
	select {
	case <-cycled:
	case <-time.After(5 * time.Second):
		t.Error("Shift-Tab did not switch the mode")
	}
}
