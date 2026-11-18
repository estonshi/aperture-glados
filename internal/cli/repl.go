package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ergochat/readline"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/potat"
)

const prompt = "> "

// lineReader 是 REPL 用到的 readline 功能，测试换成假的。
type lineReader interface {
	ReadLine() (string, error)
	SetPrompt(string)
	Refresh()
	SaveToHistory(string) error
}

func runREPL(ctx context.Context, cfg *config.Config, o Options, stdin io.Reader, stdout, stderr io.Writer) int {
	k := &keys{}
	rl, err := readline.NewFromConfig(&readline.Config{
		Prompt:                 prompt,
		HistoryFile:            filepath.Join(cfg.ConfigDir, "history"),
		DisableAutoSaveHistory: true, // 审批时敲的数字不进历史
		InterruptPrompt:        "^C",
		AutoComplete:           k,
		Listener:               k.listen,
		Stdin:                  stdin,
		Stdout:                 stdout,
		Stderr:                 stderr,
	})
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer rl.Close()
	return repl(ctx, cfg, o, rl, rl.Stdout(), stderr, k)
}

// repl 是交互模式的主体，测试换上假的终端，k 可以是 nil。
func repl(ctx context.Context, cfg *config.Config, o Options, rl lineReader, out, stderr io.Writer, k *keys) int {
	if k == nil {
		k = &keys{}
	}
	r := newRenderer(out, cfg.Workdir)
	term := &terminal{in: rl, out: out, workdir: cfg.Workdir, status: r.status}
	r.onBusy = term.refresh
	if !cfg.Covered() && !term.trust(cfg, stderr) {
		return 1
	}
	if err := resolveResume(ctx, cfg, &o, term.pick); err != nil { // 要在装配前：主 agent 按恢复的会话的标签选
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	ag, err := potat.New(cfg, term)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer closeAgent(ag, stderr)
	ag.OnModeChange(term.setMode) // 批准计划后自动离开 plan 也要更新提示符
	sess, resumed, err := openSession(ctx, ag, o)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sess.Close(cctx)
	}()
	start := ag.Mode(sess)
	term.setMode(start)
	k.target.Store(&keyTarget{commands: sess.Commands, cycle: func() {
		if err := ag.SetMode(sess, nextMode(ag.Mode(sess), start)); err != nil {
			fmt.Fprintln(out, red+"Error: "+err.Error()+reset)
		}
	}})

	name := "GLaDOS"
	if m := ag.MainAgent(); m != "" {
		name += " · @" + m // 照 CC 在启动标题里显示 @<名字>
	}
	fmt.Fprintf(out, "%s%s · %s · %s%s\n", dim, name, ag.ModelName(), cfg.Workdir, reset)
	for _, a := range ag.Announcements() {
		fmt.Fprintln(out, a)
	}
	if resumed {
		printHistory(out, sess.History())
	}
	fmt.Fprintln(out, dim+"/help for commands · Shift-Tab to switch modes · Ctrl-C to interrupt · Ctrl-C twice or Ctrl-D to exit"+reset)

	stop, err := sess.Subscribe(r.handle, false) // 在发第一句之前订阅，带着提示词启动时开头的事件才不会漏
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer stop()
	tick := time.NewTicker(time.Second) // 忙的时候每秒刷新提示符上的秒数
	defer tick.Stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-tick.C:
				term.refresh()
			case <-done:
				return
			}
		}
	}()
	if o.Prompt != "" {
		send(sess, o.Prompt, out)
	}
	loop(sess, term, r, rl, out)
	return 0
}

func send(sess *potat.Session, text string, out io.Writer) {
	if err := sess.Send(text); err != nil {
		fmt.Fprintln(out, red+"Error: "+err.Error()+reset)
	}
}

// loop 一直读输入：有提问在等就交给提问，否则交给会话，正在跑的一轮会在下一次调模型前收到它。
func loop(sess *potat.Session, term *terminal, r *renderer, in lineReader, out io.Writer) {
	var pending []string // 行尾的 \ 表示续行
	var lastInterrupt time.Time
	for {
		line, err := in.ReadLine()
		switch {
		case errors.Is(err, readline.ErrInterrupt):
			pending = nil
			term.setCont(false)
			switch {
			case term.deliver(reply{cancel: true}):
			case r.busy.Load():
				sess.Interrupt()
			case time.Since(lastInterrupt) < 2*time.Second:
				return
			default:
				lastInterrupt = time.Now()
				fmt.Fprintln(out, dim+"Press Ctrl-C again to exit"+reset)
			}
			continue
		case errors.Is(err, io.EOF):
			if term.deliver(reply{cancel: true}) {
				continue
			}
			return
		case err != nil:
			fmt.Fprintln(out, red+"Error: "+err.Error()+reset)
			return
		}
		if term.deliver(reply{line: line}) {
			continue
		}
		if head, ok := strings.CutSuffix(line, `\`); ok {
			pending = append(pending, head)
			term.setCont(true)
			continue
		}
		text := strings.Join(append(pending, line), "\n")
		pending = nil
		term.setCont(false)
		switch strings.TrimSpace(text) {
		case "":
			continue
		case "/exit", "/quit":
			return
		}
		_ = in.SaveToHistory(text)
		send(sess, text, out)
	}
}

// terminal 在终端里问人：审批、AskUserQuestion、ExitPlanMode，还有 --resume 的会话列表；提示符也归它管。
type terminal struct {
	in      lineReader
	out     io.Writer
	workdir string     // 审批 Edit / Write 时读文件画 diff
	mu      sync.Mutex // 并行的工具调用可能同时要审批，一次只问一个
	pending atomic.Pointer[chan reply]

	pmu    sync.Mutex // 提示符由输入循环、提问、事件和每秒的刷新一起改
	asking bool       // 正在提问时提示符是问题的，状态不往上盖
	cont   bool       // 续行
	mode   string
	shown  string
	status func() string
}

// normal 是没在提问时的提示符：续行时是缩进，否则前面带上忙的状态和不是 default 的模式。
func (t *terminal) normal() string {
	if t.cont {
		return "  "
	}
	var parts []string
	if t.status != nil {
		if s := t.status(); s != "" {
			parts = append(parts, dim+s+reset)
		}
	}
	if l := modeLabel(t.mode); l != "" {
		parts = append(parts, l)
	}
	if len(parts) == 0 {
		return prompt
	}
	return strings.Join(parts, dim+" · "+reset) + " " + prompt
}

// show 和上次一样就不动，每秒的刷新才不会一直重画输入行。
func (t *terminal) show(p string) {
	if p != t.shown {
		t.shown = p
		t.in.SetPrompt(p)
		t.in.Refresh()
	}
}

func (t *terminal) refresh() {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	if !t.asking {
		t.show(t.normal())
	}
}

func (t *terminal) setCont(on bool) {
	t.pmu.Lock()
	t.cont = on
	t.pmu.Unlock()
	t.refresh()
}

func (t *terminal) setMode(mode string) {
	t.pmu.Lock()
	t.mode = mode
	t.pmu.Unlock()
	t.refresh()
}

// ask 换上提问的提示符，unask 换回来。
func (t *terminal) ask(p string) {
	t.pmu.Lock()
	defer t.pmu.Unlock()
	t.asking = true
	t.show(p)
}

func (t *terminal) unask() {
	t.pmu.Lock()
	t.asking = false
	t.pmu.Unlock()
	t.refresh()
}

func modeLabel(mode string) string {
	switch mode {
	case "acceptEdits":
		return dim + "⏵⏵ accept edits" + reset
	case "plan":
		return dim + "⏸ plan mode" + reset
	case "bypassPermissions":
		return red + "⏵⏵ bypass permissions" + reset
	case "rules":
		return dim + "⏵ rules mode" + reset
	}
	return ""
}

// nextMode 照 Claude Code 的 Shift-Tab：default → acceptEdits → plan → default；开局是 bypassPermissions 或 rules 时它也在圈里。
func nextMode(cur, start string) string {
	if cur == "" {
		cur = "default"
	}
	ring := []string{"default", "acceptEdits", "plan"}
	if start != "" && !slices.Contains(ring, start) {
		ring = append(ring, start)
	}
	return ring[(slices.Index(ring, cur)+1)%len(ring)]
}

// keys 接 readline 的 Tab 补全和按键回调；会话开了之后 repl 才填上 target，之前按了什么都不做。
type keys struct {
	target atomic.Pointer[keyTarget]
}

type keyTarget struct {
	commands func() []potat.CommandInfo
	cycle    func()
}

// Do 实现 readline.AutoCompleter：行首的 /xxx 补全成斜杠命令。
func (k *keys) Do(line []rune, pos int) ([][]rune, int) {
	head := string(line[:pos])
	tg := k.target.Load()
	if tg == nil || !strings.HasPrefix(head, "/") || strings.ContainsAny(head, " \t") {
		return nil, 0
	}
	word := head[1:]
	names := []string{"exit"}
	for _, c := range tg.commands() {
		names = append(names, strings.TrimPrefix(c.Name, "/"))
	}
	slices.Sort(names)
	var out [][]rune
	for _, n := range slices.Compact(names) {
		if rest, ok := strings.CutPrefix(n, word); ok {
			out = append(out, []rune(rest+" "))
		}
	}
	return out, len([]rune(word))
}

// listen 是 readline 每个按键的回调，Shift-Tab 切权限模式；切模式会回调改提示符，放到别的 goroutine 里免得和 readline 抢锁。
func (k *keys) listen(line []rune, pos int, key rune) ([]rune, int, bool) {
	if tg := k.target.Load(); tg != nil && key == readline.MetaShiftTab {
		go tg.cycle()
	}
	return nil, 0, false
}

type reply struct {
	line   string
	cancel bool
}

var errCanceled = errors.New("canceled")

// deliver 由输入循环调用：有提问在等就把这一行交过去。
func (t *terminal) deliver(r reply) bool {
	if p := t.pending.Load(); p != nil {
		select {
		case *p <- r:
			return true
		default:
		}
	}
	return false
}

// read 换上提问的提示符，等输入循环交来下一行；Ctrl-C 算取消。
func (t *terminal) read(ctx context.Context, p string) (string, error) {
	ch := make(chan reply, 1)
	t.pending.Store(&ch)
	t.ask(p)
	defer func() {
		t.pending.Store(nil)
		t.unask()
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-ch:
		if r.cancel {
			return "", errCanceled
		}
		return strings.TrimSpace(r.line), nil
	}
}

// choose 让人从 1..n 里选一个。
func (t *terminal) choose(ctx context.Context, n int) (int, error) {
	for {
		s, err := t.read(ctx, fmt.Sprintf("Choose 1-%d: ", n))
		if err != nil {
			return 0, err
		}
		if i, err := strconv.Atoi(s); err == nil && i >= 1 && i <= n {
			return i - 1, nil
		}
	}
}

// Ask 实现 potat.Asker；取消时回空的 OptionID，Broker 会停下这一轮。
func (t *terminal) Ask(ctx context.Context, a potat.ApprovalAsk) (potat.ApprovalAnswer, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var ans potat.ApprovalAnswer
	var err error
	switch a.Tool {
	case "AskUserQuestion":
		ans, err = t.askQuestions(ctx, a)
	case "ExitPlanMode":
		ans, err = t.askPlan(ctx, a)
	default:
		ans, err = t.askPermission(ctx, a)
	}
	if errors.Is(err, errCanceled) {
		return potat.ApprovalAnswer{}, nil
	}
	return ans, err
}

func (t *terminal) askPermission(ctx context.Context, a potat.ApprovalAsk) (potat.ApprovalAnswer, error) {
	var in map[string]any
	_ = json.Unmarshal(a.Input, &in)
	fmt.Fprintln(t.out)
	if cmd, ok := in["command"].(string); ok && a.Tool == "Bash" {
		fmt.Fprintln(t.out, "Allow Bash to run:\n  "+strings.ReplaceAll(cmd, "\n", "\n  "))
	} else {
		fmt.Fprintln(t.out, "Allow "+callLine(a.Tool, a.Input)+"?")
		if _, lines := fileDiff(t.workdir, a.Tool, a.Input, true); len(lines) > 0 {
			fmt.Fprintln(t.out, strings.Join(formatDiff(lines, "  ", 0), "\n"))
		}
	}
	if a.Reason != "" {
		fmt.Fprintln(t.out, "  Reason: "+a.Reason)
	}
	return t.options(ctx, a)
}

// options 列出 Broker 给的选项让人选，拒绝时可以顺带告诉模型该怎么做。
func (t *terminal) options(ctx context.Context, a potat.ApprovalAsk) (potat.ApprovalAnswer, error) {
	for i, o := range a.Options {
		fmt.Fprintf(t.out, "  %d. %s\n", i+1, o.Name)
	}
	i, err := t.choose(ctx, len(a.Options))
	if err != nil {
		return potat.ApprovalAnswer{}, err
	}
	ans := potat.ApprovalAnswer{OptionID: a.Options[i].ID}
	if ans.OptionID == "reject_once" {
		if ans.Message, err = t.read(ctx, "Tell the model what to do instead (Enter to skip): "); err != nil {
			return potat.ApprovalAnswer{}, err
		}
	}
	return ans, nil
}

func (t *terminal) askPlan(ctx context.Context, a potat.ApprovalAsk) (potat.ApprovalAnswer, error) {
	var in struct {
		Plan string `json:"plan"`
	}
	_ = json.Unmarshal(a.Input, &in)
	fmt.Fprintln(t.out, "\nReady to leave plan mode with this plan:")
	fmt.Fprintln(t.out, "  "+strings.ReplaceAll(strings.TrimSpace(in.Plan), "\n", "\n  "))
	return t.options(ctx, a)
}

func (t *terminal) askQuestions(ctx context.Context, a potat.ApprovalAsk) (potat.ApprovalAnswer, error) {
	var in struct {
		Questions []struct {
			Question string `json:"question"`
			Header   string `json:"header"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
			MultiSelect bool `json:"multiSelect"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(a.Input, &in)
	answers := map[string]string{}
	for _, q := range in.Questions {
		fmt.Fprintf(t.out, "\n[%s] %s\n", q.Header, q.Question)
		for i, o := range q.Options {
			line := fmt.Sprintf("  %d. %s", i+1, o.Label)
			if o.Description != "" {
				line += dim + " — " + o.Description + reset
			}
			fmt.Fprintln(t.out, line)
		}
		hint := "Pick a number, or type your own answer: "
		if q.MultiSelect {
			hint = "Pick numbers separated by commas, or type your own answer: "
		}
		for answers[q.Question] == "" {
			s, err := t.read(ctx, hint)
			if err != nil {
				return potat.ApprovalAnswer{}, err
			}
			answers[q.Question] = pickLabels(s, len(q.Options), q.MultiSelect, func(i int) string { return q.Options[i].Label })
		}
	}
	return potat.ApprovalAnswer{OptionID: "allow_once", Answers: answers}, nil
}

// pickLabels 把「1,3」这样的回答换成选项的文字；不是合法编号就当人自己写的答案。
func pickLabels(s string, n int, multi bool, label func(int) string) string {
	parts := strings.Split(s, ",")
	if !multi && len(parts) > 1 {
		return s
	}
	var labels []string
	for _, p := range parts {
		i, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || i < 1 || i > n {
			return s
		}
		labels = append(labels, label(i-1))
	}
	return strings.Join(labels, ", ")
}

// pick 是 --resume 不带 id 时的会话列表。
// trust 照 CC 在没信任过的目录启动时问一次：项目里的 settings 能放行工具、跑 hooks；不信任就退出。
func (t *terminal) trust(cfg *config.Config, stderr io.Writer) bool {
	fmt.Fprintf(t.out, "Do you trust the files in this folder?\n  %s\n%sGLaDOS will be able to read, edit and run files here, and the project's settings can allow tools and run hooks.%s\n  1. Yes, proceed\n  2. No, exit\n", cfg.ProjectRoot(), dim, reset)
	defer t.unask()
	for {
		t.ask("Choose 1-2: ")
		line, err := t.in.ReadLine()
		if err != nil {
			return false
		}
		switch strings.TrimSpace(line) {
		case "1":
			if err := cfg.Trust(); err != nil {
				fmt.Fprintln(stderr, "glados: saving the trust:", err)
			}
			return true
		case "2":
			return false
		}
	}
}

// ApproveMCP 照 CC 在用项目里的 MCP server 之前问一次，选择记进项目本地的 settings。
func (t *terminal) ApproveMCP(name, source string) (string, error) {
	fmt.Fprintf(t.out, "New MCP server found in %s: %s\n  1. Use this and all future MCP servers in this project\n  2. Use this MCP server\n  3. Continue without using this MCP server\n", source, name)
	defer t.unask()
	for {
		t.ask("Choose 1-3: ")
		line, err := t.in.ReadLine()
		if err != nil {
			return "", errors.New("no answer for the MCP server " + name)
		}
		if c, ok := map[string]string{"1": "all", "2": "yes", "3": "no"}[strings.TrimSpace(line)]; ok {
			return c, nil
		}
	}
}

func (t *terminal) pick(list []potat.SessionSummary) (string, error) {
	list = list[:min(len(list), 20)]
	fmt.Fprintln(t.out, "Resume which conversation?")
	for i, s := range list {
		when := ""
		if !s.Updated.IsZero() {
			when = s.Updated.Local().Format("01-02 15:04")
		}
		fmt.Fprintf(t.out, "  %2d. %s  %s%s  %s%s\n", i+1, clip(s.Title, 60), dim, when, s.ID, reset)
	}
	defer t.unask()
	for {
		t.ask(fmt.Sprintf("Choose 1-%d: ", len(list)))
		line, err := t.in.ReadLine()
		if err != nil {
			return "", errors.New("no conversation selected")
		}
		if i, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && i >= 1 && i <= len(list) {
			return list[i-1].ID, nil
		}
	}
}
