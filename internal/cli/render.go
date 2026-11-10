package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/estonshi/aperture-glados/internal/potat"
)

const (
	dim   = "\x1b[2m"
	red   = "\x1b[31m"
	reset = "\x1b[0m"
)

// renderer 把主对话的事件画到终端；只在一个 goroutine 里用，busy 给输入循环判断 Ctrl-C 是打断这一轮还是退出。
type renderer struct {
	out     io.Writer
	workdir string // Edit 的结果要回文件里找行号
	busy    atomic.Bool
	onBusy  func() // 一轮开始、结束时马上刷新提示符，不等下一秒

	mu     sync.Mutex // 下面三项给提示符的状态读，那边在另一个 goroutine
	since  time.Time
	doing  string
	tokens int64

	blocks    map[string]*textBlock // MessageID/BlockIndex → 正在流式输出的一段文字
	order     []string
	thinking  map[string]bool
	anomalies map[string]bool
	calls     map[string]*call // CallID → 还没出结果的调用
}

type textBlock struct {
	text    string // 收到的全部文字
	written int    // 已经交给 md 的字节数，只按整行交
	shown   bool   // 第一行写出去了没有，第一行前面加 ⏺
	md      markdown
}

// call 记着调用的参数和有没有问过人：问过的 diff 审批时已经看过，结果里不再画。
type call struct {
	input json.RawMessage
	asked bool
}

func newRenderer(out io.Writer, workdir string) *renderer {
	return &renderer{out: out, workdir: workdir, blocks: map[string]*textBlock{}, thinking: map[string]bool{}, anomalies: map[string]bool{}, calls: map[string]*call{}}
}

var spinner = []rune("·✢✳✶✻✽")

// status 是忙的时候提示符前面那一段：在做什么、多久了、这一轮模型输出了多少 token；不忙时是空串。
func (r *renderer) status() string {
	if !r.busy.Load() {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	took := time.Since(r.since)
	s := fmt.Sprintf("%c %s · %s", spinner[int(took/time.Second)%len(spinner)], r.doing, elapsed(took))
	if r.tokens > 0 {
		s += " · ↓" + tokenCount(r.tokens) + " tokens"
	}
	return s
}

func (r *renderer) setDoing(s string) {
	r.mu.Lock()
	r.doing = s
	r.mu.Unlock()
}

func (r *renderer) busyChanged(on bool) {
	if on {
		r.mu.Lock()
		r.since, r.doing, r.tokens = time.Now(), "Working", 0
		r.mu.Unlock()
	}
	r.busy.Store(on)
	if r.onBusy != nil {
		r.onBusy()
	}
}

func elapsed(d time.Duration) string {
	s := int(d / time.Second)
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return fmt.Sprintf("%dm %02ds", s/60, s%60)
}

func tokenCount(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1_000_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
}

func (r *renderer) handle(ev potat.Event) {
	switch d := ev.Data.(type) {
	case *potat.TurnStarted:
		r.busyChanged(true)
	case *potat.ReasoningDelta:
		r.setDoing("Thinking")
		if !r.thinking[d.MessageID] {
			r.thinking[d.MessageID] = true
			r.flush()
			fmt.Fprintln(r.out, dim+"✻ Thinking…"+reset)
		}
	case *potat.MessageDelta:
		if d.Channel == "text" {
			r.setDoing("Responding")
			r.add(fmt.Sprintf("%s/%d", d.MessageID, d.BlockIndex), d.Text)
		}
	case *potat.MessageCompleted:
		if d.Role == "assistant" && !d.Copy {
			r.complete(d)
		}
	case *potat.MessageDiscarded:
		if r.drop(d.MessageID) {
			fmt.Fprintln(r.out, dim+"  (that reply was discarded: "+d.Reason+")"+reset)
		}
	case *potat.ToolCallCompleted:
		r.flush()
		r.calls[d.CallID] = &call{input: d.Input}
		fmt.Fprintln(r.out, strings.Join(callLines(d.Name, d.Input), "\n"))
	case *potat.ApprovalRequested:
		r.setDoing("Waiting for approval")
		if c := r.calls[d.CallID]; c != nil {
			c.asked = true
		}
	case *potat.ToolStarted:
		r.setDoing("Running " + d.Name)
	case *potat.ToolCompleted:
		r.setDoing("Working")
		r.flush()
		c := r.calls[d.CallID]
		delete(r.calls, d.CallID)
		if lines := r.result(d, c); len(lines) > 0 {
			fmt.Fprintln(r.out, strings.Join(lines, "\n"))
		}
	case *potat.UsageUpdated:
		r.mu.Lock()
		r.tokens += d.Step.OutputTokens
		r.mu.Unlock()
	case *potat.ModelRetry:
		r.setDoing(fmt.Sprintf("Retrying (attempt %d)", d.Attempt))
	case *potat.CompactionStarted:
		r.setDoing("Compacting")
	case *potat.Compacted, *potat.CompactionFailed:
		r.setDoing("Working")
	case *potat.CommandCompleted:
		r.flush()
		if d.Error != "" {
			fmt.Fprintln(r.out, red+d.Error+reset)
		} else if d.Text != "" {
			fmt.Fprintln(r.out, strings.TrimRight(d.Text, "\n"))
		}
	case *potat.ModelAnomaly:
		if !r.anomalies[d.MessageID] {
			r.anomalies[d.MessageID] = true
			r.flush()
			fmt.Fprintln(r.out, dim+"⚠ The reply looks like it is repeating itself; press Ctrl-C to stop it."+reset)
		}
	case *potat.Error:
		r.flush()
		fmt.Fprintln(r.out, red+"Error: "+d.Message+reset)
	case *potat.TurnCompleted:
		r.flush()
		r.busyChanged(false)
		if line := turnEnd(d); line != "" {
			fmt.Fprintln(r.out, line)
		}
	}
}

// result 是一次调用的结果：Edit 成功时给增删行数，没问过人的再画 diff；TodoWrite 成功时清单已经画过了。
func (r *renderer) result(d *potat.ToolCompleted, c *call) []string {
	if c != nil && d.Outcome == "success" && !d.IsError {
		switch d.Name {
		case "TodoWrite":
			return nil
		case "Edit":
			if path, lines := fileDiff(r.workdir, d.Name, c.input, false); lines != nil {
				out := []string{dim + "  ⎿  " + reset + changeSummary(path, lines)}
				if !c.asked {
					out = append(out, formatDiff(lines, "      ", resultMax)...)
				}
				return out
			}
		}
	}
	return []string{resultLine(d.Outcome, d.IsError, d.Content)}
}

// add 只写出完整的行：readline 重画提示符时会清掉半截的行。
func (r *renderer) add(key, s string) {
	b := r.block(key)
	b.text += s
	if i := strings.LastIndexByte(b.text, '\n'); i >= b.written {
		r.write(b, b.text[:i+1])
	}
}

// complete 用完整内容补齐：增量丢了的部分补上，和已经写出去的对不上就整段重印（dev-docs/07-cli.md §7.2 第 1 条）。
func (r *renderer) complete(d *potat.MessageCompleted) {
	var keys []string // 增量的 BlockIndex 算上了宿主看不到的块，所以按文字块的先后对上
	for _, k := range r.order {
		if strings.HasPrefix(k, d.MessageID+"/") {
			keys = append(keys, k)
		}
	}
	j := 0
	for _, blk := range d.Content {
		if blk.Type != "text" {
			continue
		}
		key := fmt.Sprintf("%s/final%d", d.MessageID, j)
		if j < len(keys) {
			key = keys[j]
		}
		j++
		b := r.block(key)
		if !strings.HasPrefix(blk.Text, b.text[:b.written]) {
			fmt.Fprintln(r.out, dim+"  (reprinted in full)"+reset)
			b.written, b.shown, b.md = 0, false, markdown{}
		}
		b.text = blk.Text
	}
	for _, key := range slices.Clone(r.order) {
		if strings.HasPrefix(key, d.MessageID+"/") {
			r.finish(key)
		}
	}
}

func (r *renderer) block(key string) *textBlock {
	b, ok := r.blocks[key]
	if !ok {
		b = &textBlock{}
		r.blocks[key] = b
		r.order = append(r.order, key)
	}
	return b
}

// write 把 upto 里还没交出去的整行交给 Markdown 渲染，再把渲染好的行写出去。
func (r *renderer) write(b *textBlock, upto string) {
	if b.written >= len(upto) {
		return
	}
	var lines []string
	for _, line := range strings.SplitAfter(upto[b.written:], "\n") {
		if line != "" {
			lines = append(lines, b.md.line(strings.TrimSuffix(line, "\n"))...)
		}
	}
	b.written = len(upto)
	r.emit(b, lines)
}

// emit 一次写出几行：一段文字的第一行前加 ⏺，后面的行缩进两格。
func (r *renderer) emit(b *textBlock, lines []string) {
	var out strings.Builder
	for _, line := range lines {
		if b.shown {
			out.WriteString("  ")
		} else {
			out.WriteString("⏺ ")
			b.shown = true
		}
		out.WriteString(line + "\n")
	}
	_, _ = io.WriteString(r.out, out.String())
}

// finish 写完一段文字剩下的部分（包括攒着的表格）并换行，然后忘掉它。
func (r *renderer) finish(key string) {
	b := r.blocks[key]
	if strings.TrimSpace(b.text) != "" {
		if !strings.HasSuffix(b.text, "\n") {
			b.text += "\n" // 和最后半行一起写，分开写的话 readline 会先把提示符画在半行后面
		}
		r.write(b, b.text)
	}
	r.emit(b, b.md.flush())
	r.forget(key)
}

func (r *renderer) forget(key string) {
	delete(r.blocks, key)
	r.order = slices.DeleteFunc(r.order, func(k string) bool { return k == key })
}

// flush 在画别的东西之前把还在缓冲的半行文字写出去。
func (r *renderer) flush() {
	for _, key := range slices.Clone(r.order) {
		r.finish(key)
	}
}

// drop 丢掉一条消息的缓冲，返回是否已经给人看过一部分。
func (r *renderer) drop(messageID string) bool {
	shown := false
	for _, key := range slices.Clone(r.order) {
		if strings.HasPrefix(key, messageID+"/") {
			shown = shown || r.blocks[key].written > 0
			r.forget(key)
		}
	}
	return shown
}

func turnEnd(d *potat.TurnCompleted) string {
	switch d.Outcome {
	case potat.OutcomeCompleted, potat.OutcomeCommand:
		return ""
	case potat.OutcomeInterrupted, potat.OutcomeCanceled:
		return dim + "  ⎿  Interrupted" + reset
	}
	if d.Error != nil {
		return red + fmt.Sprintf("  ⎿  The turn ended (%s): %s", d.Outcome, d.Error.Message) + reset
	}
	return red + fmt.Sprintf("  ⎿  The turn ended: %s", d.Outcome) + reset
}

// callLines 是一次工具调用画出来的样子：TodoWrite 画成清单，其余的一行摘要。
func callLines(name string, input json.RawMessage) []string {
	if name != "TodoWrite" {
		return []string{"⏺ " + callLine(name, input)}
	}
	var in struct {
		Todos []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"todos"`
	}
	_ = json.Unmarshal(input, &in)
	out := []string{"⏺ Update Todos"}
	for i, t := range in.Todos {
		lead := "     "
		if i == 0 {
			lead = dim + "  ⎿  " + reset
		}
		switch t.Status {
		case "completed":
			out = append(out, lead+dim+"☒ "+strike+t.Content+reset)
		case "in_progress":
			out = append(out, lead+bold+"◼ "+t.Content+reset)
		default:
			out = append(out, lead+"☐ "+t.Content)
		}
	}
	if len(in.Todos) == 0 {
		out = append(out, dim+"  ⎿  (empty)"+reset)
	}
	return out
}

// callLine 是一次工具调用的一行摘要，照 Claude Code 写成「工具名(主要参数)」。
func callLine(name string, input json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	for _, k := range []string{"command", "file_path", "pattern", "url", "query", "description", "path"} {
		if s, ok := in[k].(string); ok && s != "" {
			return name + "(" + clip(oneLine(s), 100) + ")"
		}
	}
	return name
}

func resultLine(outcome string, isError bool, content []potat.Block) string {
	text := strings.TrimSpace(blocksText(content))
	first, rest, _ := strings.Cut(text, "\n")
	line := clip(first, 100)
	if n := strings.Count(rest, "\n"); rest != "" {
		line += fmt.Sprintf(" … (+%d lines)", n+1)
	}
	switch {
	case outcome == "denied":
		return red + "  ⎿  Denied: " + clip(oneLine(text), 160) + reset
	case outcome == "interrupted" || outcome == "not_executed":
		return dim + "  ⎿  Not run" + reset
	case isError:
		return red + "  ⎿  " + line + reset
	case line == "":
		return dim + "  ⎿  (no output)" + reset
	}
	return dim + "  ⎿  " + reset + line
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

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}

// printHistory 在恢复会话时把以前的对话画一遍，和实时渲染一个样子。
func printHistory(out io.Writer, msgs []potat.HistoryMessage) {
	inputs := map[string]json.RawMessage{} // tool_use 的 id → 参数，Edit 的结果按参数给增删行数
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == "tool_use" {
				inputs[b.ID] = b.Input
			}
			switch {
			case b.Type == "tool_result" && b.Name == "Edit" && !b.IsError && inputs[b.ID] != nil:
				var in editIn
				_ = json.Unmarshal(inputs[b.ID], &in)
				fmt.Fprintln(out, dim+"  ⎿  "+reset+changeSummary(in.FilePath, lineDiff(splitText(in.OldString), splitText(in.NewString), 0)))
			case m.Role == "user" && b.Type == "text":
				fmt.Fprintln(out, dim+"> "+strings.ReplaceAll(strings.TrimRight(b.Text, "\n"), "\n", "\n  ")+reset)
			case b.Type == "text":
				fmt.Fprintln(out, "⏺ "+strings.Join(mdText(b.Text), "\n  "))
			case b.Type == "tool_use":
				fmt.Fprintln(out, strings.Join(callLines(b.Name, b.Input), "\n"))
			case b.Type == "tool_result" && (b.Name != "TodoWrite" || b.IsError): // TodoWrite 成功时清单已经画过了
				fmt.Fprintln(out, resultLine("", b.IsError, b.Content))
			}
		}
	}
}

// mdText 把一整段文字按 Markdown 画好。
func mdText(s string) []string {
	var m markdown
	var out []string
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		out = append(out, m.line(line)...)
	}
	return append(out, m.flush()...)
}
