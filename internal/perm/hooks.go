package perm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-potatos/ext/subagent"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/tools/compat"
)

// hookEvents 是能桥接的 Claude Code 事件，值表示这个事件认不认 matcher；不认的写了也忽略，和 Claude Code 一样。
var hookEvents = map[string]bool{
	"PreToolUse": true, "PostToolUse": true, "PostToolBatch": false, "UserPromptSubmit": false, "Stop": false,
	"SubagentStart": true, "SubagentStop": true, "PreCompact": true, "SessionStart": true, "SessionEnd": true, "Notification": true,
}

// 下面两句会原样回给模型，改之前先跟用户讨论（dev-docs/reminders.md 第 1 条）。
const (
	hookDenyReason = "A PreToolUse hook blocked this call."
	hookStopReason = "A Stop hook asked you to keep going."
)

// idleAfter 照 Claude Code：等用户输入满 60 秒才发 idle_prompt 通知。
const idleAfter = 60 * time.Second

type hookCmd struct {
	match   func(string) bool // nil 表示全匹配
	command string
	timeout time.Duration
}

// Hooks 把 Claude Code 格式的 hook 接到 potatOS 的 hook 点上（dev-docs/06-permissions.md §6.8）。
type Hooks struct {
	Env []string // 并在进程环境后面，比如 glados 实际用的 ANTHROPIC_BASE_URL，云枢 hook 靠它判断走没走网关

	broker *Broker // 工作目录、会话目录、权限模式都从它取，PreToolUse 回 allow 也由它放行
	events map[string][]hookCmd

	mu   sync.Mutex
	idle map[string]*time.Timer // 根会话 id → 等着发 idle_prompt 的计时器
}

// NewHooks 收集托管策略和用户 settings.json 里的 hook，托管的排前面；allowManagedHooksOnly 时只要托管的。
// 用户的文件读不懂只给警告，托管策略读不懂在 LoadPolicy 就拒绝启动了。
func NewHooks(p *Policy, settingsPath string, b *Broker) (*Hooks, []string) {
	h := &Hooks{broker: b, events: map[string][]hookCmd{}, idle: map[string]*time.Timer{}}
	var warnings []string
	add := func(src string, hooks map[string][]json.RawMessage) {
		for ev, groups := range hooks {
			if _, ok := hookEvents[ev]; !ok {
				warnings = append(warnings, fmt.Sprintf("%s: hook event %s is not supported", src, ev))
				continue
			}
			for _, raw := range groups {
				cmds, err := parseHookGroup(ev, raw)
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("%s: %s hook: %v", src, ev, err))
				}
				h.events[ev] = append(h.events[ev], cmds...)
			}
		}
	}
	add("managed settings", p.Hooks)
	if !p.ManagedHooksOnly && settingsPath != "" {
		raw, err := os.ReadFile(settingsPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			warnings = append(warnings, err.Error())
		case len(bytes.TrimSpace(raw)) > 0:
			s, err := parseSettings(settingsPath, raw)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: %v", settingsPath, err))
				break
			}
			add(settingsPath, s.Hooks)
		}
	}
	if len(h.events["Notification"]) > 0 {
		b.Notify = h.permissionPrompt
	}
	return h, warnings
}

func parseHookGroup(event string, raw json.RawMessage) ([]hookCmd, error) {
	var g struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Type    string  `json:"type"`
			Command string  `json:"command"`
			Timeout float64 `json:"timeout"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, err
	}
	var match func(string) bool
	if hookEvents[event] {
		m, err := hookMatcher(g.Matcher)
		if err != nil {
			return nil, fmt.Errorf("matcher %q: %w", g.Matcher, err)
		}
		match = m
	}
	var out []hookCmd
	var errs []error
	for _, c := range g.Hooks {
		if c.Type != "command" || c.Command == "" {
			errs = append(errs, fmt.Errorf("only command hooks are supported, skipping type %q", c.Type))
			continue
		}
		out = append(out, hookCmd{match: match, command: c.Command, timeout: hookTimeout(event, c.Timeout)})
	}
	return out, errors.Join(errs...)
}

// exactNames 照 Claude Code：只有这些字符的 matcher 是名字或名字列表，带别的字符才当正则，不锚定首尾。
var exactNames = regexp.MustCompile(`^[A-Za-z0-9_\-, |]+$`)

func hookMatcher(m string) (func(string) bool, error) {
	if m == "" || m == "*" {
		return nil, nil
	}
	if exactNames.MatchString(m) {
		var names []string
		for _, n := range strings.FieldsFunc(m, func(r rune) bool { return r == '|' || r == ',' }) {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
		return func(s string) bool { return slices.Contains(names, s) }, nil
	}
	re, err := regexp.Compile(m)
	if err != nil {
		return nil, err
	}
	return re.MatchString, nil
}

// hookTimeout 照 Claude Code 的默认值：command hook 600 秒，UserPromptSubmit 30 秒，SessionEnd 1.5 秒且最多给到 60 秒。
func hookTimeout(event string, seconds float64) time.Duration {
	d := time.Duration(seconds * float64(time.Second))
	switch {
	case event == "SessionEnd" && d > time.Minute:
		return time.Minute
	case d > 0:
		return d
	case event == "UserPromptSubmit":
		return 30 * time.Second
	case event == "SessionEnd":
		return 1500 * time.Millisecond
	}
	return 600 * time.Second
}

// Options 只给配了 hook 的事件挂内核 hook；排在其他 hook 前面（§6.7），内核的超时放宽到命令自己的超时之外。
func (h *Hooks) Options() []kernel.Option {
	notify := len(h.events["Notification"]) > 0
	var opts []kernel.Option
	add := func(cond bool, event string, opt func(kernel.HookOption) kernel.Option) {
		if cond || len(h.events[event]) > 0 {
			var budget time.Duration
			for _, c := range h.events[event] {
				budget = max(budget, c.timeout)
			}
			opts = append(opts, opt(kernel.Timeout(budget+5*time.Second)))
		}
	}
	const name = "claude_code_hooks"
	first := kernel.Priority(-1)
	add(false, "PreToolUse", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.PreToolUse, name, h.preToolUse, first, t)
	})
	add(false, "PostToolUse", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.PostToolUse, name, h.postToolUse, first, t)
	})
	add(false, "PostToolBatch", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.PostToolBatch, name, h.postToolBatch, first, t)
	})
	add(notify, "UserPromptSubmit", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.UserPromptSubmit, name, h.userPromptSubmit, first, t)
	})
	add(false, "Stop", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.Stop, name, h.stop, first, t)
	})
	add(false, "SubagentStart", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(subagent.Start, name, h.subagentStart, first, t)
	})
	add(false, "SubagentStop", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(subagent.Stop, name, h.subagentStop, first, t)
	})
	add(false, "PreCompact", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.PreCompact, name, h.preCompact, first, t)
	})
	add(false, "SessionStart", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.SessionStart, name, h.sessionStart, first, t)
	})
	add(notify, "SessionEnd", func(t kernel.HookOption) kernel.Option {
		return kernel.WithHook(kernel.SessionEnd, name, h.sessionEnd, first, t)
	})
	if notify {
		opts = append(opts, kernel.WithHook(kernel.TurnEnd, name, h.turnEnd))
	}
	return opts
}

func (h *Hooks) match(event string, keys ...string) []hookCmd {
	var out []hookCmd
	for _, c := range h.events[event] {
		if c.match == nil || slices.ContainsFunc(keys, c.match) {
			out = append(out, c)
		}
	}
	return out
}

// toolKeys 是 matcher 要比的工具名：内核名已换成 Claude Code 的，Task 是 Agent 的旧名（compat 的 aliases）。
func toolKeys(kernelName string) []string {
	name := compat.ModelName(kernelName)
	if name == "Agent" {
		return []string{name, "Task"}
	}
	return []string{name}
}

func rootSession(env kernel.HookEnv) string {
	if len(env.Path) > 0 {
		return env.Path[0].SessionID
	}
	return env.SessionID
}

// input 是每个事件都带的字段；子会话里触发的再带上子 agent 的 id 和类型，session_id 照 Claude Code 给根会话的。
func (h *Hooks) input(env kernel.HookEnv, event string) map[string]any {
	root := rootSession(env)
	in := map[string]any{
		"session_id":      root,
		"transcript_path": filepath.Join(h.broker.SessionsDir, root+".jsonl"), // potatOS 的会话文件，格式和 Claude Code 的不同（§6.8）
		"cwd":             h.broker.Base.Cwd,
		"hook_event_name": event,
	}
	if h.broker.Modes != nil {
		if m := h.broker.Modes.Get(root); m != "" {
			in["permission_mode"] = string(m)
		}
	}
	if n := len(env.Path); n > 0 {
		in["agent_id"], in["agent_type"] = env.Path[n-1].ID, env.Agent
	}
	return in
}

type hookOutput struct {
	Continue      *bool  `json:"continue"`
	StopReason    string `json:"stopReason"`
	SystemMessage string `json:"systemMessage"`
	Decision      string `json:"decision"`
	Reason        string `json:"reason"`
	Specific      struct {
		PermissionDecision       string          `json:"permissionDecision"`
		PermissionDecisionReason string          `json:"permissionDecisionReason"`
		UpdatedInput             json.RawMessage `json:"updatedInput"`
		AdditionalContext        string          `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

type hookResult struct {
	code           int // -1 表示没跑起来、超时或被取消，照 Claude Code 算不拦截的错误
	stdout, stderr string
	out            *hookOutput // stdout 是一个 JSON 对象时才有
}

// blocked 是退出码 2 或 decision: "block"，原因分别取 stderr 和 reason。
func (r hookResult) blocked() (bool, string) {
	switch {
	case r.code == 2:
		return true, r.stderr
	case r.out != nil && r.out.Decision == "block":
		return true, r.out.Reason
	}
	return false, ""
}

func (r hookResult) stopped() bool { return r.out != nil && r.out.Continue != nil && !*r.out.Continue }

// context 是要给模型的补充上下文；plain 为真的事件（UserPromptSubmit / SessionStart）纯文本 stdout 也算。
func (r hookResult) context(plain bool) string {
	switch {
	case r.out != nil:
		return clip(r.out.Specific.AdditionalContext, 10000)
	case plain && r.code == 0:
		return clip(r.stdout, 10000)
	}
	return ""
}

// common 处理每个事件都认的 continue / stopReason / systemMessage；内核不转发 HaltReason，原因改走 SystemMessage 给人看。
func (r hookResult) common(c *kernel.Common) {
	if r.out == nil {
		return
	}
	c.SystemMessage = joinText(c.SystemMessage, r.out.SystemMessage)
	if r.stopped() {
		c.Halt = true
		c.SystemMessage = joinText(c.SystemMessage, r.out.StopReason)
	}
}

// run 并行跑匹配到的命令，同一条命令只跑一次，结果按配置的顺序返回。
func (h *Hooks) run(ctx context.Context, event string, cmds []hookCmd, input map[string]any) []hookResult {
	var uniq []hookCmd
	for _, c := range cmds {
		if !slices.ContainsFunc(uniq, func(u hookCmd) bool { return u.command == c.command }) {
			uniq = append(uniq, c)
		}
	}
	stdin, _ := json.Marshal(input)
	results := make([]hookResult, len(uniq))
	var wg sync.WaitGroup
	for i, c := range uniq {
		wg.Go(func() { results[i] = h.exec(ctx, c, stdin) })
	}
	wg.Wait()
	for i, r := range results {
		if r.code != 0 {
			fmt.Fprintf(os.Stderr, "glados: %s hook %q exited %d: %s\n", event, clip(uniq[i].command, 80), r.code, r.stderr)
		}
	}
	return results
}

func (h *Hooks) exec(ctx context.Context, c hookCmd, stdin []byte) hookResult {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cwd := h.broker.Base.Cwd
	cmd := exec.CommandContext(ctx, "sh", "-c", c.command)
	cmd.Dir = cwd
	cmd.Env = append(append(os.Environ(), "CLAUDE_PROJECT_DIR="+cwd), h.Env...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second // sh 被杀后孙进程可能还拿着管道，不等它们
	err := cmd.Run()
	r := hookResult{stdout: strings.TrimSpace(stdout.String()), stderr: strings.TrimSpace(stderr.String())}
	var exit *exec.ExitError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		r.code, r.stderr = -1, joinText(r.stderr, ctx.Err().Error())
	case errors.As(err, &exit):
		r.code = exit.ExitCode()
	default:
		r.code, r.stderr = -1, joinText(r.stderr, err.Error())
	}
	if r.code == 0 && strings.HasPrefix(r.stdout, "{") {
		var o hookOutput
		if json.Unmarshal([]byte(r.stdout), &o) == nil {
			r.out = &o
		}
	}
	return r
}

var decisionRank = []kernel.Decision{kernel.NoDecision, kernel.Allow, kernel.Ask, kernel.Deny}

func (h *Hooks) preToolUse(ctx context.Context, in kernel.PreToolUseInput) (kernel.PreToolUseOutput, error) {
	var out kernel.PreToolUseOutput
	keys := toolKeys(in.Call.Name)
	cmds := h.match("PreToolUse", keys...)
	if len(cmds) == 0 {
		return out, nil
	}
	input := h.input(in.HookEnv, "PreToolUse")
	input["tool_name"], input["tool_input"], input["tool_use_id"] = keys[0], json.RawMessage(compat.ModelInput(in.Call.Name, in.Call.Input)), in.Call.ID
	for _, r := range h.run(ctx, "PreToolUse", cmds, input) {
		r.common(&out.Common)
		d, reason := kernel.NoDecision, ""
		if block, why := r.blocked(); block || r.stopped() {
			d, reason = kernel.Deny, why
		} else if r.out != nil {
			switch cmp.Or(r.out.Specific.PermissionDecision, r.out.Decision) {
			case "allow", "approve":
				d = kernel.Allow
			case "ask":
				d = kernel.Ask
			case "deny":
				d = kernel.Deny
			}
			reason = cmp.Or(r.out.Specific.PermissionDecisionReason, r.out.Reason)
			if len(r.out.Specific.UpdatedInput) > 0 {
				out.UpdatedInput = compat.KernelInput(keys[0], r.out.Specific.UpdatedInput)
			}
		}
		out.AdditionalContext = joinText(out.AdditionalContext, r.context(false))
		if slices.Index(decisionRank, d) > slices.Index(decisionRank, out.Decision) {
			out.Decision, out.Reason = d, reason
		}
	}
	switch out.Decision {
	case kernel.Deny:
		out.Reason = cmp.Or(out.Reason, hookDenyReason)
	case kernel.Allow:
		h.broker.hookAllow(in.HookEnv, in.Call.Name, in.Call.ID) // 内核里 hook 的 allow 盖不住规则的 ask，由 Broker 认这次调用（§6.8）
	}
	return out, nil
}

func (h *Hooks) postToolUse(ctx context.Context, in kernel.PostToolUseInput) (kernel.PostToolUseOutput, error) {
	var out kernel.PostToolUseOutput
	keys := toolKeys(in.Call.Name)
	cmds := h.match("PostToolUse", keys...)
	if len(cmds) == 0 {
		return out, nil
	}
	input := h.input(in.HookEnv, "PostToolUse")
	input["tool_name"], input["tool_input"], input["tool_use_id"] = keys[0], json.RawMessage(compat.ModelInput(in.Call.Name, in.Call.Input)), in.Call.ID
	input["tool_response"], input["duration_ms"] = message.Message{Content: in.Result.Content}.Text(), in.DurationMS
	for _, r := range h.run(ctx, "PostToolUse", cmds, input) {
		r.common(&out.Common)
		_, why := r.blocked() // 工具已经跑完拦不住了，原因照 Claude Code 给模型看
		out.AdditionalContext = joinText(out.AdditionalContext, joinText(why, r.context(false)))
	}
	return out, nil
}

func (h *Hooks) postToolBatch(ctx context.Context, in kernel.PostToolBatchInput) (kernel.PostToolBatchOutput, error) {
	var out kernel.PostToolBatchOutput
	calls := make([]map[string]any, len(in.Calls))
	for i, c := range in.Calls {
		calls[i] = map[string]any{"tool_name": toolKeys(c.Name)[0], "tool_input": json.RawMessage(compat.ModelInput(c.Name, c.Input)), "tool_use_id": c.ID}
		if i < len(in.Results) {
			calls[i]["tool_response"] = message.Message{Content: in.Results[i].Content}.Text()
		}
	}
	input := h.input(in.HookEnv, "PostToolBatch")
	input["tool_calls"] = calls
	for _, r := range h.run(ctx, "PostToolBatch", h.match("PostToolBatch"), input) {
		r.common(&out.Common)
		if block, why := r.blocked(); block {
			out.StopTurn = true // 照 Claude Code：不再把结果交回模型，这一轮到此为止
			out.SystemMessage = joinText(out.SystemMessage, why)
		}
	}
	return out, nil
}

func (h *Hooks) userPromptSubmit(ctx context.Context, in kernel.UserPromptSubmitInput) (kernel.UserPromptSubmitOutput, error) {
	var out kernel.UserPromptSubmitOutput
	if len(in.Path) > 0 || len(in.Inputs) == 0 {
		return out, nil
	}
	h.stopIdle(in.SessionID)
	if k := in.Inputs[0].Origin.Kind; k != message.OriginHuman && k != message.OriginCommand {
		return out, nil // 只有人输入的才算 Claude Code 的 prompt，任务通知、提醒不算
	}
	cmds := h.match("UserPromptSubmit")
	if len(cmds) == 0 {
		return out, nil
	}
	for _, p := range in.Inputs {
		input := h.input(in.HookEnv, "UserPromptSubmit")
		input["prompt"] = p.Text
		for _, r := range h.run(ctx, "UserPromptSubmit", cmds, input) {
			r.common(&out.Common)
			if block, why := r.blocked(); block || r.stopped() {
				if !slices.Contains(out.BlockIDs, p.ID) {
					out.BlockIDs = append(out.BlockIDs, p.ID)
				}
				out.Reason = cmp.Or(out.Reason, why) // 照 Claude Code 只给人看，不进上下文
				continue
			}
			out.AdditionalContext = joinText(out.AdditionalContext, r.context(true))
		}
	}
	return out, nil
}

// stopReasons 是 Stop / SubagentStop 要接着做的理由：退出码 2、decision: "block"、additionalContext 都算，continue: false 压过它们。
// 理由前照 Claude Code 加「<事件> hook feedback:」，光秃秃一条提醒 GPT 实测不当指令（dev-docs/reminders.md 第 9 条）。
func stopReasons(event string, results []hookResult, c *kernel.Common) (bool, string) {
	more, reason := false, ""
	for _, r := range results {
		r.common(c)
		if block, why := r.blocked(); block {
			more, reason = true, joinText(reason, cmp.Or(why, hookStopReason))
		}
		if ctx := r.context(false); ctx != "" {
			more, reason = true, joinText(reason, ctx)
		}
	}
	if !more || c.Halt {
		return false, ""
	}
	return true, event + " hook feedback:\n" + reason
}

func (h *Hooks) stop(ctx context.Context, in kernel.StopInput) (kernel.StopOutput, error) {
	var out kernel.StopOutput
	if len(in.Path) > 0 {
		return out, nil // 子 agent 收尾走 SubagentStop
	}
	input := h.input(in.HookEnv, "Stop")
	input["stop_hook_active"], input["last_assistant_message"] = in.StopHookActive, in.LastAssistantText
	out.Continue, out.Reason = stopReasons("Stop", h.run(ctx, "Stop", h.match("Stop"), input), &out.Common)
	return out, nil
}

func (h *Hooks) subagentStart(ctx context.Context, in subagent.StartInput) (subagent.StartOutput, error) {
	var out subagent.StartOutput
	cmds := h.match("SubagentStart", in.AgentType)
	if len(cmds) == 0 {
		return out, nil
	}
	input := h.input(in.HookEnv, "SubagentStart")
	input["agent_id"], input["agent_type"] = in.TaskID, in.AgentType
	for _, r := range h.run(ctx, "SubagentStart", cmds, input) {
		out.AdditionalContext = joinText(out.AdditionalContext, r.context(false)) // 退出码 2 照 Claude Code 不拦
	}
	return out, nil
}

func (h *Hooks) subagentStop(ctx context.Context, in subagent.StopInput) (subagent.StopOutput, error) {
	var out subagent.StopOutput
	cmds := h.match("SubagentStop", in.AgentType)
	if len(cmds) == 0 {
		return out, nil
	}
	input := h.input(in.HookEnv, "SubagentStop")
	input["agent_id"], input["agent_type"] = in.TaskID, in.AgentType
	input["stop_hook_active"], input["last_assistant_message"] = in.Continuations > 0, in.LastAssistantText
	var c kernel.Common
	out.Continue, out.Reason = stopReasons("SubagentStop", h.run(ctx, "SubagentStop", cmds, input), &c)
	return out, nil
}

func (h *Hooks) preCompact(ctx context.Context, in kernel.PreCompactInput) (kernel.PreCompactOutput, error) {
	var out kernel.PreCompactOutput
	trigger, custom := "auto", ""
	if in.Trigger == "manual" {
		trigger, custom = "manual", in.Instructions
	}
	cmds := h.match("PreCompact", trigger)
	if len(cmds) == 0 {
		return out, nil
	}
	input := h.input(in.HookEnv, "PreCompact")
	input["trigger"], input["custom_instructions"] = trigger, custom
	for _, r := range h.run(ctx, "PreCompact", cmds, input) {
		r.common(&out.Common)
		if block, why := r.blocked(); block {
			out.Block, out.Reason = true, cmp.Or(out.Reason, why)
		}
	}
	return out, nil
}

// sessionSources 把内核的 source 换成 Claude Code 的；rewind 在 Claude Code 里不算新会话，不触发。
var sessionSources = map[string]string{"new": "startup", "resume": "resume", "clear": "clear", "compact": "compact", "fork": "fork"}

func (h *Hooks) sessionStart(ctx context.Context, in kernel.SessionStartInput) (kernel.SessionStartOutput, error) {
	var out kernel.SessionStartOutput
	source, ok := sessionSources[in.Source]
	if len(in.Path) > 0 || !ok {
		return out, nil
	}
	cmds := h.match("SessionStart", source)
	if len(cmds) == 0 {
		return out, nil
	}
	input := h.input(in.HookEnv, "SessionStart")
	input["source"], input["model"] = source, in.Model.Model
	for _, r := range h.run(ctx, "SessionStart", cmds, input) {
		out.AdditionalContext = joinText(out.AdditionalContext, r.context(true))
	}
	return out, nil
}

func (h *Hooks) sessionEnd(ctx context.Context, in kernel.SessionEndInput) (kernel.SessionEndOutput, error) {
	if len(in.Path) > 0 {
		return kernel.SessionEndOutput{}, nil
	}
	h.stopIdle(in.SessionID)
	if cmds := h.match("SessionEnd", "other"); len(cmds) > 0 {
		input := h.input(in.HookEnv, "SessionEnd")
		input["reason"] = "other" // 内核关会话不分 Claude Code 的 clear / logout 这些原因
		h.run(ctx, "SessionEnd", cmds, input)
	}
	return kernel.SessionEndOutput{}, nil
}

// turnEnd 在根会话一轮结束后开始计时，60 秒内没有新输入就发 idle_prompt；没有前端问人（-p）就不算在等人。
func (h *Hooks) turnEnd(ctx context.Context, in kernel.TurnEndInput) (kernel.TurnEndOutput, error) {
	if len(in.Path) > 0 || h.broker.Ask == nil {
		return kernel.TurnEndOutput{}, nil
	}
	env := in.HookEnv
	h.mu.Lock()
	if t := h.idle[env.SessionID]; t != nil {
		t.Stop()
	}
	h.idle[env.SessionID] = time.AfterFunc(idleAfter, func() {
		h.notify(env, "idle_prompt", "GLaDOS is waiting for your input", "Waiting for input")
	})
	h.mu.Unlock()
	return kernel.TurnEndOutput{}, nil
}

func (h *Hooks) stopIdle(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t := h.idle[sessionID]; t != nil {
		t.Stop()
		delete(h.idle, sessionID)
	}
}

// permissionPrompt 挂在 Broker.Notify 上，问人之前通知 hook。
func (h *Hooks) permissionPrompt(env kernel.HookEnv, tool string) {
	h.notify(env, "permission_prompt", "GLaDOS needs your permission to use "+compat.ModelName(tool), "Permission needed")
}

// notify 合成 Claude Code 的 Notification 事件（potatOS 没有这个点）；只为副作用，不等它跑完。
func (h *Hooks) notify(env kernel.HookEnv, kind, msg, title string) {
	cmds := h.match("Notification", kind)
	if len(cmds) == 0 {
		return
	}
	input := h.input(env, "Notification")
	input["notification_type"], input["message"], input["title"] = kind, msg, title
	go h.run(context.Background(), "Notification", cmds, input)
}

func joinText(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n\n" + b
}
