package glados

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
)

// titleRoute 接住后台起标题的请求，它和对话的轮次并发，不能占顺序回放的回复。
func titleRoute(body string) (fakemodel.Reply, bool) {
	if strings.Contains(body, "Write a title for this conversation") {
		return fakemodel.Reply{Text: "A title"}, true
	}
	return fakemodel.Reply{}, false
}

func TestTitleAndSuggestion(t *testing.T) {
	var hints atomic.Int32
	model := &fakemodel.Model{
		Replies: []fakemodel.Reply{{Text: "done one"}, {Text: "done two"}, {Text: "done three"}},
		Route: func(body string) (fakemodel.Reply, bool) {
			switch {
			case strings.Contains(body, "Write a title for this conversation"):
				return fakemodel.Reply{Text: "\"Fix the greeting\""}, true
			case strings.Contains(body, "<suggestion-mode>"):
				if hints.Add(1) == 1 {
					return fakemodel.Reply{Text: "commit it"}, true
				}
				return fakemodel.Reply{Text: "-"}, true // 没把握，不发
			}
			return fakemodel.Reply{}, false
		},
	}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	env := map[string]string{"ANTHROPIC_API_KEY": "test"}
	h := startHost(t, env)
	h.call("initialize", map[string]any{"protocolVersion": 1, "options": map[string]any{"promptSuggestions": true}})
	res, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil))
	if e != nil {
		t.Fatal(e)
	}
	sid := res["sessionId"].(string)
	h.turn("u1", "fix hello please")
	if ev := h.waitEvent("title"); ev["title"] != "Fix the greeting" {
		t.Errorf("title %v", ev)
	}
	if ev := h.waitEvent("suggestion"); ev["text"] != "commit it" {
		t.Errorf("suggestion %v", ev)
	}
	for _, req := range model.Requests() {
		switch {
		case strings.Contains(req, "Write a title"):
			if !strings.Contains(req, "fix hello please") || !strings.Contains(req, "done one") || strings.Contains(req, `"tools"`) || !strings.Contains(req, `"disabled"`) {
				t.Errorf("the title request should hold the first exchange, no tools and thinking off: %s", req)
			}
		case strings.Contains(req, "<suggestion-mode>"):
			if !strings.Contains(req, "User: fix hello please") || !strings.Contains(req, "Assistant: done one") || strings.Contains(req, `"tools"`) {
				t.Errorf("the suggestion request should carry the conversation as text and no tools: %s", req)
			}
		}
	}
	h.turn("u2", "and again")
	for hints.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	h.call("session/close", map[string]any{})
	<-h.done
	for _, ev := range h.events {
		if ev["type"] == "title" || ev["type"] == "suggestion" && ev["text"] != "commit it" {
			t.Errorf("unexpected %v after the second turn", ev)
		}
	}

	// 恢复后不再起标题，promptSuggestions 没开也不预测。
	h2 := startHost(t, env)
	h2.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"resume": map[string]any{"sessionId": sid}}))
	h2.turn("u3", "one more")
	time.Sleep(200 * time.Millisecond)
	h2.call("session/close", map[string]any{})
	<-h2.done
	for _, ev := range h2.events {
		if ev["type"] == "title" || ev["type"] == "suggestion" {
			t.Errorf("unexpected %v after resuming", ev)
		}
	}
	for _, req := range model.Requests() {
		if strings.Count(req, "Write a title") > 0 && strings.Contains(req, "one more") {
			t.Error("a title was asked for again after resuming")
		}
	}
}

// 有的模型不接受关掉思考的参数：退到 low 再问一次。
func TestSuggestionWithoutThinkingOff(t *testing.T) {
	var asks atomic.Int32
	model := &fakemodel.Model{
		Replies: []fakemodel.Reply{{Text: "done"}},
		Route: func(body string) (fakemodel.Reply, bool) {
			switch {
			case strings.Contains(body, "<suggestion-mode>"):
				if asks.Add(1) == 1 {
					if !strings.Contains(body, `"disabled"`) {
						t.Errorf("the first suggestion request should turn thinking off: %s", body)
					}
					return fakemodel.Reply{Reject: "thinking cannot be disabled for this model"}, true
				}
				if strings.Contains(body, `"disabled"`) || !strings.Contains(body, `"low"`) {
					t.Errorf("the retry should ask for low thinking: %s", body)
				}
				return fakemodel.Reply{Text: "go on"}, true
			}
			return titleRoute(body)
		},
	}
	srv := httptest.NewServer(model)
	defer srv.Close()
	h := startHost(t, map[string]string{"ANTHROPIC_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1, "options": map[string]any{"promptSuggestions": true}})
	if _, e := h.call("session/open", testOpen(t.TempDir(), t.TempDir(), srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "hi")
	if ev := h.waitEvent("suggestion"); ev["text"] != "go on" || asks.Load() != 2 {
		t.Errorf("suggestion %v after %d asks", ev, asks.Load())
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// 收下关掉思考的参数却照样思考的模型，之后直接要 low。
func TestThinkingOffIgnored(t *testing.T) {
	var asks atomic.Int32
	model := &fakemodel.Model{
		Replies: []fakemodel.Reply{{Text: "done one"}, {Text: "done two"}},
		Route: func(body string) (fakemodel.Reply, bool) {
			if !strings.Contains(body, "<suggestion-mode>") {
				return titleRoute(body)
			}
			if asks.Add(1) == 1 {
				return fakemodel.Reply{Thinking: "let me think", Text: "next"}, true
			}
			if strings.Contains(body, `"disabled"`) || !strings.Contains(body, `"low"`) {
				t.Errorf("after thinking anyway the model should be asked for low: %s", body)
			}
			return fakemodel.Reply{Text: "next again"}, true
		},
	}
	srv := httptest.NewServer(model)
	defer srv.Close()
	h := startHost(t, map[string]string{"ANTHROPIC_API_KEY": "test"})
	h.call("initialize", map[string]any{"protocolVersion": 1, "options": map[string]any{"promptSuggestions": true}})
	if _, e := h.call("session/open", testOpen(t.TempDir(), t.TempDir(), srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "hi")
	if ev := h.waitEvent("suggestion"); ev["text"] != "next" {
		t.Errorf("first suggestion %v", ev)
	}
	h.turn("u2", "more")
	if ev := h.waitEvent("suggestion"); ev["text"] != "next again" {
		t.Errorf("second suggestion %v", ev)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}
