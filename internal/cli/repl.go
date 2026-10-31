package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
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
	rl, err := readline.NewFromConfig(&readline.Config{
		Prompt:                 prompt,
		HistoryFile:            filepath.Join(cfg.ConfigDir, "history"),
		DisableAutoSaveHistory: true, // 审批时敲的数字不进历史
		InterruptPrompt:        "^C",
		Stdin:                  stdin,
		Stdout:                 stdout,
		Stderr:                 stderr,
	})
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer rl.Close()
	return repl(ctx, cfg, o, rl, rl.Stdout(), stderr)
}

// repl 是交互模式的主体，测试换上假的终端。
func repl(ctx context.Context, cfg *config.Config, o Options, rl lineReader, out, stderr io.Writer) int {
	term := &terminal{in: rl, out: out}
	if !cfg.Covered() && !term.trust(cfg, stderr) {
		return 1
	}
	ag, err := potat.New(cfg, term)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer closeAgent(ag, stderr)
	sess, resumed, err := openSession(ctx, ag, o, term.pick)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sess.Close(cctx)
	}()

	fmt.Fprintf(out, "%sGLaDOS · %s · %s%s\n", dim, cfg.Model.Name, cfg.Workdir, reset)
	for _, a := range ag.Announcements() {
		fmt.Fprintln(out, a)
	}
	if resumed {
		printHistory(out, sess.History())
	}
	fmt.Fprintln(out, dim+"/help for commands · Ctrl-C to interrupt · Ctrl-C twice or Ctrl-D to exit"+reset)

	r := newRenderer(out)
	stop, err := sess.Subscribe(r.handle, false) // 在发第一句之前订阅，带着提示词启动时开头的事件才不会漏
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer stop()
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
			in.SetPrompt(prompt)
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
			in.SetPrompt("  ")
			continue
		}
		text := strings.Join(append(pending, line), "\n")
		pending = nil
		in.SetPrompt(prompt)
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

// terminal 在终端里问人：审批、AskUserQuestion、ExitPlanMode，还有 --resume 的会话列表。
type terminal struct {
	in      lineReader
	out     io.Writer
	mu      sync.Mutex // 并行的工具调用可能同时要审批，一次只问一个
	pending atomic.Pointer[chan reply]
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
	t.in.SetPrompt(p)
	t.in.Refresh()
	defer func() {
		t.pending.Store(nil)
		t.in.SetPrompt(prompt)
		t.in.Refresh()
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
	defer t.in.SetPrompt(prompt)
	for {
		t.in.SetPrompt("Choose 1-2: ")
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
	defer t.in.SetPrompt(prompt)
	for {
		t.in.SetPrompt("Choose 1-3: ")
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
	for {
		t.in.SetPrompt(fmt.Sprintf("Choose 1-%d: ", len(list)))
		line, err := t.in.ReadLine()
		if err != nil {
			return "", errors.New("no conversation selected")
		}
		if i, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && i >= 1 && i <= len(list) {
			t.in.SetPrompt(prompt)
			return list[i-1].ID, nil
		}
	}
}
