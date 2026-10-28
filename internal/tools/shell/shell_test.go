//go:build unix

package shell

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

type callResult struct {
	text  string
	isErr bool
}

// counterIDs 让任务 id 可预测（task_1 …），脚本里才能写 BashOutput 的参数。
type counterIDs struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *counterIDs) NewID(prefix string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[prefix]++
	return fmt.Sprintf("%s_%d", prefix, c.n[prefix])
}

// runTurns 用脚本化模型依次跑每一轮，返回每个工具调用的结果；between 在每轮之后调用。
func runTurns(t *testing.T, m *Manager, between func(turn int), turns ...[][]providertest.Step) (map[string]callResult, *kernel.Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	var scripts [][]providertest.Step
	for _, turn := range turns {
		scripts = append(scripts, turn...)
	}
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, scripts...)
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}), kernel.WithIDGenerator(&counterIDs{}),
		kernel.WithTool(m.Bash()), kernel.WithTool(m.BashOutput()), kernel.WithTool(m.KillShell()), m.SessionEndHook())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ag.Close(context.Background()) })
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]callResult{}
	for i := range turns {
		if i > 0 && between != nil {
			between(i)
		}
		for ev, err := range sess.Run(ctx, kernel.Text("go")) {
			if err != nil {
				t.Fatal(err)
			}
			if d, ok := ev.Data.(*event.ToolCompleted); ok && len(ev.Path) == 0 {
				got[d.CallID] = callResult{(message.Message{Content: d.Content}).Text(), d.IsError}
			}
		}
	}
	return got, sess
}

func bash(id, input string) []providertest.Step { return toolSteps(id, "Bash", input) }

func TestBashPersistentShell(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(t.TempDir(), "env.sh")
	if err := os.WriteFile(env, []byte("export GLADOS_TEST_ENV=from-env-file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_ENV_FILE", env)
	m := NewManager(dir)
	got, _ := runTurns(t, m, nil, [][]providertest.Step{
		bash("c1", `{"command":"mkdir -p sub && cd sub && export FOO=bar && echo hi"}`),
		bash("c2", `{"command":"pwd; echo \"$FOO\""}`),
		bash("c3", `{"command":"echo oops >&2; (exit 3)"}`),
		bash("c4", `{"command":"if then"}`),
		bash("c5", `{"command":"echo \"$FOO\""}`),
		bash("c6", `{"command":"cd /"}`),
		bash("c7", `{"command":"pwd"}`),
		bash("c8", `{"command":"sleep 5","timeout":300}`),
		bash("c9", `{"command":"pwd; echo \"x$FOO\""}`),
		bash("c10", `{"command":"exit 7"}`),
		bash("c11", `{"command":"echo $GLADOS_TEST_ENV"}`),
		textSteps("done"),
	})

	check := func(id, want string, isErr bool) {
		t.Helper()
		r := got[id]
		if r.isErr != isErr || !strings.Contains(r.text, want) {
			t.Errorf("%s: got (%q, error=%v), want %q with error=%v", id, r.text, r.isErr, want, isErr)
		}
	}
	check("c1", "hi", false)
	check("c2", "/sub\nbar", false)
	check("c3", "oops\nExit code 3", true)
	check("c4", "syntax error", true) // bash 3.2 的 eval 返回 1，新版返回 2，只看报错
	check("c5", "bar", false)
	if strings.Contains(got["c5"].text, "restarted") {
		t.Error("a syntax error should not kill the shell")
	}
	check("c6", "Shell cwd was reset to "+dir, false)
	check("c7", dir, false)
	check("c8", "timed out after 300ms", true)
	check("c9", "The shell was restarted", false)
	if !strings.Contains(got["c9"].text, dir+"\nx\n") {
		t.Errorf("c9: want cwd kept and FOO gone, got %q", got["c9"].text)
	}
	check("c10", "The shell exited", true)
	check("c11", "from-env-file", false)
}

func TestBashBackground(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	waitForOutput := func(int) {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			m.mu.Lock()
			o := m.outputs["task_1"]
			m.mu.Unlock()
			if o != nil {
				if b, _ := os.ReadFile(o.path); strings.Contains(string(b), "started") {
					return
				}
			}
		}
		t.Error("background command produced no output")
	}
	got, sess := runTurns(t, m, waitForOutput,
		[][]providertest.Step{bash("c1", `{"command":"echo started; sleep 30","background":true}`), textSteps("ok")},
		[][]providertest.Step{
			toolSteps("c2", "BashOutput", `{"bash_id":"task_1"}`),
			toolSteps("c3", "KillShell", `{"shell_id":"task_1"}`),
			toolSteps("c4", "BashOutput", `{"bash_id":"nope"}`),
			bash("c5", `{"command":"echo foreground still works"}`),
			textSteps("ok"),
		})
	if !strings.Contains(got["c1"].text, "task_1") {
		t.Fatalf("c1 should report the task id: %q", got["c1"].text)
	}
	if r := got["c2"]; r.isErr || r.text != "Status: running\nstarted\n" {
		t.Errorf("c2: %+v", r)
	}
	if r := got["c3"]; r.isErr || r.text != "Stopping task_1." {
		t.Errorf("c3: %+v", r)
	}
	if r := got["c4"]; !r.isErr || !strings.Contains(r.text, "No background command") {
		t.Errorf("c4: %+v", r)
	}
	if r := got["c5"]; r.isErr || !strings.Contains(r.text, "foreground still works") {
		t.Errorf("c5: %+v", r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := sess.Tasks().Wait(ctx, "task_1")
	if err != nil || info.Status != kernel.TaskCanceled {
		t.Fatalf("task_1 after KillShell: %+v %v", info, err)
	}
	m.mu.Lock()
	o := m.outputs[info.ID]
	m.mu.Unlock()
	if out, _ := os.ReadFile(o.path); !strings.Contains(string(out), "started") {
		t.Errorf("background output: %q", out)
	}
}

// 前台 shell 被挪到后台的命令占着时，下一条命令换一个新 shell，目录沿用。
func TestAcquireBusyShell(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	first, note, err := m.acquire("s")
	if err != nil || note != "" {
		t.Fatal(note, err)
	}
	second, note, err := m.acquire("s")
	if err != nil || first == second || !strings.Contains(note, "previous one is still running") {
		t.Fatalf("got same shell=%v note=%q err=%v", first == second, note, err)
	}
	m.release(second)
	m.release(first) // 已退役，放开时关掉
	if first.alive() {
		t.Error("retired shell should be closed once its command ends")
	}
	m.closeSession("s")
	if second.alive() {
		t.Error("closeSession should close the shell")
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

func TestCdIntoExtraDir(t *testing.T) {
	dir, extra := t.TempDir(), t.TempDir()
	m := NewManager(dir, extra)
	got, _ := runTurns(t, m, nil, [][]providertest.Step{bash("c1", `{"command":"cd `+extra+` && pwd"}`), textSteps("done")})
	if r := got["c1"]; r.isErr || strings.Contains(r.text, "reset") || !strings.Contains(r.text, extra) {
		t.Errorf("cd into an added directory should stick: %+v", r)
	}
}
