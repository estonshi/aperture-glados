package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// fakeModel 是假的 Anthropic Messages 接口：按顺序回放 replies，记下每次请求的正文。
type fakeModel struct {
	mu       sync.Mutex
	replies  []modelReply
	requests []string
}

type modelReply struct {
	text string
	tool string // 非空时回一个工具调用，input 是 JSON
	in   string
}

func (f *fakeModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/messages") {
		http.NotFound(w, r) // provider 还会查模型信息，查不到就用默认值
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, string(body))
	if len(f.replies) == 0 {
		f.mu.Unlock()
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"no more replies"}}`, http.StatusBadRequest)
		return
	}
	rp := f.replies[0]
	f.replies = f.replies[1:]
	n := len(f.requests)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	ev := func(typ string, data any) {
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": fmt.Sprintf("msg_%d", n), "type": "message", "role": "assistant", "model": "claude-opus-5-5", "content": []any{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
	stop := "end_turn"
	if rp.tool != "" {
		stop = "tool_use"
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", n), "name": rp.tool, "input": map[string]any{}}})
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": rp.in}})
	} else {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		for _, part := range strings.SplitAfter(rp.text, " ") {
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": part}})
		}
	}
	ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	ev("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 5}})
	ev("message_stop", map[string]any{"type": "message_stop"})
}

func (f *fakeModel) lastRequest() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func testConfig(t *testing.T, url, workdir, configDir string) *config.Config {
	t.Helper()
	env := map[string]string{"ANTHROPIC_API_KEY": "test", "ANTHROPIC_BASE_URL": url}
	cfg, err := config.Load(config.Flags{Workdir: workdir, ConfigDir: configDir}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	cfg.PolicyPaths = nil // 不读本机的公司策略
	return cfg
}

// screen 是并发安全的输出，渲染和审批在不同 goroutine 里写。
type screen struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// waitFor 等屏幕上出现 want，第 n 次出现才算。
func (s *screen) waitFor(t *testing.T, want string, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(s.String(), want) < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q; screen:\n%s", want, s.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakeTerminal 由测试一行一行喂输入，关掉 lines 就是 Ctrl-D。
type fakeTerminal struct {
	lines   chan string
	mu      sync.Mutex
	prompts []string
}

func (f *fakeTerminal) ReadLine() (string, error) {
	l, ok := <-f.lines
	if !ok {
		return "", io.EOF
	}
	return l, nil
}

func (f *fakeTerminal) SetPrompt(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts = append(f.prompts, p)
}

func (f *fakeTerminal) Refresh()                     {}
func (f *fakeTerminal) SaveToHistory(s string) error { return nil }

// TestReadEditExplain 是 M4 的验收：交互里读文件、改文件（审批选「本会话内总是允许」）、说明；
// --resume 回来上下文还在，「始终允许」和读过的文件也还在，不用重读、不用再问就能改。
func TestReadEditExplain(t *testing.T) {
	model := &fakeModel{replies: []modelReply{
		{tool: "Read", in: `{"file_path":"a.txt"}`},
		{tool: "Edit", in: `{"file_path":"a.txt","old_string":"hello","new_string":"world"}`},
		{text: "I changed hello to world in a.txt."},
		{tool: "Edit", in: `{"file_path":"a.txt","old_string":"world","new_string":"again"}`},
		{text: "Done again."},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	file := filepath.Join(work, "a.txt")
	if err := os.WriteFile(file, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, srv.URL, work, confDir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	term := &fakeTerminal{lines: make(chan string, 1)}
	out := &screen{}
	code := make(chan int, 1)
	go func() { code <- repl(ctx, cfg, Options{}, term, out, out) }()
	term.lines <- "change hello to world in a.txt"
	waitPrompt(t, term, "Choose 1-4: ")
	term.lines <- "2" // 本会话内总是允许
	out.waitFor(t, "hello to world in a.txt.", 1)
	close(term.lines)
	if c := <-code; c != 0 {
		t.Fatalf("exit code %d; screen:\n%s", c, out.String())
	}
	if b, _ := os.ReadFile(file); string(b) != "world\n" {
		t.Fatalf("file is %q; screen:\n%s", b, out.String())
	}
	for _, want := range []string{"⏺ Read(a.txt)", "Allow Edit(a.txt)?", "⏺ I changed hello to world in a.txt."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("screen lacks %q:\n%s", want, out.String())
		}
	}

	term2 := &fakeTerminal{lines: make(chan string, 1)}
	out2 := &screen{}
	go func() { code <- repl(ctx, cfg, Options{Continue: true}, term2, out2, out2) }()
	out2.waitFor(t, "⏺ I changed hello to world in a.txt.", 1) // 恢复时把以前的对话画出来
	term2.lines <- "do it once more"
	out2.waitFor(t, "Done again.", 1)
	close(term2.lines)
	if c := <-code; c != 0 {
		t.Fatalf("exit code %d; screen:\n%s", c, out2.String())
	}
	if strings.Contains(out2.String(), "Allow ") {
		t.Errorf("the always-allow rule was not restored:\n%s", out2.String())
	}
	if b, _ := os.ReadFile(file); string(b) != "again\n" {
		t.Errorf("file is %q; screen:\n%s", b, out2.String())
	}
	if req := model.lastRequest(); !strings.Contains(req, "I changed hello to world in a.txt.") {
		t.Errorf("the resumed request lacks the earlier context: %s", req)
	}
}

func waitPrompt(t *testing.T, term *fakeTerminal, p string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		term.mu.Lock()
		got := len(term.prompts) > 0 && term.prompts[len(term.prompts)-1] == p
		term.mu.Unlock()
		if got {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the prompt %q", p)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seq(evs ...potat.Event) iter.Seq2[potat.Event, error] {
	return func(yield func(potat.Event, error) bool) {
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestPrintTurn(t *testing.T) {
	var out, errOut bytes.Buffer
	text := func(s string) potat.Event {
		return potat.Event{Data: &potat.MessageCompleted{Role: "assistant", Content: []potat.Block{{Type: "text", Text: s}}}}
	}
	code := printTurn(seq(
		potat.Event{Data: &potat.ToolCallCompleted{Name: "Read", Input: json.RawMessage(`{"file_path":"a"}`)}},
		text("let me look"),
		potat.Event{Path: []potat.Hop{{Kind: "task"}}, Data: &potat.MessageCompleted{Role: "assistant", Content: []potat.Block{{Type: "text", Text: "child"}}}},
		text("hello"),
		potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeCompleted}},
	), "text", "ses_1", time.Now(), &out, &errOut)
	if code != 0 || out.String() != "hello\n" || errOut.String() != "[Read {\"file_path\":\"a\"}]\n" {
		t.Errorf("code %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = printTurn(seq(text("hi"), potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeCompleted, Steps: 1, Usage: potat.Usage{InputTokens: 30, CacheReadTokens: 20, OutputTokens: 5}}}), "json", "ses_1", time.Now(), &out, &errOut)
	var res map[string]any
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || code != 0 {
		t.Fatalf("code %d, stdout %q", code, out.String())
	}
	if res["type"] != "result" || res["subtype"] != "success" || res["result"] != "hi" || res["session_id"] != "ses_1" || res["usage"].(map[string]any)["input_tokens"] != 10.0 {
		t.Errorf("json result %v", res)
	}

	out.Reset()
	errOut.Reset()
	code = printTurn(seq(potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeError, Error: &potat.ErrorInfo{Message: "401"}}}), "text", "", time.Now(), &out, &errOut)
	if code != 1 || errOut.String() != "glados: turn ended error: 401\n" {
		t.Errorf("code %d, stderr %q", code, errOut.String())
	}
}

func TestPrintInput(t *testing.T) {
	var errOut bytes.Buffer
	got, err := printInput("explain", strings.NewReader("log line\n"), &errOut)
	if err != nil || got != "explain\nlog line" {
		t.Errorf("%q %v", got, err)
	}
	if got, _ := printInput("", strings.NewReader("only stdin"), &errOut); got != "only stdin" {
		t.Errorf("%q", got)
	}

	// 管道一直不关也不来数据：等一会就不读了，和 Claude Code 一样提示一句。
	defer func(d time.Duration) { stdinWait = d }(stdinWait)
	stdinWait = 50 * time.Millisecond
	r, w := io.Pipe()
	defer w.Close()
	if got, err := printInput("hi", r, &errOut); got != "hi" || err != nil || !strings.Contains(errOut.String(), "no stdin data received") {
		t.Errorf("%q %v %q", got, err, errOut.String())
	}
}
