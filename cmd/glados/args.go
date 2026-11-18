package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/estonshi/aperture-glados/internal/cli"
	"github.com/estonshi/aperture-glados/internal/config"
)

// options 是命令行解析的结果。
type options struct {
	flags   config.Flags
	run     cli.Options
	help    bool
	version bool
	serve   bool // glados serve --stdio：协议 B，宿主通过 stdin / stdout 驱动（dev-docs/08-protocol.md）
	stdio   bool

	skipPermissions bool
}

type argKind int

const (
	boolArg     argKind = iota
	valueArg            // 必须带一个值
	optionalArg         // 下一个参数不以 - 开头才当值，和 Claude Code 的 --resume [value] 一样
	variadicArg         // 一直吃到下一个以 - 开头的参数，和 Claude Code 的 <tools...> 一样
)

type argSpec struct {
	names []string
	kind  argKind
	hint  string
	help  string
	set   func(o *options, vals []string) error
}

// argSpecs 的写法和含义照 Claude Code（dev-docs/reminders.md 第 12 条），glados 自有的几个排在后面。
var argSpecs = []argSpec{
	{[]string{"-p", "--print"}, boolArg, "", "print the answer and exit instead of starting the interactive UI", func(o *options, _ []string) error { o.run.Print = true; return nil }},
	{[]string{"--output-format"}, valueArg, "<format>", `with --print: "text" (default) or "json"`, func(o *options, v []string) error {
		if v[0] != "text" && v[0] != "json" {
			return fmt.Errorf("--output-format %q is not supported (want text or json)", v[0])
		}
		o.run.OutputFormat = v[0]
		return nil
	}},
	{[]string{"-c", "--continue"}, boolArg, "", "continue the most recent conversation in this directory", func(o *options, _ []string) error { o.run.Continue = true; return nil }},
	{[]string{"-r", "--resume"}, optionalArg, "[id]", "resume a conversation by session id, or pick one from a list", func(o *options, v []string) error {
		o.run.Resume, o.run.ResumeID = true, strings.Join(v, "")
		o.flags.ResumeSessionID = o.run.ResumeID // 恢复时按这个会话的 agent 标签装配；不带 id 的在 cli 里补
		return nil
	}},
	{[]string{"--fork-session"}, boolArg, "", "with --resume or --continue: continue in a new session, leaving the original as it was", func(o *options, _ []string) error { o.run.ForkSession = true; return nil }},
	{[]string{"--session-id"}, valueArg, "<id>", "use this id for the new session", func(o *options, v []string) error { o.flags.SessionID = v[0]; return nil }},
	{[]string{"--model"}, valueArg, "<model>", "model name; a [1m] suffix selects the 1M context window", func(o *options, v []string) error { o.flags.Model = v[0]; return nil }},
	{[]string{"--agent"}, valueArg, "<name>", "run the session as this agent: its prompt, tool limits and model", func(o *options, v []string) error { o.flags.Agent = v[0]; return nil }},
	{[]string{"--permission-mode"}, valueArg, "<mode>", "default, acceptEdits, plan, bypassPermissions or rules", func(o *options, v []string) error {
		o.flags.PermissionMode = v[0]
		if v[0] == "manual" {
			o.flags.PermissionMode = "default" // Claude Code 现在把 default 叫 manual，两个都认
		}
		return nil
	}},
	{[]string{"--dangerously-skip-permissions"}, boolArg, "", "same as --permission-mode bypassPermissions", func(o *options, _ []string) error { o.skipPermissions = true; return nil }},
	{[]string{"--allowedTools", "--allowed-tools"}, variadicArg, "<rules...>", `rules that run without asking, e.g. "Bash(git status) Edit"`, func(o *options, v []string) error {
		o.flags.AllowedTools = append(o.flags.AllowedTools, v...)
		return nil
	}},
	{[]string{"--disallowedTools", "--disallowed-tools"}, variadicArg, "<rules...>", `rules that are always refused, e.g. "Bash(git push *)"`, func(o *options, v []string) error {
		o.flags.DisallowedTools = append(o.flags.DisallowedTools, v...)
		return nil
	}},
	{[]string{"--add-dir"}, variadicArg, "<dirs...>", "more directories the file tools may use", func(o *options, v []string) error {
		o.flags.AddDirs = append(o.flags.AddDirs, v...)
		return nil
	}},
	{[]string{"--mcp-config"}, variadicArg, "<configs...>", "load MCP servers from JSON files or strings", func(o *options, v []string) error {
		o.flags.MCPConfigs = append(o.flags.MCPConfigs, v...)
		return nil
	}},
	{[]string{"--strict-mcp-config"}, boolArg, "", "only use the MCP servers from --mcp-config", func(o *options, _ []string) error { o.flags.StrictMCP = true; return nil }},
	{[]string{"--plugin-dir"}, variadicArg, "<paths...>", "load plugins from these directories for this session", func(o *options, v []string) error {
		o.flags.PluginDirs = append(o.flags.PluginDirs, v...)
		return nil
	}},
	{[]string{"--api"}, valueArg, "<api>", "anthropic.messages (default), openai.chat or openai.responses", func(o *options, v []string) error { o.flags.API = v[0]; return nil }},
	{[]string{"--base-url"}, valueArg, "<url>", "API base URL, e.g. a gateway", func(o *options, v []string) error { o.flags.BaseURL = v[0]; return nil }},
	{[]string{"--cwd"}, valueArg, "<dir>", "working directory (default: the current directory)", func(o *options, v []string) error { o.flags.Workdir = v[0]; return nil }},
	{[]string{"--config-dir"}, valueArg, "<dir>", "config directory (default: ~/.config/glados)", func(o *options, v []string) error { o.flags.ConfigDir = v[0]; return nil }},
	{[]string{"--enable-bash"}, boolArg, "", "let the model run shell commands (no sandbox yet)", func(o *options, _ []string) error { o.flags.EnableBash = true; return nil }},
	{[]string{"--claude-code-policy"}, boolArg, "", "also enforce Claude Code's managed settings and read its configuration (~/.claude, .claude/, CLAUDE.md); GLaDOS's own wins on conflicts", func(o *options, _ []string) error {
		o.flags.ClaudeCodePolicy = true
		return nil
	}},
	{[]string{"--stdio"}, boolArg, "", "with serve: speak the protocol on stdin / stdout", func(o *options, _ []string) error { o.stdio = true; return nil }},
	{[]string{"--protocol"}, valueArg, "<name>", `with serve: "glados" (default)`, func(o *options, v []string) error {
		if v[0] != "glados" {
			return fmt.Errorf("--protocol %q is not supported yet (want glados)", v[0])
		}
		return nil
	}},
	{[]string{"-v", "--version"}, boolArg, "", "print the version", func(o *options, _ []string) error { o.version = true; return nil }},
	{[]string{"-h", "--help"}, boolArg, "", "show this help", func(o *options, _ []string) error { o.help = true; return nil }},
}

// parseArgs 照 Claude Code（commander）的规矩解析：参数可以写在提示词前后，--x=v 和 --x v 都行，-- 之后都是提示词。
func parseArgs(args []string) (*options, error) {
	o := &options{}
	if len(args) > 0 && args[0] == "serve" {
		o.serve, args = true, args[1:]
	}
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(a) < 2 || a[0] != '-' {
			positional = append(positional, a)
			continue
		}
		name, inline, hasInline := strings.Cut(a, "=")
		spec := findSpec(name)
		if spec == nil {
			return nil, fmt.Errorf("unknown option %s", name)
		}
		var vals []string
		takesNext := func() bool { return i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") }
		switch {
		case spec.kind == boolArg && hasInline:
			return nil, fmt.Errorf("option %s takes no value", name)
		case hasInline:
			vals = []string{inline}
		case spec.kind == valueArg:
			if i+1 >= len(args) {
				return nil, fmt.Errorf("option %s needs a value", name)
			}
			i++
			vals = []string{args[i]}
		case spec.kind == optionalArg && takesNext():
			i++
			vals = []string{args[i]}
		case spec.kind == variadicArg:
			for takesNext() {
				i++
				vals = append(vals, args[i])
			}
			if len(vals) == 0 {
				return nil, fmt.Errorf("option %s needs a value", name)
			}
		}
		if err := spec.set(o, vals); err != nil {
			return nil, err
		}
	}
	if len(positional) > 1 {
		return nil, fmt.Errorf("too many arguments: %q; quote the prompt", positional)
	}
	if len(positional) == 1 {
		o.run.Prompt = positional[0]
	}
	if o.skipPermissions {
		o.flags.PermissionMode = "bypassPermissions"
	}
	if o.serve != o.stdio {
		return nil, errors.New("--stdio goes with serve: glados serve --stdio")
	}
	if o.serve && (o.run.Print || o.run.Prompt != "" || o.run.Continue || o.run.Resume) {
		return nil, errors.New("serve takes no prompt; the host opens the session with session/open")
	}
	if o.run.Continue && o.run.Resume {
		return nil, errors.New("use either --continue or --resume, not both")
	}
	if o.flags.SessionID != "" && (o.run.Continue || o.run.Resume) && !o.run.ForkSession {
		return nil, errors.New("--session-id can be used with --continue or --resume only together with --fork-session") // 照 Claude Code
	}
	return o, nil
}

func findSpec(name string) *argSpec {
	for i := range argSpecs {
		if slices.Contains(argSpecs[i].names, name) {
			return &argSpecs[i]
		}
	}
	return nil
}

func usage(w io.Writer) {
	fmt.Fprint(w, "Usage: glados [options] [prompt]\n\nStarts an interactive session by default; use -p to print the answer and exit.\n\nOptions:\n")
	for _, s := range argSpecs {
		left := strings.Join(s.names, ", ")
		if s.hint != "" {
			left += " " + s.hint
		}
		fmt.Fprintf(w, "  %-40s %s\n", left, s.help)
	}
	fmt.Fprint(w, "\nCommands:\n  serve --stdio                            run for a host over JSON-RPC on stdin / stdout\n  mcp list|get|add|add-json|remove|login|logout   manage MCP servers\n  plugin list|install|uninstall|update|enable|disable|marketplace   install plugins from marketplaces and manage them\n  agents list|create|remove                manage custom subagents\n  skills list|create|remove                manage skills\n  version                                  print the version\n")
}
