package glados

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
)

func testOpen(work, confDir, url string, extra map[string]any) map[string]any {
	p := map[string]any{"cwd": work, "configDir": confDir, "provider": map[string]any{"baseUrl": url, "model": "claude-opus-5-5", "effort": "high"}}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

// turn 发一条消息，等这一轮的 done。
func (h *host) turn(id, text string) map[string]any {
	h.t.Helper()
	if _, e := h.call("session/send", map[string]any{"messageId": id, "text": text}); e != nil {
		h.t.Fatalf("send %s: %v", id, e)
	}
	return h.waitEvent("done")
}

func TestSessionControls(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Tool: "Read", In: `{"file_path":"a.txt"}`},
		{Tool: "Edit", In: `{"file_path":"a.txt","old_string":"hello","new_string":"world"}`},
		{Text: "done one"},
		{Tool: "Write", In: `{"file_path":"b.txt","content":"new\n"}`},
		{Text: "done two"},
		{Text: "done three"},
		{Text: "forked reply"},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	a, b := filepath.Join(work, "a.txt"), filepath.Join(work, "b.txt")
	if err := os.WriteFile(a, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GLADOS_API_KEY": "test"}
	h := startHost(t, env)
	res, e := h.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"permissionMode": "acceptEdits"}))
	if e != nil {
		t.Fatal(e)
	}
	sid := res["sessionId"].(string)
	if ev := h.waitEvent("config_options"); ev["mode"] != "acceptEdits" || ev["effort"] != "high" || len(ev["modes"].([]any)) != 5 {
		t.Errorf("config_options at open %v", ev)
	}

	// 改模式：结果由 config_options 报回来；auto 不认。
	if _, e := h.call("session/setPermissionMode", map[string]any{"mode": "plan"}); e != nil {
		t.Fatal(e)
	}
	if ev := h.waitEvent("config_options"); ev["mode"] != "plan" {
		t.Errorf("mode change %v", ev)
	}
	if _, e := h.call("session/setPermissionMode", map[string]any{"mode": "auto"}); e == nil || e["code"] != -32602.0 {
		t.Errorf("auto: %v", e)
	}
	h.call("session/setPermissionMode", map[string]any{"mode": "acceptEdits"})
	h.waitEvent("config_options")

	// 改配置。
	if res, e := h.call("session/setConfig", map[string]any{"kind": "effort", "value": "low"}); e != nil || res["applied"] != "next_turn" {
		t.Errorf("effort: %v %v", res, e)
	}
	if ev := h.waitEvent("config_options"); ev["effort"] != "low" {
		t.Errorf("effort event %v", ev)
	}
	if res, e := h.call("session/setConfig", map[string]any{"kind": "window", "value": "300000"}); e != nil || res["applied"] != "next_call" {
		t.Errorf("window: %v %v", res, e)
	}
	if _, e := h.call("session/setConfig", map[string]any{"kind": "window", "value": "lots"}); e == nil {
		t.Error("a window that is not a number should fail")
	}

	h.turn("u1", "change hello to world")
	h.turn("u2", "create b.txt")
	if got, _ := os.ReadFile(b); string(got) != "new\n" {
		t.Fatalf("b.txt is %q", got)
	}

	if res, e := h.call("session/contextUsage", map[string]any{}); e != nil || res["max"] != 300000.0 || res["used"].(float64) <= 0 {
		t.Errorf("contextUsage %v %v", res, e)
	}
	if res, e := h.call("session/info", map[string]any{}); e != nil || len(res["context"].(map[string]any)["categories"].([]any)) == 0 {
		t.Errorf("info %v %v", res, e)
	}
	h.call("session/send", map[string]any{"messageId": "c1", "text": "/context"})
	if ev := h.waitEvent("card"); ev["card"].(map[string]any)["kind"] != "context" {
		t.Errorf("card %v", ev)
	}
	h.waitEvent("done")

	// 回滚：先预演，文件不动；再真退到 u2 之前，b.txt 消失，对话里没有它了。
	res, e = h.call("session/rewind", map[string]any{"at": map[string]any{"before": "u1"}, "dryRun": true})
	if e != nil || res["ok"] != true || len(res["files"].([]any)) != 2 {
		t.Errorf("dry run %v %v", res, e)
	}
	if got, _ := os.ReadFile(a); string(got) != "world\n" {
		t.Errorf("a dry run changed a.txt: %q", got)
	}
	mark := len(h.events)
	res, e = h.call("session/rewind", map[string]any{"at": map[string]any{"before": "u2"}})
	if e != nil || res["ok"] != true {
		t.Fatalf("rewind %v %v", res, e)
	}
	time.Sleep(100 * time.Millisecond)
	h.call("session/contextUsage", map[string]any{}) // 把回滚时发出的事件都收进来
	for _, ev := range h.events[mark:] {
		if ev["type"] == "text_delta" {
			t.Errorf("the rewind republished kept text as new output: %v", ev) // 回滚把留下的行复制进新 epoch，不能再当新回复发
		}
	}
	if _, err := os.Stat(b); !os.IsNotExist(err) {
		t.Errorf("b.txt should be gone: %v", err)
	}
	if got, _ := os.ReadFile(a); string(got) != "world\n" {
		t.Errorf("a.txt is %q; only u2 was rewound", got)
	}
	if res, _ := h.call("session/rewind", map[string]any{"at": map[string]any{"before": "u2"}}); res["ok"] != false {
		t.Errorf("rewinding past a dropped message: %v", res)
	}
	if res, _ := h.call("session/rewind", map[string]any{"at": map[string]any{"upTo": nil}}); res["ok"] != false {
		t.Errorf("upTo: %v", res)
	}
	h.turn("u3", "anything else?")
	if req := model.LastRequest(); strings.Contains(req, "done two") || !strings.Contains(req, "done one") {
		t.Errorf("after the rewind the model still sees u2's turn, or lost u1's: %s", req)
	}

	// 后台任务：没有这个调用、这个任务。
	if res, _ := h.call("session/toBackground", map[string]any{"toolCallId": "nope"}); res["backgrounded"] != false {
		t.Errorf("toBackground %v", res)
	}
	if _, e := h.call("session/stopTask", map[string]any{"taskId": "nope"}); e == nil || e["code"] != -32602.0 {
		t.Errorf("stopTask %v", e)
	}
	if _, e := h.call("session/taskOutput", map[string]any{"taskId": "nope"}); e == nil {
		t.Error("taskOutput of an unknown task should fail")
	}
	h.call("session/close", map[string]any{})
	<-h.done

	// 分叉到 u3 之前：新会话里有 u1 的那一轮，没有 u3。
	h2 := startHost(t, env)
	res, e = h2.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"fork": map[string]any{"sessionId": sid, "before": "u3"}}))
	if e != nil || res["sessionId"] == sid {
		t.Fatalf("fork %v %v", res, e)
	}
	h2.turn("f1", "go on")
	if req := model.LastRequest(); strings.Contains(req, "anything else?") || !strings.Contains(req, "done one") {
		t.Errorf("the fork should hold u1's turn and not u3: %s", req)
	}
	if res, _ := h2.call("session/rewind", map[string]any{"at": map[string]any{"before": "u3"}}); res["ok"] != false {
		t.Errorf("u3 is not in the fork: %v", res)
	}
	h2.call("session/close", map[string]any{})
	<-h2.done

	// upTo 是 App 对 GLaDOS 的写法：留下那一整轮。u1 那轮之后是 u3，所以和 before u3 一样；最后一轮之后就是整段复制。
	for _, c := range []struct {
		upTo     string
		hasU3    bool
		lastWord string
	}{{"u1", false, "forked one"}, {"u3", true, "forked two"}} {
		model.Replies = append(model.Replies, fakemodel.Reply{Text: c.lastWord})
		h3 := startHost(t, env)
		if _, e := h3.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"fork": map[string]any{"sessionId": sid, "upTo": c.upTo}})); e != nil {
			t.Fatalf("fork upTo %s: %v", c.upTo, e)
		}
		h3.turn("f-"+c.upTo, "go on")
		if req := model.LastRequest(); strings.Contains(req, "anything else?") != c.hasU3 || !strings.Contains(req, "done one") {
			t.Errorf("fork upTo %s: %s", c.upTo, req)
		}
		h3.call("session/close", map[string]any{})
		<-h3.done
	}
	h4 := startHost(t, env)
	if _, e := h4.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"fork": map[string]any{"sessionId": sid, "upTo": "nope"}})); e == nil {
		t.Error("forking up to an unknown message should fail")
	}
	h4.in.Close()
	<-h4.done
}

func TestSideQuestion(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "main answer"}, {Text: "side answer"}, {Text: "main again"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1, "options": map[string]any{"rawEvents": true}})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "first question")
	if h.raw == 0 {
		t.Error("rawEvents was asked for but no potatos/event came")
	}
	res, e := h.call("session/sideQuestion", map[string]any{"question": "quick one?"})
	if e != nil || res["ok"] != true || res["text"] != "side answer" {
		t.Fatalf("sideQuestion %v %v", res, e)
	}
	req := model.LastRequest()
	if !strings.Contains(req, "This is a side chat branched off the main session") || !strings.Contains(req, "main answer") {
		t.Errorf("the side chat should carry the note and the main context: %s", req)
	}
	h.turn("u2", "back to work")
	if req := model.LastRequest(); strings.Contains(req, "side answer") || strings.Contains(req, "quick one?") {
		t.Errorf("the side exchange leaked into the main conversation: %s", req)
	}
	for _, ev := range h.events {
		if ev["type"] == "text_delta" && strings.Contains(ev["text"].(string), "side") {
			t.Errorf("the side answer was streamed as main text: %v", ev)
		}
	}
	if _, e := h.call("session/cancelSideQuestion", map[string]any{}); e != nil {
		t.Errorf("cancel with nothing running: %v", e)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// 旁路选到别家的档时按那家的协议连：主会话走 Anthropic，旁路的那家是 OpenAI Chat。
func TestSideQuestionOtherAPI(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "main answer"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	var paths []string
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m2","choices":[{"index":0,"delta":{"role":"assistant","content":"chat side"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m2","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer chat.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "first question")
	pick := map[string]any{"model": "m2", "provider": map[string]any{"baseUrl": chat.URL + "/v1", "apiKey": "k2", "api": "openai.chat"}}
	res, e := h.call("session/sideQuestion", map[string]any{"question": "quick one?", "pick": pick})
	if e != nil || res["ok"] != true || res["text"] != "chat side" {
		t.Fatalf("sideQuestion %v %v", res, e)
	}
	if !slices.Contains(paths, "/v1/chat/completions") {
		t.Errorf("the side question should go over chat completions: %v", paths)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// 小窗来的旁路带 live：工具卡带着编号推出来、不进主会话；模式带来的审批直接放行，配置写明的 ask 不问人直接拒；不带 live 不推。
func TestSideQuestionLive(t *testing.T) {
	work, confDir := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(work, "a.txt"), "hello\n")
	writeTestFile(t, filepath.Join(confDir, "settings.json"), `{"permissions":{"ask":["WebFetch(domain:example.invalid)"]}}`)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "side page") }))
	defer page.Close()
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Text: "main answer"},
		{Tool: "Read", In: `{"file_path":"a.txt"}`},
		{Tool: "WebFetch", In: fmt.Sprintf(`{"url":%q,"prompt":"p"}`, page.URL)},
		{Text: "the page says side page"},
		{Tool: "WebFetch", In: `{"url":"https://example.invalid/x","prompt":"p"}`},
		{Text: "side answer"},
		{Tool: "Read", In: `{"file_path":"a.txt"}`},
		{Text: "quiet answer"},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "first question")
	before := len(h.events)
	res, e := h.call("session/sideQuestion", map[string]any{"question": "look", "live": "r1"})
	if e != nil || res["ok"] != true || res["text"] != "side answer" {
		t.Fatalf("sideQuestion %v %v", res, e)
	}
	var got []string
	for _, ev := range h.events[before:] {
		switch ev["type"] {
		case "side_event":
			in := ev["event"].(map[string]any)
			if ev["rid"] != "r1" {
				t.Errorf("rid %v", ev["rid"])
			}
			name, _ := in["name"].(string) // tool_result 没有 name
			got = append(got, name+":"+in["status"].(string))
		case "tool_call", "tool_result", "permission_request":
			t.Errorf("the side chat leaked into the main session: %v", ev)
		}
	}
	if strings.Join(got, ",") != "Read:in_progress,:completed,WebFetch:in_progress,:completed,WebFetch:in_progress,:failed" {
		t.Errorf("side events %v", got)
	}
	if !strings.Contains(model.LastRequest(), "This is a side chat, where calls that need approval are not allowed") {
		t.Errorf("the denied fetch should tell the model why: %s", model.LastRequest())
	}
	before = len(h.events)
	if res, e := h.call("session/sideQuestion", map[string]any{"question": "again", "history": []any{map[string]any{"question": "look", "response": "side answer"}}}); e != nil || res["text"] != "quiet answer" {
		t.Fatalf("sideQuestion without live %v %v", res, e)
	}
	for _, ev := range h.events[before:] {
		if ev["type"] == "side_event" {
			t.Errorf("no live, but a side event came: %v", ev)
		}
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 项目 settings 里的 ask 规则照 CC 先于模式自带的放行：读 .env 要审批、拒掉后模型拿到拒绝，读别的文件不问。
func TestAskRuleBeatsModeAllow(t *testing.T) {
	work, confDir := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(work, ".env"), "TOKEN=x\n")
	writeTestFile(t, filepath.Join(work, "a.txt"), "hello\n")
	if err := os.MkdirAll(filepath.Join(work, ".glados"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(work, ".glados", "settings.json"), `{"permissions":{"ask":["Read(./.env)"]}}`)
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Tool: "Read", In: `{"file_path":".env"}`},
		{Tool: "Read", In: `{"file_path":"a.txt"}`},
		{Text: "done"},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	if _, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "read them"}); e != nil {
		t.Fatal(e)
	}
	env := h.waitEvent("tool_call")
	perm := h.waitEvent("permission_request")
	if perm["toolCallId"] != env["id"] || perm["toolName"] != "Read" {
		t.Fatalf("permission_request %v for card %v", perm, env)
	}
	if _, e := h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": map[string]any{"outcome": "selected", "optionId": "reject_once"}}); e != nil {
		t.Fatal(e)
	}
	h.waitEvent("done")
	for _, ev := range h.events {
		if ev["type"] == "permission_request" && ev["requestId"] != perm["requestId"] {
			t.Errorf("reading a.txt should not ask: %v", ev)
		}
	}
	if req := model.LastRequest(); !strings.Contains(req, "The user denied this call.") || strings.Contains(req, "TOKEN=x") {
		t.Errorf("the model should get the denial and not the file: %s", req)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// 模型流到一半出错重试：已经发出去的半段正文和思考照原样撤回，App 上只留重试后的那段。
func TestTextRetract(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Thinking: "let me see", Text: "half of it", Cut: true}, {Text: "the full answer"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "go")
	var text, thinking string
	var retracts []string
	for _, ev := range h.events {
		switch ev["type"] {
		case "text_delta":
			text += ev["text"].(string)
		case "thinking":
			thinking += ev["text"].(string)
		case "text_retract":
			r := ev["text"].(string)
			retracts = append(retracts, fmt.Sprint(ev["thinking"] == true, ":", r))
			if ev["thinking"] == true {
				thinking = strings.TrimSuffix(thinking, r)
			} else {
				text = strings.TrimSuffix(text, r)
			}
		}
	}
	if strings.Join(retracts, ",") != "false:half of it,true:let me see" {
		t.Errorf("retracts %v", retracts)
	}
	if text != "the full answer" || thinking != "" {
		t.Errorf("after the retracts the App would show text %q thinking %q", text, thinking)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// /usage 的卡片带上调模型用时、总时长和 Edit、Write 累计增删的行数，不带花费（glados 不知道价格）。
func TestUsageCardNumbers(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Tool: "Write", In: `{"file_path":"a.txt","content":"a\nb\nc\n"}`},
		{Tool: "Edit", In: `{"file_path":"a.txt","old_string":"b\n","new_string":"x\ny\n"}`},
		{Text: "done"},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"permissionMode": "bypassPermissions"})); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "write and edit")
	time.Sleep(20 * time.Millisecond)
	h.turn("u2", "/usage")
	var got map[string]any
	for _, ev := range h.events {
		if ev["type"] == "card" {
			got = ev["card"].(map[string]any)
		}
	}
	if got == nil || got["kind"] != "usage" {
		t.Fatalf("no usage card: %v", h.events)
	}
	if _, ok := got["costUSD"]; ok {
		t.Errorf("costUSD should be left out: %v", got)
	}
	if got["added"] != 5.0 || got["removed"] != 1.0 {
		t.Errorf("added %v removed %v, want 5 and 1", got["added"], got["removed"])
	}
	if api, total := got["apiMs"].(float64), got["totalMs"].(float64); api < 0 || total < 20 || api > total {
		t.Errorf("apiMs %v totalMs %v", api, total)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// resume.at 跟 fork 一样认 {before} 和 {upTo}：恢复以后对话原地截到那里，模型看不到后面的。
func TestResumeAt(t *testing.T) {
	for _, at := range []map[string]any{{"before": "u2"}, {"upTo": "u1"}} {
		model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "one"}, {Text: "two"}, {Text: "three"}}}
		srv := httptest.NewServer(model)
		work, confDir := t.TempDir(), t.TempDir()
		h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
		h.call("initialize", map[string]any{"protocolVersion": 1})
		res, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil))
		if e != nil {
			t.Fatal(e)
		}
		sid := res["sessionId"].(string)
		h.turn("u1", "first question")
		h.turn("u2", "second question")
		h.call("session/close", map[string]any{})
		<-h.done

		h = startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
		h.call("initialize", map[string]any{"protocolVersion": 1})
		if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"resume": map[string]any{"sessionId": sid, "at": at}})); e != nil {
			t.Fatalf("%v: %v", at, e)
		}
		h.turn("u3", "third question")
		if req := model.LastRequest(); !strings.Contains(req, "first question") || strings.Contains(req, "second question") || strings.Contains(req, `"two"`) {
			t.Errorf("%v: the resumed session should end after the first exchange: %s", at, req)
		}
		h.call("session/close", map[string]any{})
		<-h.done
		srv.Close()
	}
}

// 被 UserPromptSubmit hook 拦下的消息没进对话：回滚到它不报「压缩之前」；它后面进了对话的照样退掉。
func TestRewindHookBlockedMessage(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "one"}, {Text: "three"}, {Text: "four"}, {Text: "six"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	hook := filepath.Join(confDir, "block.sh")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ngrep -q BLOCKME && { echo blocked by test >&2; exit 2; }\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	settings := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"` + hook + `"}]}]}}`
	if err := os.WriteFile(filepath.Join(confDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	rewind := func(before string) {
		t.Helper()
		res, e := h.call("session/rewind", map[string]any{"at": map[string]any{"before": before}})
		if e != nil || res["ok"] != true {
			t.Fatalf("rewind before %s: %v %v", before, res, e)
		}
	}
	h.turn("u1", "first question")
	h.turn("u2", "BLOCKME second")
	if !strings.Contains(fmt.Sprint(h.waitEvent("error")["message"]), "被 hook 拦下") {
		t.Fatal("the blocked prompt should be reported")
	}
	h.turn("u3", "third question")
	rewind("u2") // u2 没进对话，对话要退到 u3 之前
	h.turn("u4", "fourth question")
	if req := model.LastRequest(); !strings.Contains(req, "first question") || strings.Contains(req, "third question") || strings.Contains(req, "BLOCKME") {
		t.Errorf("after rewinding before the blocked message the third exchange should be gone: %s", req)
	}
	h.turn("u5", "BLOCKME fifth")
	rewind("u5") // 最后一条被拦的，对话里没东西可退
	h.turn("u6", "sixth question")
	if req := model.LastRequest(); !strings.Contains(req, "fourth question") || strings.Contains(req, "BLOCKME") {
		t.Errorf("rewinding a lone blocked message should leave the conversation as it was: %s", req)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// hook 的 systemMessage 转成 notice 发给 App，给模型的 additionalContext 不发。
func TestHookSystemMessageNotice(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "ok"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	hook := filepath.Join(confDir, "notice.sh")
	out := `{"systemMessage":"[guard] link a ticket","hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"for the model only"}}`
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat >/dev/null\necho '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	settings := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"` + hook + `"}]}]}}`
	if err := os.WriteFile(filepath.Join(confDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "hello")
	n := h.waitEvent("notice")
	if n["text"] != "[guard] link a ticket" || !strings.HasPrefix(fmt.Sprint(n["source"]), "hook:") {
		t.Fatalf("hook systemMessage should arrive as a notice: %v", n)
	}
	if req := model.LastRequest(); !strings.Contains(req, "for the model only") {
		t.Errorf("additionalContext should still reach the model: %s", req)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}
