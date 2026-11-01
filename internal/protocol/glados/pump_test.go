package glados

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"

	"github.com/estonshi/aperture-glados/internal/potat"
	"github.com/estonshi/aperture-glados/internal/stdio"
)

// TestPumpEvents 直接喂内核事件，看翻成的 AgentEvent：重试、压缩、后台任务、自动开的一轮、/usage 卡片。
func TestPumpEvents(t *testing.T) {
	var out bytes.Buffer
	s := &server{conn: stdio.NewConn(&out)}
	running := []potat.TaskInfo{
		{ID: "t1", Kind: "subagent", Title: "look around", CallID: "call_9", Status: "running"},
		{ID: "t2", Kind: "tool_exec", Title: "Bash", CallID: "call_8", Status: "running", Foreground: true}, // 前台调用，不进列表
	}
	list := running
	p := newPump(s, &uuidMap{}, func() []potat.TaskInfo { return list }, func(string) bool { return false }, func() (int, int) { return 3, 1 })
	usage, _ := json.Marshal(map[string]any{"usage": map[string]any{"by_model": map[string]any{"anthropic.messages/claude-opus-5-5": map[string]int{"input_tokens": 100, "cache_read_tokens": 60, "output_tokens": 7}}}})
	for _, d := range []any{
		&potat.ModelRetry{Attempt: 2, ErrorClass: "rate_limited", Status: 429, DelayMs: 3000},
		&potat.MessageStarted{MessageID: "m1", Role: "assistant"},
		&potat.CompactionStarted{Trigger: "auto"},
		&potat.Compacted{Trigger: "auto", PreTokens: 900, PostTokens: 100},
		&potat.TasksSnapshot{},
		&potat.TasksSnapshot{},                                 // 没变，不重发
		&potat.TaskFinished{TaskID: "t2", Status: "succeeded"}, // 前台调用结束，不发 task_done
		&potat.TaskFinished{TaskID: "t1", Status: "succeeded", Summary: "found it"},
		&potat.TurnStarted{Trigger: "task"},
		&potat.TurnCompleted{Outcome: potat.OutcomeCompleted},
		&potat.CommandCompleted{Name: "usage", Text: "plain", Data: usage},
	} {
		if _, ok := d.(*potat.TaskFinished); ok {
			list = nil
		}
		if _, ok := d.(*potat.TurnStarted); ok {
			p.handle(potat.Event{Data: &potat.TasksSnapshot{}})
		}
		p.handle(potat.Event{Data: d})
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
	want := []string{"status", "status", "tool_call", "tool_result", "tasks", "task_done", "tasks", "auto_turn", "usage", "done", "card", "done"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i, w := range want {
		if got[i]["type"] != w {
			t.Errorf("event %d is %v, want %s", i, got[i], w)
		}
	}
	if got[0]["text"] != "模型提供商限流或额度不足（429），3 秒后第 2 次重试" || got[1]["text"] != "" {
		t.Errorf("retry status %v / %v", got[0], got[1])
	}
	if got[3]["id"] != got[2]["id"] || got[3]["content"] != "自动压缩：900 → 100 tokens" {
		t.Errorf("compaction card %v / %v", got[2], got[3])
	}
	tasks := got[4]["tasks"].([]any)
	task := tasks[0].(map[string]any)
	if len(tasks) != 1 || task["callId"] != "call_9" || task["agentCallId"] != "call_9" || got[5]["status"] != "completed" || len(got[6]["tasks"].([]any)) != 0 {
		t.Errorf("tasks %v / %v / %v", got[4], got[5], got[6])
	}
	card := got[10]["card"].(map[string]any)
	m := card["models"].([]any)[0].(map[string]any)
	if card["kind"] != "usage" || m["model"] != "claude-opus-5-5" || m["input"] != 40.0 || m["cacheRead"] != 60.0 || card["added"] != 3.0 || card["removed"] != 1.0 {
		t.Errorf("usage card %v", card)
	}
}
