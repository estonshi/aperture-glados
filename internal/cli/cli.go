// Package cli 是独立命令行前端：交互 REPL 和 -p 无头模式（dev-docs/07-cli.md）。
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"strings"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// Options 是命令行里决定前端怎么跑的部分，其余的在 config.Flags 里。
type Options struct {
	Prompt       string
	Print        bool
	OutputFormat string // text（默认）或 json，只对 -p 有效
	Continue     bool
	Resume       bool
	ResumeID     string // 空表示让人从列表里选
	ForkSession  bool
}

// Run 是解析完参数之后的入口，返回进程退出码。
func Run(ctx context.Context, cfg *config.Config, o Options, stdin io.Reader, stdout, stderr io.Writer) int {
	if o.Print {
		return runPrint(ctx, cfg, o, stdin, stdout, stderr)
	}
	return runREPL(ctx, cfg, o, stdin, stdout, stderr)
}

// closeAgent 用新的 ctx 收尾：ctx 可能已被 Ctrl-C 取消，收尾会等不完。
func closeAgent(ag *potat.Agent, stderr io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ag.Close(ctx); err != nil {
		fmt.Fprintln(stderr, "glados: close:", err)
	}
}

// resolveResume 在装配前定下要恢复的会话：--continue 和 --resume 不带 id 时先把列表读出来，
// 装配时才能按这个会话的 agent 标签套用同一个主 agent（dev-docs/17-main-agent.md）。pick 为 nil 时不能让人选（-p）。
func resolveResume(ctx context.Context, cfg *config.Config, o *Options, pick func([]potat.SessionSummary) (string, error)) error {
	id := o.ResumeID
	if id == "" && (o.Continue || o.Resume) {
		list, err := potat.StoredSessions(cfg)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return errors.New("no conversation found to continue in this directory")
		}
		id = list[0].ID
		if o.Resume {
			if pick == nil {
				return errors.New("--resume needs a session id with --print")
			}
			if id, err = pick(list); err != nil {
				return err
			}
		}
	}
	o.ResumeID, cfg.ResumeSessionID = id, id
	return nil
}

// openSession 按 --resume / --fork-session 打开会话；恢复哪个由 resolveResume 在装配前定好，没有就是新会话。
func openSession(ctx context.Context, ag *potat.Agent, o Options) (sess *potat.Session, resumed bool, err error) {
	if o.ResumeID == "" {
		sess, err = ag.NewSession(ctx)
		return sess, false, err
	}
	if o.ForkSession {
		sess, err = ag.ResumeFork(ctx, o.ResumeID, "")
	} else {
		sess, err = ag.Resume(ctx, o.ResumeID)
	}
	if errors.Is(err, potat.ErrSessionNotFound) {
		return nil, false, fmt.Errorf("no conversation found with session id %s", o.ResumeID)
	}
	return sess, err == nil, err
}

// stdinWait 照实测 claude 2.1.312：管道 3 秒都没来数据就不读了，CI 里一直不关的 stdin 才不会卡住；测试里改短。
var stdinWait = 3 * time.Second

// printInput 照实测 claude 2.1.312：提示词参数在前，管道进来的内容换行接在后面。
func printInput(prompt string, stdin io.Reader, stderr io.Writer) (string, error) {
	if f, ok := stdin.(*os.File); ok {
		if st, err := f.Stat(); err != nil || st.Mode()&os.ModeCharDevice != 0 {
			return prompt, nil // 终端不是管道，不等它输入
		}
	}
	got := make(chan error, 1)
	var first []byte
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := stdin.Read(buf)
			if n > 0 || err != nil {
				first = buf[:n]
				got <- err
				return
			}
		}
	}()
	select {
	case <-time.After(stdinWait):
		fmt.Fprintln(stderr, "Warning: no stdin data received in 3s, proceeding without it. If piping from a slow command, redirect stdin explicitly: < /dev/null to skip, or wait longer.")
		return prompt, nil
	case err := <-got:
		if err != nil && err != io.EOF {
			return "", err
		}
		if err == nil {
			rest, err := io.ReadAll(stdin)
			if err != nil {
				return "", err
			}
			first = append(first, rest...)
		}
	}
	piped := strings.TrimSpace(string(first))
	switch {
	case piped == "":
		return prompt, nil
	case prompt == "":
		return piped, nil
	}
	return prompt + "\n" + piped, nil
}

func runPrint(ctx context.Context, cfg *config.Config, o Options, stdin io.Reader, stdout, stderr io.Writer) int {
	input, err := printInput(o.Prompt, stdin, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	if strings.TrimSpace(input) == "" {
		fmt.Fprintln(stderr, "glados: input must be provided either through stdin or as a prompt argument when using --print")
		return 2
	}
	if err := resolveResume(ctx, cfg, &o, nil); err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	ag, err := potat.New(cfg, nil) // -p 没人能批：要审批的调用照 Claude Code 一律拒绝
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer closeAgent(ag, stderr)
	for _, a := range ag.Announcements() {
		fmt.Fprintln(stderr, a)
	}
	sess, _, err := openSession(ctx, ag, o)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	start := time.Now()
	return printTurn(sess.RunCancelable(ctx, input), o.OutputFormat, sess.ID(), start, stdout, stderr)
}

// printTurn 回答写 stdout（照 Claude Code 只写最后一条回复），工具调用和错误写 stderr。
func printTurn(events iter.Seq2[potat.Event, error], format, sessionID string, start time.Time, stdout, stderr io.Writer) int {
	var last string
	var done *potat.TurnCompleted
	for ev, err := range events {
		if err != nil {
			fmt.Fprintln(stderr, "glados:", err)
			return 1
		}
		if len(ev.Path) != 0 {
			continue
		}
		switch d := ev.Data.(type) {
		case *potat.MessageCompleted:
			if t := blocksText(d.Content); d.Role == "assistant" && t != "" {
				last = t
			}
		case *potat.ToolCallCompleted:
			fmt.Fprintf(stderr, "[%s %s]\n", d.Name, d.Input)
		case *potat.CommandCompleted:
			last = d.Text
		case *potat.TurnCompleted:
			done = d
		}
	}
	if done == nil {
		fmt.Fprintln(stderr, "glados: the turn did not finish")
		return 1
	}
	ok := done.Outcome == potat.OutcomeCompleted || done.Outcome == potat.OutcomeCommand
	if format == "json" {
		writeJSONResult(stdout, sessionID, last, done, time.Since(start), ok)
	} else {
		fmt.Fprintln(stdout, last)
	}
	if ok {
		return 0
	}
	if done.Error != nil {
		fmt.Fprintf(stderr, "glados: turn ended %s: %s\n", done.Outcome, done.Error.Message)
	} else {
		fmt.Fprintf(stderr, "glados: turn ended %s\n", done.Outcome)
	}
	return 1
}

// writeJSONResult 写 Claude Code --output-format json 的 result 对象；花费算不出来，不写 total_cost_usd。
func writeJSONResult(w io.Writer, sessionID, text string, d *potat.TurnCompleted, took time.Duration, ok bool) {
	subtype := "success"
	switch {
	case d.Outcome == potat.OutcomeMaxSteps:
		subtype = "error_max_turns"
	case !ok:
		subtype = "error_during_execution"
	}
	u := d.Usage
	res := map[string]any{
		"type":        "result",
		"subtype":     subtype,
		"is_error":    !ok,
		"duration_ms": took.Milliseconds(),
		"num_turns":   d.Steps,
		"result":      text,
		"session_id":  sessionID,
		"usage": map[string]int64{
			"input_tokens":                max(u.InputTokens-u.CacheReadTokens-u.CacheWriteTokens, 0), // Claude Code 的 input_tokens 不含缓存
			"cache_creation_input_tokens": u.CacheWriteTokens,
			"cache_read_input_tokens":     u.CacheReadTokens,
			"output_tokens":               u.OutputTokens,
		},
	}
	b, _ := json.Marshal(res)
	fmt.Fprintln(w, string(b))
}
