package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"iter"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/fakemodel"
	"github.com/estonshi/aperture-glados/internal/potat"
)

func testConfig(t *testing.T, url, workdir, configDir string) *config.Config {
	t.Helper()
	env := map[string]string{"GLADOS_API_KEY": "test", "GLADOS_BASE_URL": url}
	cfg, err := config.Load(config.Flags{Workdir: workdir, ConfigDir: configDir}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	cfg.PolicyPaths = nil // 不读本机的公司策略
	cfg.Trusted = true    // 启动时不问信任，TestTrustPrompt 单独测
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
	model := &fakemodel.Model{Replies: []fakemodel.Reply{
		{Tool: "Read", In: `{"file_path":"a.txt"}`},
		{Tool: "Edit", In: `{"file_path":"a.txt","old_string":"hello","new_string":"world"}`},
		{Text: "I changed hello to world in a.txt."},
		{Tool: "Edit", In: `{"file_path":"a.txt","old_string":"world","new_string":"again"}`},
		{Text: "Done again."},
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
	go func() { code <- repl(ctx, cfg, Options{}, term, out, out, nil) }()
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
	for _, want := range []string{"⏺ Read(a.txt)", "Allow Edit(a.txt)?\n" + red + "  1 - hello" + reset + "\n" + green + "  1 + world" + reset + "\n", "⏺ I changed hello to world in a.txt."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("screen lacks %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(out.String(), "Updated a.txt with 1 addition and 1 removal") || strings.Count(out.String(), "+ world") != 1 {
		t.Errorf("an approved edit shows the counts, not the diff again:\n%s", out.String()) // 审批时看过 diff 了
	}

	term2 := &fakeTerminal{lines: make(chan string, 1)}
	out2 := &screen{}
	go func() { code <- repl(ctx, cfg, Options{Continue: true}, term2, out2, out2, nil) }()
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
	if !strings.Contains(out2.String(), "Updated a.txt with 1 addition and 1 removal\n"+red+"      1 - world"+reset+"\n"+green+"      1 + again"+reset) {
		t.Errorf("an edit nobody approved shows its diff in the result:\n%s", out2.String())
	}
	if n := strings.Count(out2.String(), "Updated a.txt with 1 addition and 1 removal"); n != 2 {
		t.Errorf("the replayed history shows the earlier edit's counts too, got %d:\n%s", n, out2.String())
	}
	if b, _ := os.ReadFile(file); string(b) != "again\n" {
		t.Errorf("file is %q; screen:\n%s", b, out2.String())
	}
	if req := model.LastRequest(); !strings.Contains(req, "I changed hello to world in a.txt.") {
		t.Errorf("the resumed request lacks the earlier context: %s", req)
	}
}

// 指定主 agent 时启动标题带 @名字；--continue 不带 --agent 也按会话标签恢复同一个主 agent。
func TestMainAgentBannerAndContinue(t *testing.T) {
	model := &fakemodel.Model{Replies: []fakemodel.Reply{{Text: "first answer"}, {Text: "second answer"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	cfg := testConfig(t, srv.URL, work, confDir)
	cfg.Model.Name, cfg.Agent = "claude-opus-5-5", "Explore"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	code := make(chan int, 1)
	term := &fakeTerminal{lines: make(chan string, 1)}
	out := &screen{}
	go func() { code <- repl(ctx, cfg, Options{}, term, out, out, nil) }()
	out.waitFor(t, "GLaDOS · @Explore", 1)
	term.lines <- "look around"
	out.waitFor(t, "first answer", 1)
	close(term.lines)
	if c := <-code; c != 0 {
		t.Fatalf("exit code %d; screen:\n%s", c, out.String())
	}
	if req := model.LastRequest(); strings.Contains(req, `"name":"Write"`) || !strings.Contains(req, `"name":"Read"`) {
		t.Errorf("Explore's tools were not applied: %s", req)
	}

	// 第二个进程：--continue，命令行没给 agent，按上一轮会话的标签装配。
	resumed := *cfg
	resumed.Agent = ""
	term2 := &fakeTerminal{lines: make(chan string, 1)}
	out2 := &screen{}
	go func() { code <- repl(ctx, &resumed, Options{Continue: true}, term2, out2, out2, nil) }()
	out2.waitFor(t, "GLaDOS · @Explore", 1)
	term2.lines <- "again"
	out2.waitFor(t, "second answer", 1)
	close(term2.lines)
	if c := <-code; c != 0 {
		t.Fatalf("exit code %d; screen:\n%s", c, out2.String())
	}
	if req := model.LastRequest(); strings.Contains(req, `"name":"Write"`) || !strings.Contains(req, "first answer") {
		t.Errorf("the resumed session lost its agent or its history: %s", req)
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

// 没信任过的目录启动时问一次：不信任就退出，信任了记下来，下次不再问。
func TestTrustPrompt(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", t.TempDir(), t.TempDir())
	cfg.Trusted = false
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, answer := range []string{"2", "1"} {
		term := &fakeTerminal{lines: make(chan string, 1)}
		out := &screen{}
		code := make(chan int, 1)
		go func() { code <- repl(ctx, cfg, Options{}, term, out, out, nil) }()
		waitPrompt(t, term, "Choose 1-2: ")
		term.lines <- answer
		if answer == "1" {
			out.waitFor(t, "/help for commands", 1)
		}
		close(term.lines)
		if c := <-code; (c == 0) != (answer == "1") {
			t.Fatalf("answer %s: exit code %d; screen:\n%s", answer, c, out.String())
		}
	}
	again, err := config.Load(config.Flags{Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir}, func(string) string { return "" })
	if err != nil || !again.Trusted {
		t.Errorf("the trust was not saved: %v", err)
	}
}

// -p 跑斜杠命令照 CC 也算一轮：/context 直接出结果；skill 的 /名字 要等它带出的那一轮答完。
func TestPrintCommands(t *testing.T) {
	model := &fakemodel.Model{Replies: []fakemodel.Reply{{Text: "desk is tidy"}, {Text: "no such command"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	skill := filepath.Join(work, ".glados", "skills", "tidy", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("---\ndescription: Tidy things up.\n---\nTidy $ARGUMENTS"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, srv.URL, work, confDir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, c := range [][2]string{{"/context", "Context:"}, {"/tidy the desk", "desk is tidy"}, {"/nope", "no such command"}} { // 认不出的 /xxx 是普通的一句话
		prompt, want := c[0], c[1]
		var out, errOut bytes.Buffer
		if code := runPrint(ctx, cfg, Options{Print: true, Prompt: prompt}, strings.NewReader(""), &out, &errOut); code != 0 || !strings.Contains(out.String(), want) {
			t.Errorf("%s: code %d stdout %q stderr %q", prompt, code, out.String(), errOut.String())
		}
	}
	if !strings.Contains(model.LastRequest(), "/nope") {
		t.Errorf("the unknown command went to the model as text: %s", model.LastRequest())
	}
}

// 项目里的 MCP server 照 CC 启动时问一次，选择记进 .glados/settings.local.json，下次不再问。
func TestProjectMCPPrompt(t *testing.T) {
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, ".glados"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".glados", "mcp.json"), []byte(`{"mcpServers":{"proj":{"command":"glados-no-such-command"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, "http://127.0.0.1:1", work, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		term := &fakeTerminal{lines: make(chan string, 1)}
		out := &screen{}
		code := make(chan int, 1)
		go func() { code <- repl(ctx, cfg, Options{}, term, out, out, nil) }()
		if i == 0 {
			waitPrompt(t, term, "Choose 1-3: ")
			term.lines <- "3"
		}
		out.waitFor(t, "/help for commands", 1)
		close(term.lines)
		if c := <-code; c != 0 {
			t.Fatalf("exit %d:\n%s", c, out.String())
		}
		if i == 1 && strings.Contains(out.String(), "New MCP server found") {
			t.Error("asked again after the answer was saved")
		}
	}
	b, _ := os.ReadFile(filepath.Join(work, ".glados", "settings.local.json"))
	if !strings.Contains(string(b), `"disabledMcpjsonServers"`) || !strings.Contains(string(b), `"proj"`) {
		t.Errorf("settings.local.json: %s", b)
	}
}

// -p 没人能批：命中 ask 规则的调用照 Claude Code 拒掉，bypass 也一样，模型拿到拒绝、拿不到内容。
func TestPrintDeniesAskRule(t *testing.T) {
	for _, mode := range []string{"default", "bypassPermissions"} {
		model := &fakemodel.Model{Replies: []fakemodel.Reply{{Tool: "Read", In: `{"file_path":".env"}`}, {Text: "could not read it"}}}
		srv := httptest.NewServer(model)
		work, confDir := t.TempDir(), t.TempDir()
		if err := os.MkdirAll(filepath.Join(work, ".glados"), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{".env": "TOKEN=x\n", ".glados/settings.json": `{"permissions":{"ask":["Read(./.env)"]}}`} {
			if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cfg := testConfig(t, srv.URL, work, confDir)
		cfg.PermissionMode = mode
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var out, errOut bytes.Buffer
		if code := runPrint(ctx, cfg, Options{Print: true, Prompt: "read .env"}, strings.NewReader(""), &out, &errOut); code != 0 {
			t.Errorf("%s: code %d stderr %q", mode, code, errOut.String())
		}
		if req := model.LastRequest(); !strings.Contains(req, "No one is available to approve this call.") || strings.Contains(req, "TOKEN=x") {
			t.Errorf("%s: the read should be denied: %s", mode, req)
		}
		cancel()
		srv.Close()
	}
}
