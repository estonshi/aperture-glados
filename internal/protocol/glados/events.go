package glados

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-glados/internal/potat"
)

// pump 把 potatOS 事件翻成 App 的 AgentEvent；只在订阅的那一个 goroutine 里调用 handle。
type pump struct {
	s     *server
	uuids *uuidMap

	streamed map[string]bool // 消息 id → 发过 text_delta，没发过的在 message.completed 补整段
	plans    map[string]bool // TodoWrite 的调用只发 plan，它的结果不出工具卡
	ctx      potat.ContextInfo
	running  bool // 一轮正在跑：这时候跑完的命令不能发 done，不然 App 以为这一轮结束了

	mu    sync.Mutex
	calls map[string]chan struct{} // 工具调用 id → tool_call 发出去后关闭，审批要排在它后面
}

func newPump(s *server, uuids *uuidMap) *pump {
	return &pump{s: s, uuids: uuids, streamed: map[string]bool{}, plans: map[string]bool{}, calls: map[string]chan struct{}{}}
}

func (p *pump) handle(ev potat.Event) {
	var parent string
	if n := len(ev.Path); n > 0 {
		parent = ev.Path[n-1].CallID // 子 agent 只要工具卡，挂在派它的那次调用下
	}
	switch d := ev.Data.(type) {
	case *potat.ToolCallCompleted:
		p.toolCall(d, parent)
		return
	case *potat.ToolCompleted:
		p.toolResult(d)
		return
	}
	if parent != "" {
		return
	}
	switch d := ev.Data.(type) {
	case *potat.TurnStarted:
		p.running = true
		p.read(d.InputIDs)
	case *potat.InputInjected:
		p.read(d.InputIDs)
	case *potat.MessageDelta:
		if d.Channel == "text" && d.Text != "" {
			p.streamed[d.MessageID] = true
			p.s.emit(map[string]any{"type": "text_delta", "text": d.Text})
		}
	case *potat.ReasoningDelta:
		if d.Text != "" {
			p.s.emit(map[string]any{"type": "thinking", "text": d.Text})
		}
	case *potat.MessageCompleted:
		if d.Role == "assistant" && !p.streamed[d.MessageID] {
			for _, b := range d.Content {
				if b.Type == "text" && b.Text != "" {
					p.s.emit(map[string]any{"type": "text_delta", "text": b.Text})
				}
			}
		}
		delete(p.streamed, d.MessageID)
	case *potat.UsageUpdated:
		p.ctx = d.Context
	case *potat.ModelAnomaly:
		p.s.emit(map[string]any{"type": "anomaly", "messageId": d.MessageID, "blockIndex": d.BlockIndex, "channel": d.Channel, "kind": d.Kind, "offset": d.Offset})
	case *potat.CommandCompleted:
		p.command(d)
	case *potat.Error:
		p.s.emit(map[string]any{"type": "error", "message": d.Message, "code": d.Code})
	case *potat.TurnCompleted:
		p.running = false
		p.turnEnd(d)
	}
}

// read 发 message_read：这几条消息真的送进了模型（turn.started 或轮中插话）。
func (p *pump) read(inputIDs []string) {
	for _, id := range inputIDs {
		if uuid, ok := p.uuids.uuid(id); ok {
			p.s.emit(map[string]any{"type": "message_read", "messageId": uuid})
		}
	}
}

func (p *pump) toolCall(d *potat.ToolCallCompleted, parent string) {
	defer p.called(d.CallID)
	if parent == "" && d.Name == "TodoWrite" {
		p.plans[d.CallID] = true
		if entries := planEntries(d.Input); entries != nil {
			p.s.emit(map[string]any{"type": "plan", "entries": entries})
		}
		return
	}
	var input any = json.RawMessage(d.Input)
	if len(d.Input) == 0 {
		input = map[string]any{}
	}
	ev := map[string]any{"type": "tool_call", "id": d.CallID, "name": d.Name, "kind": toolKind(d.Name), "title": toolTitle(d.Name, d.Input), "input": input, "status": "in_progress"}
	if parent != "" {
		ev["parent"] = parent
	}
	p.s.emit(ev)
}

func (p *pump) toolResult(d *potat.ToolCompleted) {
	if p.plans[d.CallID] {
		delete(p.plans, d.CallID)
		return
	}
	failed := d.IsError || d.Outcome != "success" && d.Outcome != "synthetic"
	ev := map[string]any{"type": "tool_result", "id": d.CallID, "status": "completed", "content": blocksText(d.Content)}
	if failed {
		ev["status"], ev["isError"] = "failed", true
	}
	p.s.emit(ev)
}

// called 标记 tool_call 已经发出；waitCall 让审批等它，App 要先有工具卡才能把审批挂上去。
func (p *pump) called(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ch, ok := p.calls[id]; ok {
		select {
		case <-ch:
		default:
			close(ch)
		}
		return
	}
	ch := make(chan struct{})
	close(ch)
	p.calls[id] = ch
}

func (p *pump) waitCall(id string, timeout time.Duration) {
	if id == "" {
		return
	}
	p.mu.Lock()
	ch, ok := p.calls[id]
	if !ok {
		ch = make(chan struct{})
		p.calls[id] = ch
	}
	p.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(timeout):
	}
}

// command 把空闲时跑的斜杠命令当成一轮回复，App 照样等 done 收尾；轮中跑的只给结果。
func (p *pump) command(d *potat.CommandCompleted) {
	stop := "end_turn"
	if d.Error != "" {
		stop = "error"
		p.s.emit(map[string]any{"type": "error", "message": d.Error})
	} else if d.Text != "" {
		p.s.emit(map[string]any{"type": "text_delta", "text": d.Text})
	}
	if !p.running {
		p.s.emit(map[string]any{"type": "done", "stopReason": stop})
	}
}

func (p *pump) turnEnd(d *potat.TurnCompleted) {
	u := d.Usage
	p.s.emit(map[string]any{"type": "usage", "usage": map[string]int64{
		"inputTokens":         max(u.InputTokens-u.CacheReadTokens-u.CacheWriteTokens, 0), // App 照 Claude Code 的口径，输入不含缓存
		"outputTokens":        u.OutputTokens,
		"cacheReadTokens":     u.CacheReadTokens,
		"cacheCreationTokens": u.CacheWriteTokens,
	}})
	if p.ctx.WindowTokens > 0 {
		p.s.emit(map[string]any{"type": "context", "used": p.ctx.UsedTokens, "max": p.ctx.WindowTokens})
	}
	stop := "end_turn"
	switch d.Outcome {
	case potat.OutcomeMaxTokens:
		stop = "max_tokens"
	case potat.OutcomeRefused:
		stop = "refusal"
	case potat.OutcomeInterrupted, potat.OutcomeCanceled, potat.OutcomeDropped:
		stop = "cancelled"
	case potat.OutcomeHookStopped:
		p.s.emit(map[string]any{"type": "error", "message": "被 hook 拦下" + errorDetail(d)})
	case potat.OutcomeMaxSteps:
		stop = "error"
		p.s.emit(map[string]any{"type": "error", "message": "这一轮的步数到了上限"})
	case potat.OutcomeError:
		stop = "error"
		msg := "这一轮出错了"
		if d.Error != nil {
			msg = d.Error.Message
		}
		p.s.emit(map[string]any{"type": "error", "message": msg})
	}
	p.s.emit(map[string]any{"type": "done", "stopReason": stop})
}

func errorDetail(d *potat.TurnCompleted) string {
	if d.Error != nil && d.Error.Message != "" {
		return "（" + d.Error.Message + "）"
	}
	return ""
}

func blocksText(content []potat.Block) string {
	var b strings.Builder
	for _, c := range content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// planEntries 照 App 的 plan.ts：正在做的那项用进行时的说法。
func planEntries(input json.RawMessage) []map[string]string {
	var in struct {
		Todos []struct {
			Content    string `json:"content"`
			Status     string `json:"status"`
			ActiveForm string `json:"activeForm"`
		} `json:"todos"`
	}
	if json.Unmarshal(input, &in) != nil {
		return nil
	}
	entries := []map[string]string{}
	for _, t := range in.Todos {
		status := t.Status
		if status != "in_progress" && status != "completed" {
			status = "pending"
		}
		content := t.Content
		if status == "in_progress" && t.ActiveForm != "" {
			content = t.ActiveForm
		}
		entries = append(entries, map[string]string{"content": content, "status": status})
	}
	return entries
}

// toolKind 和 toolTitle 照 App 的 packages/providers/native/src/tools.ts，工具卡由 glados 自己算（§8.3）。
func toolKind(name string) string {
	switch name {
	case "Read", "NotebookRead":
		return "read"
	case "Edit", "Write", "NotebookEdit", "MultiEdit":
		return "edit"
	case "Glob", "Grep", "WebSearch":
		return "search"
	case "Bash", "BashOutput", "KillShell":
		return "execute"
	case "WebFetch":
		return "fetch"
	case "Task", "TodoWrite", "ExitPlanMode":
		return "think"
	}
	return "other"
}

func toolTitle(name string, input json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	for _, k := range []string{"file_path", "path", "command", "pattern", "url", "description"} {
		v, ok := in[k]
		if !ok || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok || s == "" {
			break // App 用 ?? 取第一个非空值，取到的不是字符串就退回工具名
		}
		if r := []rune(s); len(r) > 80 {
			s = string(r[:77]) + "..."
		}
		return name + ": " + s
	}
	return name
}
