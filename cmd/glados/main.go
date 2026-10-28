package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"iter"
	"os"
	"os/signal"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/potat"
)

// version 发布时用 -ldflags "-X main.version=..." 注入。
var version = "0.0.0-dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Printf("glados %s (potatos %s)\n", version, potat.PotatosVersion())
		return
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("glados", flag.ContinueOnError)
	fl.SetOutput(stderr)
	prompt := fl.String("p", "", "run one prompt without the interactive UI, print the answer and exit")
	var f config.Flags
	fl.StringVar(&f.Model, "model", "", "model name; a [1m] suffix selects the 1M context window")
	fl.StringVar(&f.API, "api", "", "anthropic.messages (default), openai.chat or openai.responses")
	fl.StringVar(&f.BaseURL, "base-url", "", "API base URL, e.g. a gateway")
	fl.StringVar(&f.Workdir, "cwd", "", "working directory (default: the current directory)")
	fl.StringVar(&f.ConfigDir, "config-dir", "", "config directory (default: ~/.config/glados)")
	fl.Func("add-dir", "another directory the file tools may use (repeatable)", func(s string) error {
		f.AddDirs = append(f.AddDirs, s)
		return nil
	})
	fl.BoolVar(&f.EnableBash, "enable-bash", false, "let the model run shell commands (no sandbox yet)")
	fl.BoolVar(&f.ClaudeCodePolicy, "claude-code-policy", false, "also enforce Claude Code's managed settings (rules, env, hooks), not only GLaDOS's own")
	fl.StringVar(&f.PermissionMode, "permission-mode", "", "default (default), acceptEdits, plan, bypassPermissions or rules")
	fl.StringVar(&f.AllowedTools, "allowedTools", "", `rules that run without asking, e.g. "Bash(git status), Edit(src/**)"`)
	fl.StringVar(&f.DisallowedTools, "disallowedTools", "", `rules that are always refused, e.g. "Bash(git push:*)"`)
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *prompt == "" {
		fmt.Fprintln(stderr, `glados: interactive mode is not built yet; use: glados -p "..."`)
		return 2
	}
	cfg, err := config.Load(f, os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ag, err := potat.New(cfg, nil) // -p 没人能批：要审批的调用照 Claude Code 一律拒绝
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	defer func() {
		// ctx 可能已被 Ctrl-C 取消，关闭要用新的 ctx，否则收尾等不完。
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := ag.Close(closeCtx); err != nil {
			fmt.Fprintln(stderr, "glados: close:", err)
		}
	}()
	for _, a := range ag.Announcements() {
		fmt.Fprintln(stderr, a)
	}
	sess, err := ag.NewSession(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "glados:", err)
		return 1
	}
	return printTurn(sess.RunCancelable(ctx, *prompt), stdout, stderr)
}

// printTurn 回答写 stdout，工具调用和错误写 stderr，管道里拿到的只有回答。
func printTurn(events iter.Seq2[potat.Event, error], stdout, stderr io.Writer) int {
	code := 1
	for ev, err := range events {
		if err != nil {
			fmt.Fprintln(stderr, "glados:", err)
			return 1
		}
		if len(ev.Path) != 0 {
			continue
		}
		switch d := ev.Data.(type) {
		case *potat.MessageDelta:
			if d.Channel == "text" {
				fmt.Fprint(stdout, d.Text)
			}
		case *potat.ToolCallCompleted:
			fmt.Fprintf(stderr, "[%s %s]\n", d.Name, d.Input)
		case *potat.TurnCompleted:
			fmt.Fprintln(stdout)
			if d.Outcome == potat.OutcomeCompleted {
				code = 0
			} else if d.Error != nil {
				fmt.Fprintf(stderr, "glados: turn ended %s: %s\n", d.Outcome, d.Error.Message)
			} else {
				fmt.Fprintf(stderr, "glados: turn ended %s\n", d.Outcome)
			}
		}
	}
	return code
}
