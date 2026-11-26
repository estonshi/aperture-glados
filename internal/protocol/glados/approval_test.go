package glados

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
	"github.com/estonshi/aperture-glados/internal/perm"
	"github.com/estonshi/aperture-glados/internal/potat"
	"github.com/estonshi/aperture-glados/internal/stdio"
)

// pumpEvents 按顺序喂内核事件，把 pump 发给 App 的事件解析回来，顺便过一遍 App 的类型。
func pumpEvents(t *testing.T, evs ...potat.Event) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	s := &server{conn: stdio.NewConn(&out)}
	p := newPump(s, &uuidMap{}, func() []potat.TaskInfo { return nil }, func(string) bool { return false }, func() (int, int) { return 0, 0 })
	for _, ev := range evs {
		p.handle(ev)
	}
	var got []map[string]any
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var f struct {
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			t.Fatal(err)
		}
		checkEvent(t, f.Params)
		got = append(got, f.Params)
	}
	return got
}

func callEvent(callID, name, input string) potat.Event {
	return potat.Event{Data: &potat.ToolCallCompleted{CallID: callID, Name: name, Input: json.RawMessage(input)}}
}

func okTurn() potat.Event {
	return potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeCompleted}}
}

// 被拒绝、取消的调用要补一条 tool_result：内核只发 approval.resolved，宿主的工具卡不能一直停在执行中。
func TestApprovalResolvedGivesToolResult(t *testing.T) {
	for _, c := range []struct {
		name, verdict, reason, by, content string
	}{
		{"rejected", verdictDeny, "The user denied this call.", "approver", "已拒绝"},
		{"canceled", verdictDenyAndStop, perm.CanceledReason, "approver", "已取消，未执行"},
		{"interrupted", verdictDeny, "", "canceled", "已取消，未执行"}, // 这一轮被打断，内核把审批人记成 canceled
		{"approved", "approve", "", "approver", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := pumpEvents(t,
				callEvent("c1", "Read", `{"file_path":"a.txt"}`),
				potat.Event{Data: &potat.ApprovalResolved{CallID: "c1", Verdict: c.verdict, Reason: c.reason, By: c.by}},
				okTurn(),
			)
			want := "tool_call,usage,done"
			if c.content != "" {
				want = "tool_call,tool_result,usage,done"
			}
			if s := strings.Join(types(got), ","); s != want {
				t.Fatalf("events %s, want %s", s, want)
			}
			if c.content == "" {
				return
			}
			if res := got[1]; res["id"] != "c1" || res["status"] != "failed" || res["isError"] != true || res["content"] != c.content {
				t.Errorf("result of the %s call %v", c.name, res)
			}
		})
	}
}

// 用户取消提问：这一轮按取消收尾，不报「被 hook 拦下」；同一批里别人被放行也不影响。
func TestHookStoppedByCancel(t *testing.T) {
	got := pumpEvents(t,
		potat.Event{Data: &potat.TurnStarted{}},
		callEvent("c1", "AskUserQuestion", `{"questions":[]}`),
		callEvent("c2", "Read", `{"file_path":"a.txt"}`),
		potat.Event{Data: &potat.ApprovalResolved{CallID: "c1", Verdict: verdictDenyAndStop, Reason: perm.CanceledReason, By: "approver"}},
		potat.Event{Data: &potat.ApprovalResolved{CallID: "c2", Verdict: "approve", By: "approver"}},
		potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeHookStopped}},
	)
	if s := strings.Join(types(got), ","); s != "tool_call,tool_call,tool_result,usage,done" {
		t.Fatalf("events %s", s)
	}
	if done := got[len(got)-1]; done["stopReason"] != "cancelled" {
		t.Errorf("done %v", done)
	}
}

// 真正的 hook 拦下才报「被 hook 拦下」，并说清是哪位审批人、为什么。
func TestHookStoppedByHook(t *testing.T) {
	got := pumpEvents(t,
		callEvent("c1", "Bash", `{"command":"rm -rf /"}`),
		potat.Event{Data: &potat.ApprovalResolved{CallID: "c1", Verdict: verdictDenyAndStop, Reason: "no writes after 6pm", By: "night-guard"}},
		potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeHookStopped}},
	)
	if s := strings.Join(types(got), ","); s != "tool_call,tool_result,usage,error,done" {
		t.Fatalf("events %s", s)
	}
	if msg := got[3]["message"]; msg != "被 hook 拦下（night-guard：no writes after 6pm）" {
		t.Errorf("error %v", msg)
	}
	if done := got[4]; done["stopReason"] != "end_turn" {
		t.Errorf("done %v", done)
	}

	// Stop hook 之类没有审批记录的照样报，只有一句提示。
	got = pumpEvents(t, potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeHookStopped}})
	if s := strings.Join(types(got), ","); s != "usage,error,done" || got[1]["message"] != "被 hook 拦下" || got[2]["stopReason"] != "end_turn" {
		t.Errorf("events %v", got)
	}
}

// 子 agent 里被取消的审批只给那张工具卡收尾，不能把主对话这一轮也说成取消。
func TestSubagentApprovalCanceled(t *testing.T) {
	child := []potat.Hop{{Kind: "task", ID: "t1", SessionID: "root", CallID: "c9"}}
	got := pumpEvents(t,
		potat.Event{Path: child, Data: &potat.ApprovalResolved{CallID: "c2", Verdict: verdictDenyAndStop, Reason: perm.CanceledReason, By: "approver"}},
		potat.Event{Data: &potat.TurnCompleted{Outcome: potat.OutcomeHookStopped}},
	)
	if s := strings.Join(types(got), ","); s != "tool_result,usage,error,done" {
		t.Fatalf("events %s", s)
	}
	if done := got[3]; done["stopReason"] != "end_turn" {
		t.Errorf("done %v", done)
	}
}

// 计划卡本来就不发结果，被拒绝也一样。
func TestDeniedPlanHasNoResult(t *testing.T) {
	got := pumpEvents(t,
		callEvent("c1", "TodoWrite", `{"todos":[{"content":"x","status":"pending","activeForm":"doing x"}]}`),
		potat.Event{Data: &potat.ApprovalResolved{CallID: "c1", Verdict: verdictDeny, Reason: "not now"}},
	)
	if s := strings.Join(types(got), ","); s != "plan" {
		t.Fatalf("events %s", s)
	}
}

// askQuestions 是一份格式正确的 AskUserQuestion 参数。
const askQuestions = `{"questions":[{"question":"Q","header":"H","multiSelect":false,"options":[{"label":"A","description":"a"},{"label":"B","description":"b"}]}]}`

// openAskHost 起一个会话，让模型第一次就调用 AskUserQuestion，返回等着的工具卡和审批请求。
func openAskHost(t *testing.T, replies []fakemodel.Reply) (*host, map[string]any, map[string]any) {
	t.Helper()
	model := &fakemodel.Model{Route: titleRoute, Replies: replies}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h.call("initialize", map[string]any{"protocolVersion": 1}); e != nil {
		t.Fatal(e)
	}
	if _, e := h.call("session/open", testOpen(t.TempDir(), t.TempDir(), srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	if _, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "ask me"}); e != nil {
		t.Fatal(e)
	}
	card := h.waitEvent("tool_call")
	perm := h.waitEvent("permission_request")
	if perm["toolCallId"] != card["id"] || perm["toolName"] != "AskUserQuestion" {
		t.Fatalf("permission_request %v for card %v", perm, card)
	}
	return h, card, perm
}

// 参数不合 schema 的调用在审批前就被拦下：不打扰审批人，模型直接拿到参数错误（potatOS 的 P1）。
func TestInvalidInputNeverReachesApproval(t *testing.T) {
	bad := `{"questions":"[{\"question\":\"Q\",\"header\":\"H\",\"multiSelect\":false,\"options\":[{\"label\":\"A\",\"description\":\"a\"},{\"label\":\"B\",\"description\":\"b\"}]}]"}`
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Tool: "AskUserQuestion", In: bad}, // 线上见过的笔误：questions 被序列化成了字符串
		{Text: "asked correctly this time"},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h.call("initialize", map[string]any{"protocolVersion": 1}); e != nil {
		t.Fatal(e)
	}
	if _, e := h.call("session/open", testOpen(t.TempDir(), t.TempDir(), srv.URL, nil)); e != nil {
		t.Fatal(e)
	}
	h.turn("u1", "ask me")
	for _, ev := range h.log {
		if ev["type"] == "permission_request" {
			t.Errorf("a call that cannot decode must not reach a reviewer: %v", ev)
		}
	}
	var result map[string]any
	for _, ev := range h.log {
		if ev["type"] == "tool_result" {
			result = ev
		}
	}
	if result == nil || result["status"] != "failed" || !strings.Contains(result["content"].(string), "questions") {
		t.Errorf("the model should get the parameter error: %v", result)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// 宿主取消提问：工具卡有终态，这一轮 stopReason 是 cancelled，没有「被 hook 拦下」。
func TestAskCanceledByHost(t *testing.T) {
	h, card, perm := openAskHost(t, []fakemodel.Reply{{Tool: "AskUserQuestion", In: askQuestions}})
	if _, e := h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": map[string]any{"outcome": "cancelled"}}); e != nil {
		t.Fatal(e)
	}
	res := h.waitEvent("tool_result")
	if res["id"] != card["id"] || res["status"] != "failed" || res["isError"] != true || res["content"] != "已取消，未执行" {
		t.Errorf("the canceled call's result %v", res)
	}
	if done := h.waitEvent("done"); done["stopReason"] != "cancelled" {
		t.Errorf("done %v", done)
	}
	for _, ev := range h.log {
		if ev["type"] == "error" {
			t.Errorf("cancelling an ask is not a hook block: %v", ev)
		}
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// 宿主拒绝提问：这一轮照常继续，被拒绝的调用有终态，模型能拿到拒绝。
func TestAskRejectedKeepsTurn(t *testing.T) {
	h, card, perm := openAskHost(t, []fakemodel.Reply{
		{Tool: "AskUserQuestion", In: askQuestions},
		{Text: "I picked for you."},
	})
	if _, e := h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": map[string]any{"outcome": "selected", "optionId": "reject_once"}}); e != nil {
		t.Fatal(e)
	}
	res := h.waitEvent("tool_result")
	if res["id"] != card["id"] || res["status"] != "failed" || res["isError"] != true || res["content"] != "已拒绝" {
		t.Errorf("the rejected call's result %v", res)
	}
	if done := h.waitEvent("done"); done["stopReason"] != "end_turn" {
		t.Errorf("done %v", done)
	}
	for _, ev := range h.log {
		if ev["type"] == "error" {
			t.Errorf("a rejection is not a hook block: %v", ev)
		}
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// 宿主可以把改过的参数带回来：工具拿到的就是修正后的参数，回答合在里面，不再合进原始参数。
func TestRespondPermissionUpdatedInput(t *testing.T) {
	fixed := `{"questions":[{"question":"Which env?","header":"Env","multiSelect":false,"options":[{"label":"A","description":"a"},{"label":"B","description":"b"}]}]}`
	h, _, perm := openAskHost(t, []fakemodel.Reply{
		{Tool: "AskUserQuestion", In: askQuestions},
		{Text: "using A"},
	})
	out := map[string]any{
		"outcome": "selected", "optionId": "allow_once",
		"updatedInput": json.RawMessage(fixed),
		"answers":      map[string]string{"Which env?": "A"},
	}
	if _, e := h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": out}); e != nil {
		t.Fatal(e)
	}
	res := h.waitEvent("tool_result")
	content, _ := res["content"].(string)
	if res["status"] != "completed" || !strings.Contains(content, "Which env? → A") {
		t.Errorf("the tool did not get the corrected input: %v", res)
	}
	if done := h.waitEvent("done"); done["stopReason"] != "end_turn" {
		t.Errorf("done %v", done)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}
