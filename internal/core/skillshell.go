package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-potatos/ext/skills"
	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
)

// skillShell 照 CC 处理 skill 正文里的 !`命令` 和 skill 的 allowed-tools（dev-docs/reminders.md 第 19 条）。
type skillShell struct {
	cfg     *config.Config
	perms   *permissions
	sources []skillDir
	env     []string // 和 Bash 一样的额外环境，比如插件的 bin/

	mu   sync.Mutex
	turn map[string]*turnAllow // 会话 id → 这一轮因 allowed-tools 加的放行规则
}

type turnAllow struct {
	regs  []*kernel.Registration
	rules []kernel.ApprovalRule
}

// 下面几句会原样回给模型或用户（前面是 potatOS 的「Loading skill X was denied: 」），改之前先跟用户讨论（dev-docs/reminders.md 第 1 条）。
const (
	shellDisabledText = "[shell command execution disabled by policy]" // CC 的原话
	shellNeedsBash    = "the shell command `%s` needs Bash, which is turned off"
	shellNotAllowed   = "the shell command `%s` is not allowed without approval; allow it in the permission settings or in the skill's allowed-tools"
	shellDenied       = "the shell command `%s` is denied by the permission rules"
	shellFailed       = "the shell command `%s` exited with status %d: %s"
)

// shellTimeout 和 Bash 工具的默认超时一样。
const shellTimeout = 2 * time.Minute

func newSkillShell(cfg *config.Config, perms *permissions, sources []skillDir, env []string) *skillShell {
	return &skillShell{cfg: cfg, perms: perms, sources: sources, env: env, turn: map[string]*turnAllow{}}
}

// options 是 allowed-tools 要的两个 hook：加载 skill 时加放行规则，这一轮结束撤掉。
func (k *skillShell) options() []kernel.Option {
	return []kernel.Option{
		kernel.WithHook(skills.Activate, "glados_skill_allowed_tools", k.activate),
		kernel.WithHook(kernel.TurnEnd, "glados_skill_allowed_tools", k.turnEnd),
	}
}

// activate 照 CC：allowed-tools 里的工具在加载 skill 的这一轮免审批，deny 照旧优先；托管策略只认托管规则时不加。
func (k *skillShell) activate(_ context.Context, in skills.ActivateInput) (skills.ActivateOutput, error) {
	var out skills.ActivateOutput
	sess := in.Session
	if len(in.AllowedTools) == 0 || sess == nil || k.perms.policy.ManagedRulesOnly {
		return out, nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	ta := k.turn[sess.Info().SessionID]
	if ta == nil {
		ta = &turnAllow{}
		k.turn[sess.Info().SessionID] = ta
	}
	for i, s := range in.AllowedTools {
		parsed, err := perm.ParseRule(fmt.Sprintf("sess:skill:%s:%d", in.Name, i), s, kernel.RuleAllow, k.perms.broker.Base)
		if err != nil {
			fmt.Fprintf(os.Stderr, "glados: skill %s: ignoring allowed-tools %q: %v\n", in.Name, s, err)
			continue
		}
		for _, r := range parsed {
			reg, err := sess.Registrar().ApprovalRule(r)
			if errors.Is(err, kernel.ErrDuplicate) {
				continue // 同一轮里又加载了一次
			}
			if err != nil {
				return out, err
			}
			ta.regs, ta.rules = append(ta.regs, reg), append(ta.rules, r)
		}
	}
	return out, nil
}

func (k *skillShell) turnEnd(_ context.Context, in kernel.TurnEndInput) (kernel.TurnEndOutput, error) {
	k.mu.Lock()
	ta := k.turn[in.SessionID]
	delete(k.turn, in.SessionID)
	k.mu.Unlock()
	if ta != nil {
		for _, r := range ta.regs {
			r.Remove()
		}
	}
	return kernel.TurnEndOutput{}, nil
}

func (k *skillShell) turnRules(sess *kernel.Session) []kernel.ApprovalRule {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []kernel.ApprovalRule
	for s := sess; s != nil; s = s.Parent() { // 子会话也认祖先这一轮的放行，和内核里会话规则的继承一样
		if ta := k.turn[s.Info().SessionID]; ta != nil {
			out = append(out, ta.rules...)
		}
	}
	return out
}

// shellPart 是正文里的一处 !`命令` 或 ```! 代码块，[start, end) 是要换掉的那段。
type shellPart struct {
	start, end int
	cmd        string
}

var (
	inlineShell = regexp.MustCompile("(?m)(?:^|[ \t])(!`([^`\n]+)`)")
	fencedShell = regexp.MustCompile("(?m)^```![ \t]*\n((?s:.*?))^```[ \t]*$")
)

// shellParts 照 CC：! 要在行首或空白后面，别的字符后面的不算；代码块里的不再按行内的找。
func shellParts(body string) []shellPart {
	var parts []shellPart
	for _, m := range fencedShell.FindAllStringSubmatchIndex(body, -1) {
		parts = append(parts, shellPart{m[0], m[1], strings.TrimSpace(body[m[2]:m[3]])})
	}
	for _, m := range inlineShell.FindAllStringSubmatchIndex(body, -1) {
		if !slices.ContainsFunc(parts, func(p shellPart) bool { return m[2] >= p.start && m[2] < p.end }) {
			parts = append(parts, shellPart{m[2], m[3], strings.TrimSpace(body[m[4]:m[5]])})
		}
	}
	slices.SortFunc(parts, func(a, b shellPart) int { return a.start - b.start })
	return parts
}

// rewrite 是 skills 的 Rewrite：按会话的权限规则不问人地跑命令，输出换进正文；有一条不放行或失败，整次加载失败。
func (k *skillShell) rewrite(ctx context.Context, in skills.RewriteInput) (string, error) {
	parts := shellParts(in.Body)
	if len(parts) == 0 {
		return in.Body, nil
	}
	disabled := k.perms.policy.DisableSkillShell || k.perms.layered.DisableSkillShell
	if !disabled && !k.cfg.EnableBash {
		return "", fmt.Errorf(shellNeedsBash, parts[0].cmd)
	}
	if disabled && k.scope(ctx, in.Name) == "policySettings" {
		disabled = false // 照 CC：策略只管用户、项目、插件、额外目录的 skill
	}
	root := in.Session
	for root != nil && root.Parent() != nil {
		root = root.Parent()
	}
	var b strings.Builder
	last := 0
	for _, p := range parts {
		b.WriteString(in.Body[last:p.start])
		last = p.end
		if disabled {
			b.WriteString(shellDisabledText)
			continue
		}
		input, _ := json.Marshal(map[string]string{"command": p.cmd})
		var rootID string
		if root != nil {
			rootID = root.Info().SessionID
		}
		switch k.perms.broker.Verdict(rootID, k.perms.rules, k.turnRules(in.Session), kernel.ToolCallView{Name: "Bash", Input: input}) {
		case kernel.RuleDeny:
			return "", fmt.Errorf(shellDenied, p.cmd)
		case kernel.RuleAsk:
			return "", fmt.Errorf(shellNotAllowed, p.cmd)
		}
		out, code := k.run(ctx, p.cmd)
		if code != 0 && (code != 1 || !searchCommand(p.cmd)) {
			return "", fmt.Errorf(shellFailed, p.cmd, code, tail(out, 500))
		}
		b.WriteString(out)
	}
	b.WriteString(in.Body[last:])
	return b.String(), nil
}

// run 在工作目录里用 bash 跑一条命令，输出连同 stderr 一起；起不来或超时的退出码记 -1。
func (k *skillShell) run(ctx context.Context, command string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, shellTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.Dir = k.cfg.Workdir
	cmd.Env = append(append(os.Environ(), "PWD="+k.cfg.Workdir), k.env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	text := strings.TrimRight(out.String(), "\n")
	var exit *exec.ExitError
	switch {
	case err == nil:
		return text, 0
	case errors.As(err, &exit) && ctx.Err() == nil:
		return text, exit.ExitCode()
	}
	return strings.TrimSpace(text + "\n" + err.Error()), -1
}

// searchCommand 照 CC：grep 这类搜索命令退出 1 只是没找到，不算失败。
func searchCommand(command string) bool {
	f := strings.Fields(command)
	return len(f) > 0 && slices.Contains([]string{"grep", "egrep", "fgrep", "rg", "ag", "ack"}, f[0])
}

func tail(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return "…" + string(r[len(r)-n:])
	}
	return s
}

// scope 是这个名字的 skill 来自哪一类目录，排前面的同名 skill 才是实际用的那个。
func (k *skillShell) scope(ctx context.Context, name string) string {
	for _, d := range k.sources {
		list, _ := d.src.List(ctx)
		if slices.ContainsFunc(list, func(fm skills.Frontmatter) bool { return fm.Name == name }) {
			return d.Scope
		}
	}
	return ""
}
