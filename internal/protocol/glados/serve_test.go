package glados

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// host 扮演 App 的 provider：一行一个请求写进 stdin，从 stdout 读帧，每一行都必须是合法的 JSON。
type host struct {
	t      *testing.T
	in     *io.PipeWriter
	frames chan map[string]any
	events []map[string]any
	log    []map[string]any // 收到的事件原样留一份，waitEvent 不改它，黄金文件用
	raw    int              // potatos/event 通知的个数
	nextID int
	done   chan error
}

func startHost(t *testing.T, env map[string]string) *host {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &host{t: t, in: inW, frames: make(chan map[string]any, 256), done: make(chan error, 1)}
	go func() {
		h.done <- Serve(context.Background(), inR, outW, Options{Getenv: func(k string) string { return env[k] }, Version: "test"})
		outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var f map[string]any
			if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
				t.Errorf("stdout carried a line that is not JSON: %q", sc.Text())
				continue
			}
			h.frames <- f
		}
		close(h.frames)
	}()
	return h
}

func (h *host) next() map[string]any {
	h.t.Helper()
	select {
	case f, ok := <-h.frames:
		if !ok {
			h.t.Fatal("stdout closed")
		}
		if f["method"] == "potatos/event" {
			h.raw++
		}
		if f["method"] == "event" {
			ev := f["params"].(map[string]any)
			checkEvent(h.t, ev)
			h.events = append(h.events, ev)
			h.log = append(h.log, ev)
		}
		return f
	case <-time.After(15 * time.Second):
		h.t.Fatalf("timed out; events so far: %v", h.events)
	}
	return nil
}

// call 发一个请求，等到它的回复；中间到的事件记进 events。
func (h *host) call(method string, params any) (map[string]any, map[string]any) {
	h.t.Helper()
	h.nextID++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": h.nextID, "method": method, "params": params})
	if _, err := h.in.Write(append(b, '\n')); err != nil {
		h.t.Fatal(err)
	}
	for {
		f := h.next()
		if id, ok := f["id"].(float64); ok && int(id) == h.nextID {
			res, _ := f["result"].(map[string]any)
			e, _ := f["error"].(map[string]any)
			if e == nil {
				checkResult(h.t, method, res)
			}
			return res, e
		}
	}
}

// waitEvent 读到第一个满足条件的事件（之前已经收到的也算）。
func (h *host) waitEvent(typ string) map[string]any {
	h.t.Helper()
	for i := 0; ; i++ {
		for ; i < len(h.events); i++ {
			if h.events[i]["type"] == typ {
				ev := h.events[i]
				h.events[i] = map[string]any{"type": "seen:" + typ} // 下次等同一种事件要等新的
				return ev
			}
		}
		h.next()
		i--
	}
}

func types(evs []map[string]any) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e["type"].(string))
	}
	return out
}

// session/open 带 agent：整个会话按那个 agent 装配，session/info 报出来，模型那边看不到 Write。
func TestOpenWithAgent(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "looked around"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h.call("initialize", map[string]any{"protocolVersion": 1}); e != nil {
		t.Fatalf("initialize: %v", e)
	}
	if _, e := h.call("session/open", map[string]any{"cwd": work, "configDir": confDir, "agent": "Explore",
		"provider": map[string]any{"baseUrl": srv.URL, "model": "claude-opus-5-5"}}); e != nil {
		t.Fatalf("open: %v", e)
	}
	if ev := h.waitEvent("session"); ev["model"] != "claude-opus-5-5" {
		t.Errorf("session event %v", ev)
	}
	info, e := h.call("session/info", map[string]any{})
	if e != nil || info["agent"] != "Explore" {
		t.Fatalf("session/info: %v %v", info, e)
	}
	if _, e := h.call("session/send", map[string]any{"text": "hi"}); e != nil {
		t.Fatalf("send: %v", e)
	}
	h.waitEvent("done")
	reqs := model.Requests()
	var sawRead bool
	for _, body := range reqs {
		if strings.Contains(body, `"name":"Write"`) || strings.Contains(body, `"name":"Edit"`) {
			t.Errorf("Explore was offered a write tool: %s", body)
		}
		sawRead = sawRead || strings.Contains(body, `"name":"Read"`)
	}
	if !sawRead {
		t.Error("Read was not offered to the model")
	}
	if _, e := h.call("session/close", map[string]any{}); e != nil {
		t.Fatalf("close: %v", e)
	}
	if err := <-h.done; err != nil {
		t.Errorf("Serve: %v", err)
	}
}

// 主 agent 换了模型时，宿主只改思考强度不会把模型换回 provider.model；恢复后也还是 agent 的模型。
func TestAgentModelSurvivesEffortChange(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "one"}, {Text: "two"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	dir := filepath.Join(confDir, "agents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tuned.md"),
		[]byte("---\nname: tuned\ndescription: tuned agent\nmodel: agent-model\n---\nAnswer briefly.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	res, e := h.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"agent": "tuned"}))
	if e != nil {
		t.Fatalf("open: %v", e)
	}
	sid := res["sessionId"].(string)
	if ev := h.waitEvent("session"); ev["model"] != "agent-model" {
		t.Errorf("session event model %v", ev["model"])
	}
	h.waitEvent("config_options")
	h.turn("u1", "hi")
	if req := model.LastRequest(); !strings.Contains(req, `"model":"agent-model"`) {
		t.Errorf("the first turn used %s", req)
	}

	// 只改强度：模型的另外一半照旧。
	if _, e := h.call("session/setConfig", map[string]any{"kind": "effort", "value": "low"}); e != nil {
		t.Fatalf("setConfig: %v", e)
	}
	if ev := h.waitEvent("config_options"); ev["effort"] != "low" {
		t.Errorf("config_options %v", ev)
	}
	h.turn("u2", "again")
	if req := model.LastRequest(); !strings.Contains(req, `"model":"agent-model"`) || strings.Contains(req, `"model":"claude-opus-5-5"`) {
		t.Errorf("changing the effort switched the model back: %s", req)
	}
	if _, e := h.call("session/close", map[string]any{}); e != nil {
		t.Fatalf("close: %v", e)
	}
	<-h.done

	// 恢复：按会话标签重新套 agent，模型仍是它的。
	h2 := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h2.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"resume": map[string]any{"sessionId": sid}})); e != nil {
		t.Fatalf("resume: %v", e)
	}
	if ev := h2.waitEvent("session"); ev["model"] != "agent-model" {
		t.Errorf("resumed session event model %v", ev["model"])
	}
	if ev := h2.waitEvent("config_options"); ev["model"] != "agent-model" {
		t.Errorf("resumed config_options %v", ev)
	}
	h2.call("session/close", map[string]any{})
	<-h2.done
}

// session/open 的 agent 写错时回参数错误，宿主能直接给用户看。
func TestOpenUnknownAgent(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute}
	srv := httptest.NewServer(model)
	defer srv.Close()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h.call("initialize", map[string]any{"protocolVersion": 1}); e != nil {
		t.Fatalf("initialize: %v", e)
	}
	_, e := h.call("session/open", map[string]any{"cwd": t.TempDir(), "configDir": t.TempDir(), "agent": "no-such-agent",
		"provider": map[string]any{"baseUrl": srv.URL, "model": "claude-opus-5-5"}})
	if e == nil || e["code"] != -32602.0 {
		t.Fatalf("open with an unknown agent: %v", e)
	}
	_ = h.in.Close() // 没开成会话，session/close 也是 CodeNotOpen；关掉 stdin 结束进程
	<-h.done
}

// TestSendApproveToolDone 是 M5 的验收：脚本通过 stdin 喂 JSON-RPC、读 stdout，跑通「发消息 → 审批 → 工具 → done」。
func TestSendApproveToolDone(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Tool: "Read", In: `{"file_path":"a.txt"}`},
		{Tool: "Edit", In: `{"file_path":"a.txt","old_string":"hello","new_string":"world"}`},
		{Text: "Changed it."},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})

	res, e := h.call("initialize", map[string]any{"protocolVersion": 1, "client": map[string]any{"name": "test"}})
	if e != nil || res["protocolVersion"] != 1.0 || res["spec"] != potat.SpecVersion() || res["spec"] == "" {
		t.Fatalf("initialize: %v %v", res, e)
	}
	if _, e := h.call("session/send", map[string]any{"text": "hi"}); e == nil || e["code"] != -32003.0 {
		t.Errorf("send before open: %v", e)
	}
	res, e = h.call("session/open", map[string]any{"cwd": work, "configDir": confDir, "provider": map[string]any{"baseUrl": srv.URL, "model": "claude-opus-5-5"}})
	if e != nil {
		t.Fatalf("open: %v", e)
	}
	sid := res["sessionId"].(string)
	if ev := h.waitEvent("session"); ev["sessionId"] != sid || ev["cwd"] != work {
		t.Errorf("session event %v", ev)
	}
	h.waitEvent("commands")
	h.waitEvent("capabilities")

	if _, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "change hello to world"}); e != nil {
		t.Fatalf("send: %v", e)
	}
	if ev := h.waitEvent("user_anchor"); ev["messageId"] != "u1" {
		t.Errorf("user_anchor %v", ev)
	}
	if ev := h.waitEvent("message_read"); ev["messageId"] != "u1" {
		t.Errorf("message_read %v", ev)
	}
	if ev := h.waitEvent("tool_call"); ev["name"] != "Read" || ev["kind"] != "read" || ev["title"] != "Read: a.txt" {
		t.Errorf("read card %v", ev)
	}
	h.waitEvent("tool_result")
	edit := h.waitEvent("tool_call")
	perm := h.waitEvent("permission_request")
	if perm["toolCallId"] != edit["id"] || perm["toolName"] != "Edit" || len(perm["options"].([]any)) != 4 {
		t.Fatalf("permission_request %v for card %v", perm, edit)
	}
	if _, e := h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}}); e != nil {
		t.Fatalf("respond: %v", e)
	}
	if ev := h.waitEvent("tool_result"); ev["id"] != edit["id"] || ev["status"] != "completed" {
		t.Errorf("edit result %v", ev)
	}
	h.waitEvent("text_delta")
	h.waitEvent("usage")
	if ev := h.waitEvent("done"); ev["stopReason"] != "end_turn" {
		t.Errorf("done %v", ev)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "a.txt")); string(b) != "world\n" {
		t.Errorf("file is %q", b)
	}
	mark := len(h.events)
	if _, e := h.call("session/send", map[string]any{"messageId": "u2", "text": "/help"}); e != nil {
		t.Fatalf("send /help: %v", e)
	}
	for len(h.events) <= mark {
		h.next()
	}
	if h.events[mark]["type"] != "user_anchor" {
		t.Errorf("an immediate command's output came before its user_anchor: %v (App drops done until the anchor)", h.events[mark:])
	}
	for ev := h.waitEvent("text_delta"); !strings.Contains(ev["text"].(string), "/compact"); ev = h.waitEvent("text_delta") {
	}
	h.waitEvent("done")
	if _, e := h.call("session/close", map[string]any{}); e != nil {
		t.Fatalf("close: %v", e)
	}
	if err := <-h.done; err != nil {
		t.Errorf("Serve: %v", err)
	}

	// 另起一个进程恢复它：id 不变；fork 出来的是新 id。
	for _, c := range []struct {
		key  string
		same bool
	}{{"resume", true}, {"fork", false}} {
		h2 := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
		res, e := h2.call("session/open", map[string]any{"cwd": work, "configDir": confDir, "provider": map[string]any{"baseUrl": srv.URL, "model": "claude-opus-5-5"}, c.key: map[string]any{"sessionId": sid}})
		if e != nil || (res["sessionId"] == sid) != c.same {
			t.Errorf("%s: %v %v", c.key, res, e)
		}
		h2.call("session/close", map[string]any{})
		<-h2.done
	}
}
