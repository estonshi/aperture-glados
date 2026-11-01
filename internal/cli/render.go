package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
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
	out  io.Writer
	busy atomic.Bool

	blocks    map[string]*textBlock // MessageID/BlockIndex → 正在流式输出的一段文字
	order     []string
	thinking  map[string]bool
	anomalies map[string]bool
}

type textBlock struct {
	text    string // 收到的全部文字
	written int    // 已经写到终端的字节数，只按整行写
}

func newRenderer(out io.Writer) *renderer {
	return &renderer{out: out, blocks: map[string]*textBlock{}, thinking: map[string]bool{}, anomalies: map[string]bool{}}
}

func (r *renderer) handle(ev potat.Event) {
	switch d := ev.Data.(type) {
	case *potat.TurnStarted:
		r.busy.Store(true)
	case *potat.ReasoningDelta:
		if !r.thinking[d.MessageID] {
			r.thinking[d.MessageID] = true
			r.flush()
			fmt.Fprintln(r.out, dim+"✻ Thinking…"+reset)
		}
	case *potat.MessageDelta:
		if d.Channel == "text" {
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
		fmt.Fprintln(r.out, "⏺ "+callLine(d.Name, d.Input))
	case *potat.ToolCompleted:
		r.flush()
		fmt.Fprintln(r.out, resultLine(d.Outcome, d.IsError, d.Content))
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
		r.busy.Store(false)
		if line := turnEnd(d); line != "" {
			fmt.Fprintln(r.out, line)
		}
	}
}

// add 只写出完整的行：readline 重画提示符时会清掉半截的行。
func (r *renderer) add(key, s string) {
	b, ok := r.blocks[key]
	if !ok {
		b = &textBlock{}
		r.blocks[key] = b
		r.order = append(r.order, key)
	}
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
		b, ok := r.blocks[key]
		if !ok {
			b = &textBlock{}
			r.blocks[key] = b
			r.order = append(r.order, key)
		}
		if !strings.HasPrefix(blk.Text, b.text[:b.written]) {
			fmt.Fprintln(r.out, dim+"  (reprinted in full)"+reset)
			b.written = 0
		}
		b.text = blk.Text
	}
	for _, key := range slices.Clone(r.order) {
		if strings.HasPrefix(key, d.MessageID+"/") {
			r.finish(key)
		}
	}
}

// write 把 upto 里还没写出去的部分写出去；一段文字的第一行前加 ⏺，后面的行缩进两格。
func (r *renderer) write(b *textBlock, upto string) {
	if b.written >= len(upto) {
		return
	}
	var out strings.Builder
	for _, line := range strings.SplitAfter(upto[b.written:], "\n") {
		if line == "" {
			continue
		}
		if b.written == 0 && out.Len() == 0 {
			out.WriteString("⏺ ")
		} else {
			out.WriteString("  ")
		}
		out.WriteString(line)
	}
	b.written = len(upto)
	_, _ = io.WriteString(r.out, out.String())
}

// finish 写完一段文字剩下的部分并换行，然后忘掉它。
func (r *renderer) finish(key string) {
	b := r.blocks[key]
	if strings.TrimSpace(b.text) != "" {
		if !strings.HasSuffix(b.text, "\n") {
			b.text += "\n" // 和最后半行一起写，分开写的话 readline 会先把提示符画在半行后面
		}
		r.write(b, b.text)
	}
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
	for _, m := range msgs {
		for _, b := range m.Content {
			switch {
			case m.Role == "user" && b.Type == "text":
				fmt.Fprintln(out, dim+"> "+strings.ReplaceAll(strings.TrimRight(b.Text, "\n"), "\n", "\n  ")+reset)
			case b.Type == "text":
				fmt.Fprintln(out, "⏺ "+strings.ReplaceAll(strings.TrimRight(b.Text, "\n"), "\n", "\n  "))
			case b.Type == "tool_use":
				fmt.Fprintln(out, "⏺ "+callLine(b.Name, b.Input))
			case b.Type == "tool_result":
				fmt.Fprintln(out, resultLine("", b.IsError, b.Content))
			}
		}
	}
}
