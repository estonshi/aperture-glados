package glados

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-glados/internal/perm"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// pump 把 potatOS 事件翻成 App 的 AgentEvent；只在订阅的那一个 goroutine 里调用 handle。
type pump struct {
	s     *server
	uuids *uuidMap

	streamed map[string]bool   // 消息 id → 发过 text_delta，没发过的在 message.completed 补整段
	shown    map[string]*shown // 消息 id → 已经发给 App 的正文和思考，这条作废时照原样撤回
	apiMs    int64             // 这个进程里模型调用的总耗时，/usage 的「调模型用时」，子 agent 也算
	opened   time.Time         // 会话打开的时刻，/usage 的「总时长」
	plans    map[string]bool   // TodoWrite 的调用只发 plan，它的结果不出工具卡
	ctx      potat.ContextInfo
	running  bool   // 一轮正在跑：这时候跑完的命令不能发 done，不然 App 以为这一轮结束了
	retrying bool   // 发过重试的状态行，下一条消息开始时清掉
	compact  string // 正在压缩时那张卡的 id
	compacts int    // 压缩卡的序号

	lastStop *potat.ApprovalResolved // 这一轮主对话最后一条 deny_and_stop 审批：停下这一轮的就是它

	titled     bool               // 这个进程里已经起过标题
	cancelHint context.CancelFunc // 还没回来的下一句预测，新的一轮开始时取消

	listTasks func() []potat.TaskInfo
	prompted  func(commandID string) bool
	changes   func() (added, removed int) // Edit、Write 累计增删的行数，/usage 用
	tasksMu   sync.Mutex
	lastTasks string          // 上次发的任务列表，没变就不再发
	listed    map[string]bool // 列过的后台任务；前台调用的任务结束不发 task_done

	mu    sync.Mutex
	calls map[string]chan struct{} // 工具调用 id → tool_call 发出去后关闭，审批要排在它后面
}

func newPump(s *server, uuids *uuidMap, listTasks func() []potat.TaskInfo, prompted func(string) bool, changes func() (int, int)) *pump {
	return &pump{s: s, uuids: uuids, listTasks: listTasks, prompted: prompted, changes: changes, streamed: map[string]bool{}, shown: map[string]*shown{}, opened: time.Now(), plans: map[string]bool{}, calls: map[string]chan struct{}{}, listed: map[string]bool{}}
}

type shown struct{ text, thinking strings.Builder }

func (p *pump) shownOf(id string) *shown {
	if p.shown[id] == nil {
		p.shown[id] = &shown{}
	}
	return p.shown[id]
}

func (p *pump) handle(ev potat.Event) {
	p.s.mu.Lock()
	raw := p.s.raw
	p.s.mu.Unlock()
	if raw {
		if b, err := ev.Native(); err == nil {
			_ = p.s.conn.Notify("potatos/event", json.RawMessage(b))
		}
	}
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
	case *potat.ApprovalResolved:
		p.approvalResolved(d, parent)
		return
	case *potat.StepCompleted:
		p.apiMs += d.DurationMs
		return
	}
	if parent != "" {
		return
	}
	switch d := ev.Data.(type) {
	case *potat.TurnStarted:
		p.running = true
		p.lastStop = nil // 一轮一条，上一轮的不算
		if p.cancelHint != nil {
			p.cancelHint() // 用户已经发了新消息，预测作废
			p.cancelHint = nil
		}
		if d.Trigger == "task" || d.Trigger == "reminder" {
			p.s.emit(map[string]any{"type": "auto_turn", "text": "后台任务有结果了，agent 接着处理"}) // 和 App 现在的说法一样
		}
		p.read(d.InputIDs)
	case *potat.MessageStarted:
		if p.retrying {
			p.retrying = false
			p.s.emit(map[string]any{"type": "status", "text": ""})
		}
	case *potat.Notice:
		if strings.HasPrefix(d.Source, "hook:") && d.Text != "" { // hook 的 systemMessage，App 在对话里单独画一行；内核自己的提示不转
			p.s.emit(map[string]any{"type": "notice", "source": d.Source, "text": d.Text})
		}
	case *potat.ModelRetry:
		p.retrying = true
		p.s.emit(map[string]any{"type": "status", "text": retryNote(d)})
	case *potat.CompactionStarted:
		p.openCompact()
	case *potat.Compacted:
		how := "手动"
		if d.Trigger != "manual" {
			how = "自动"
		}
		p.s.emit(map[string]any{"type": "tool_result", "id": p.openCompact(), "status": "completed", "content": fmt.Sprintf("%s压缩：%d → %d tokens", how, d.PreTokens, d.PostTokens)})
		p.compact = ""
	case *potat.CompactionFailed:
		msg := "压缩失败：" + d.Error
		if d.Canceled {
			msg = "压缩已取消"
		}
		p.s.emit(map[string]any{"type": "tool_result", "id": p.openCompact(), "status": "failed", "content": msg, "isError": true})
		p.compact = ""
	case *potat.TasksSnapshot:
		p.tasks()
	case *potat.TaskFinished:
		p.tasksMu.Lock()
		listed := p.listed[d.TaskID]
		p.tasksMu.Unlock()
		if !listed {
			return
		}
		status := "failed"
		switch d.Status {
		case "succeeded":
			status = "completed"
		case "canceled":
			status = "stopped"
		}
		ev := map[string]any{"type": "task_done", "id": d.TaskID, "status": status}
		if d.Summary != "" {
			ev["summary"] = d.Summary
		}
		p.s.emit(ev)
	case *potat.InputInjected:
		p.read(d.InputIDs)
	case *potat.InputDropped:
		p.s.sendMu.Lock()   // 等 send 把对应关系记好
		p.s.sendMu.Unlock() //nolint:staticcheck // 锁只当栅栏用，空的临界区是有意的
		_ = p.uuids.drop(d.InputID)
	case *potat.MessageDelta:
		if d.Channel == "text" && d.Text != "" {
			p.streamed[d.MessageID] = true
			p.shownOf(d.MessageID).text.WriteString(d.Text)
			p.s.emit(map[string]any{"type": "text_delta", "text": d.Text})
		}
	case *potat.ReasoningDelta:
		if d.Text != "" {
			p.shownOf(d.MessageID).thinking.WriteString(d.Text)
			p.s.emit(map[string]any{"type": "thinking", "text": d.Text})
		}
	case *potat.MessageDiscarded: // 流到一半要重试或整条作废：重试会从头再流一遍，已经发出去的半段不撤回 App 上就多一截
		if sh := p.shown[d.MessageID]; sh != nil {
			if sh.text.Len() > 0 {
				p.s.emit(map[string]any{"type": "text_retract", "text": sh.text.String()})
			}
			if sh.thinking.Len() > 0 {
				p.s.emit(map[string]any{"type": "text_retract", "text": sh.thinking.String(), "thinking": true})
			}
		}
		delete(p.shown, d.MessageID)
		delete(p.streamed, d.MessageID)
	case *potat.MessageCompleted:
		if d.Role == "assistant" && !d.Copy && !p.streamed[d.MessageID] {
			for _, b := range d.Content {
				if b.Type == "text" && b.Text != "" {
					p.s.emit(map[string]any{"type": "text_delta", "text": b.Text})
				}
			}
		}
		delete(p.streamed, d.MessageID)
		delete(p.shown, d.MessageID)
	case *potat.UsageUpdated:
		if d.Context.UsedTokens > 0 {
			p.ctx = d.Context // 一次模型调用还没出字就被打断时报的是 0，不能拿它盖掉上一次的占用
		}
	case *potat.ModelAnomaly:
		p.s.emit(map[string]any{"type": "anomaly", "messageId": d.MessageID, "blockIndex": d.BlockIndex, "channel": d.Channel, "kind": d.Kind, "offset": d.Offset})
	case *potat.CommandCompleted:
		p.command(d)
	case *potat.MCPServerChanged:
		p.s.mu.Lock()
		sess := p.s.sess
		p.s.mu.Unlock()
		if (d.State == "ready" || d.State == "disabled") && sess != nil { // 停用时它的 prompt 命令撤掉了
			p.s.emitCommands(sess)
		}
	case *potat.Error:
		p.s.emit(map[string]any{"type": "error", "message": d.Message, "code": d.Code})
	case *potat.TurnCompleted:
		p.running = false
		p.turnEnd(d)
		if d.Outcome == potat.OutcomeCompleted {
			p.afterTurn()
		}
	}
}

// read 发 message_read：这几条消息真的送进了模型（turn.started 或轮中插话）。
func (p *pump) read(inputIDs []string) {
	p.s.sendMu.Lock()   // 等 send 把对应关系记好
	p.s.sendMu.Unlock() //nolint:staticcheck // 锁只当栅栏用，空的临界区是有意的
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
	ev := toolCallEvent(d)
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
	p.s.emit(toolResultEvent(d))
}

// approvalResolved 给被拒绝、取消的调用补一个终态：内核只发 approval.resolved，这类调用没有 tool.completed，宿主的工具卡会一直停在执行中。
// 主对话的 deny_and_stop 还要记下来，hook_stopped 时用它分辨「用户取消了审批或提问」和「真的被 hook 拦下」。
func (p *pump) approvalResolved(d *potat.ApprovalResolved, parent string) {
	if parent == "" && d.Verdict == verdictDenyAndStop {
		p.lastStop = d // 一批里可能有人被取消、有人被放行，只留停下这一轮的那条
	}
	if d.Verdict != verdictDeny && d.Verdict != verdictDenyAndStop {
		return
	}
	if p.plans[d.CallID] {
		delete(p.plans, d.CallID) // 计划卡的结果本来就不发给 App
		return
	}
	content := "已拒绝"
	if canceledApproval(d) {
		content = "已取消，未执行"
	}
	p.s.emit(map[string]any{"type": "tool_result", "id": d.CallID, "status": "failed", "isError": true, "content": content})
}

// toolCallEvent、toolResultEvent 主会话和旁路小窗共用，两边的工具卡才长得一样。
func toolCallEvent(d *potat.ToolCallCompleted) map[string]any {
	var input any = json.RawMessage(d.Input)
	if len(d.Input) == 0 {
		input = map[string]any{}
	}
	return map[string]any{"type": "tool_call", "id": d.CallID, "name": d.Name, "kind": toolKind(d.Name), "title": toolTitle(d.Name, d.Input), "input": input, "status": "in_progress"}
}

func toolResultEvent(d *potat.ToolCompleted) map[string]any {
	failed := d.IsError || d.Outcome != "success" && d.Outcome != "synthetic"
	ev := map[string]any{"type": "tool_result", "id": d.CallID, "status": "completed", "content": blocksText(d.Content)}
	if failed {
		ev["status"], ev["isError"] = "failed", true
	}
	return ev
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

// command 把空闲时跑的斜杠命令当成一轮回复，App 照样等 done 收尾；轮中跑的只给结果。/context、/usage 画成卡片。
func (p *pump) command(d *potat.CommandCompleted) {
	stop := "end_turn"
	if d.Error != "" {
		stop = "error"
		p.s.emit(map[string]any{"type": "error", "message": d.Error})
	} else if card := commandCard(d.Name, d.Data); card != nil {
		if card["kind"] == "usage" { // potatOS 的 /usage 只有 token，用时、总时长、增删行数 glados 自己记
			card["apiMs"], card["totalMs"] = p.apiMs, time.Since(p.opened).Milliseconds()
			card["added"], card["removed"] = p.changes()
		}
		p.s.emit(map[string]any{"type": "card", "card": card})
	} else if d.Text != "" {
		p.s.emit(map[string]any{"type": "text_delta", "text": d.Text})
	}
	if !p.running && !p.prompted(d.CommandID) { // 带提示词的命令接着跑一轮，done 等那一轮结束再发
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
		if approverCanceled(p.lastStop) {
			stop = "cancelled" // 用户取消了审批或提问：审批人本身是审批点上的 hook，这不是被 hook 拦下
		} else {
			p.s.emit(map[string]any{"type": "error", "message": "被 hook 拦下" + hookDetail(p.lastStop, d)})
		}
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

// potatOS 审批结果的 verdict，取值与 kernel.Verdict 逐字相同。
const (
	verdictDeny        = "deny"
	verdictDenyAndStop = "deny_and_stop"
)

// canceledApproval 是用户取消了这次审批：Broker 回 deny_and_stop 时用的就是这句理由；这一轮被打断时内核把审批人记成 canceled。
func canceledApproval(d *potat.ApprovalResolved) bool {
	return d.Reason == perm.CanceledReason || d.By == "canceled"
}

// approverCanceled 说这一轮是用户取消了审批或提问才停下的：审批人就是审批点上的 hook，取消也以 hook_stopped 结束。
func approverCanceled(d *potat.ApprovalResolved) bool {
	return d != nil && d.Reason == perm.CanceledReason
}

// hookDetail 说清是哪位审批人、为什么停下这一轮；没有审批人留下的说明时退回这一轮的错误信息。
func hookDetail(ap *potat.ApprovalResolved, d *potat.TurnCompleted) string {
	if ap == nil {
		return errorDetail(d)
	}
	who := ap.By
	if who == "" {
		who = "审批"
	}
	if ap.Reason == "" {
		return "（" + who + "）"
	}
	return "（" + who + "：" + ap.Reason + "）"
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

// openCompact 开一张「压缩上下文」的卡，照 App 现在的做法：不然自动压缩看不见，上下文莫名其妙变小。
func (p *pump) openCompact() string {
	if p.compact == "" {
		p.compacts++
		p.compact = fmt.Sprintf("compact-%d", p.compacts)
		p.s.emit(map[string]any{"type": "tool_call", "id": p.compact, "name": "compact", "kind": "think", "title": "压缩上下文", "status": "in_progress"})
	}
	return p.compact
}

// tasks 发活着的后台任务全集，整套替换（App 当电平信号用）；还有前台调用等着的不算，可转后台的工具每次调用都是这样的任务。
// 转后台时内核不发快照事件，所以 toBackground 成功后也调它，两个 goroutine 都会进来。
func (p *pump) tasks() {
	p.tasksMu.Lock()
	defer p.tasksMu.Unlock()
	list := []map[string]any{}
	for _, t := range p.listTasks() {
		if t.Foreground || t.Status != "pending" && t.Status != "running" && t.Status != "waiting_input" {
			continue
		}
		p.listed[t.ID] = true
		item := map[string]any{"id": t.ID, "kind": t.Kind, "title": t.Title}
		if t.CallID != "" {
			item["callId"] = t.CallID
			if t.Kind == "subagent" {
				item["agentCallId"] = t.CallID // 后台子 agent：任务详情据此改成看它的工具卡
			}
		}
		list = append(list, item)
	}
	b, _ := json.Marshal(list)
	if string(b) == p.lastTasks {
		return
	}
	p.lastTasks = string(b)
	p.s.emit(map[string]any{"type": "tasks", "tasks": list})
}

// retryCause 照 App 的 retryNote：重试时状态行上的一句。
var retryCause = map[string]string{"rate_limited": "限流或额度不足", "transient": "服务出错", "quota": "计费出错", "auth": "鉴权失败"}

func retryNote(d *potat.ModelRetry) string {
	why, ok := retryCause[d.ErrorClass]
	if !ok {
		why = "报错"
	}
	if d.Status != 0 {
		why += fmt.Sprintf("（%d）", d.Status)
	}
	return fmt.Sprintf("模型提供商%s，%d 秒后第 %d 次重试", why, max(1, (d.DelayMs+500)/1000), d.Attempt)
}

// afterTurn 在一轮正常结束后，后台起标题（只起一次）和预测下一句；都是另一次模型调用，不挡事件流。
func (p *pump) afterTurn() {
	p.s.mu.Lock()
	ag, sess, bg, suggest := p.s.ag, p.s.sess, p.s.bg, p.s.suggest
	p.s.mu.Unlock()
	if ag == nil || sess == nil {
		return
	}
	if !p.titled {
		p.titled = true
		go func() {
			t, err := ag.Title(bg, sess)
			if err != nil {
				fmt.Fprintln(os.Stderr, "glados: title:", err) // stdout 只能有协议帧
			} else if t != "" {
				p.s.emit(map[string]any{"type": "title", "title": t})
			}
		}()
	}
	if suggest {
		ctx, cancel := context.WithCancel(bg)
		p.cancelHint = cancel
		go func() {
			defer cancel()
			t, err := ag.Suggest(ctx, sess)
			switch {
			case ctx.Err() != nil:
			case err != nil:
				fmt.Fprintln(os.Stderr, "glados: suggestion:", err)
			case t != "":
				p.s.emit(map[string]any{"type": "suggestion", "text": t})
			}
		}()
	}
}
