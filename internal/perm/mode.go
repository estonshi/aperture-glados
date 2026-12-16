package perm

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sync"

	"github.com/estonshi/aperture-potatos/kernel"
)

// Mode 只有这五种；auto 已定不做（dev-docs/reminders.md 第 7 条）。
type Mode string

const (
	Default     Mode = "default"
	AcceptEdits Mode = "acceptEdits"
	Plan        Mode = "plan"
	Bypass      Mode = "bypassPermissions"
	Rules       Mode = "rules"
)

func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case Default, AcceptEdits, Plan, Bypass, Rules:
		return m, nil
	}
	return "", fmt.Errorf("unknown permission mode %q (want default, acceptEdits, plan, bypassPermissions or rules)", s)
}

// 规则的 Tool 对的是内核里的工具名：模型看到的 Agent / Skill 在内核里叫 subagent / skill（dev-docs/06-permissions.md §6.1）。
var (
	readOnly = []string{"Read", "Glob", "Grep", "BashOutput"}
	// builtin 本身只读，或派生出的调用会在子会话、任务里再过一遍规则和审查者。
	builtin = []string{"TodoWrite", "subagent", "ask_parent", "search_history", "skill", "task_status", "task_send", "task_stop", "task_restart"}
	// planAsk 在 plan 模式下也能用，但会出网，照 default 询问。
	planAsk = []string{"WebFetch", "WebSearch"}
)

// 下面三段拒绝理由会原样回给模型，改之前先跟用户讨论（dev-docs/reminders.md 第 1、2 条）。
const (
	planReason    = "Plan mode is read-only. Present your plan with ExitPlanMode before making changes."
	notPlanReason = "ExitPlanMode is only for plan mode, which is not on."
)

func rmReason() string {
	const head = "Deleting files is blocked in this mode. Ask the user to delete them and show the command; move them to the trash only if the user asks you to"
	switch runtime.GOOS {
	case "darwin":
		return head + ": mv <path> ~/.Trash/"
	case "linux":
		return head + ": gio trash <path>"
	}
	return head + "."
}

// modeRules 生成一种模式的会话级规则；id 带模式名，切换时新旧两组可以短暂并存。roots 给 rules 模式判断「工作区外」。
func modeRules(m Mode, roots []string) []kernel.ApprovalRule {
	pre := "sess:mode:" + string(m) + ":"
	var rs []kernel.ApprovalRule
	add := func(action kernel.RuleAction, tools ...string) {
		for _, t := range tools {
			rs = append(rs, kernel.ApprovalRule{ID: pre + string(action) + ":" + t, Tool: t, Action: action})
		}
	}
	// AskUserQuestion 任何模式都要问到人，bypass 也不例外（§5.5）。
	add(kernel.RuleAsk, "AskUserQuestion")
	if m == Plan {
		add(kernel.RuleAsk, "ExitPlanMode")
	} else {
		rs = append(rs, kernel.ApprovalRule{ID: pre + "not-plan", Tool: "ExitPlanMode", Action: kernel.RuleDeny, Reason: notPlanReason})
	}
	if m == Bypass {
		return rs // 不注册别的规则：没有规则命中就是放行；注册 ask 却没有审查者会全被拒（§6.4.4）
	}
	// 写文件工具碰工作区外的路径不放行，落到最后的 ask 问过人再碰；读工作区外不审批。
	allowInside := func(tools ...string) {
		for _, t := range tools {
			rs = append(rs, kernel.ApprovalRule{ID: pre + "allow:" + t, Tool: t, Action: kernel.RuleAllow, Match: func(v kernel.ToolCallView) bool {
				p, ok := field(v, "file_path")
				return ok && inRoots(p, roots)
			}})
		}
	}
	add(kernel.RuleAllow, "Read", "Glob", "Grep", "BashOutput")
	add(kernel.RuleAllow, builtin...)
	switch m {
	case AcceptEdits:
		allowInside("Write", "Edit")
	case Plan:
		allowed := map[string]bool{"AskUserQuestion": true, "ExitPlanMode": true}
		for _, t := range append(append(append([]string{}, readOnly...), builtin...), planAsk...) {
			allowed[t] = true
		}
		rs = append(rs, kernel.ApprovalRule{ID: pre + "read-only", Tool: "*", Action: kernel.RuleDeny, Reason: planReason,
			Match: func(v kernel.ToolCallView) bool { return !allowed[v.Name] }}) // 只读 map，满足谓词纯、并发安全的要求
	case Rules:
		// 不危险的直接放行、危险的落到最后的 ask；直接删文件拦下，提示移到废纸篓（dev-docs/reminders.md 第 2 条）。
		rs = append(rs,
			kernel.ApprovalRule{ID: pre + "no-delete", Tool: "Bash", Action: kernel.RuleDeny, Reason: rmReason(), Match: func(v kernel.ToolCallView) bool {
				cmd, ok := field(v, "command")
				return ok && deletes(cmd)
			}},
			kernel.ApprovalRule{ID: pre + "safe", Tool: "*", Action: kernel.RuleAllow, Match: func(v kernel.ToolCallView) bool {
				if v.Name == "AskUserQuestion" {
					return false // 要的是人的回答，规则不能替人答
				}
				var in map[string]any
				_ = json.Unmarshal(v.Input, &in)
				return Danger(v.Name, in, roots) == ""
			}})
	}
	return append(rs, kernel.ApprovalRule{ID: pre + "ask-rest", Tool: "*", Action: kernel.RuleAsk})
}

// Modes 记着每个根会话当前的模式和注册句柄，模式能在会话中途切换（App 的 setPermissionMode）。
type Modes struct {
	DisableBypass bool                              // 托管策略的 disableBypassPermissionsMode（§6.7）
	Roots         []string                          // 工作目录和 --add-dir 的目录，rules 模式据此判断「写工作区外」
	OnChange      func(sessionID string, mode Mode) // 模式变了（包括批准计划后自动离开 plan），前端据此更新显示

	mu    sync.Mutex
	state map[string]*modeState
}

type modeState struct {
	mode, beforePlan Mode
	regs             []*kernel.Registration
}

func NewModes() *Modes { return &Modes{state: map[string]*modeState{}} }

// Set 先注册新模式的规则再撤掉旧的，中间任何时刻都至少有一组规则在。
func (m *Modes) Set(sess *kernel.Session, mode Mode) error {
	if mode == Bypass && m.DisableBypass {
		return fmt.Errorf("bypassPermissions is disabled by your organization's policy")
	}
	id := sess.Info().SessionID
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state[id]
	if st != nil && st.mode == mode {
		return nil
	}
	var regs []*kernel.Registration
	for _, r := range modeRules(mode, m.Roots) {
		reg, err := sess.Registrar().ApprovalRule(r)
		if err != nil {
			for _, done := range regs {
				done.Remove()
			}
			return fmt.Errorf("permission mode %s: %w", mode, err)
		}
		regs = append(regs, reg)
	}
	if st == nil {
		st = &modeState{}
		m.state[id] = st
	}
	for _, old := range st.regs {
		old.Remove()
	}
	if mode == Plan && st.mode != Plan {
		st.beforePlan = st.mode
	}
	st.mode, st.regs = mode, regs
	if m.OnChange != nil {
		m.OnChange(id, mode)
	}
	return nil
}

// Get 返回会话当前的模式；没设过就是空串。
func (m *Modes) Get(sessionID string) Mode {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st := m.state[sessionID]; st != nil {
		return st.mode
	}
	return ""
}

// LeavePlan 在用户批准计划后切回进入 plan 之前的模式；从 plan 开局的会话回到 default。
func (m *Modes) LeavePlan(sess *kernel.Session) error {
	m.mu.Lock()
	st := m.state[sess.Info().SessionID]
	m.mu.Unlock()
	if st == nil || st.mode != Plan {
		return nil
	}
	back := st.beforePlan
	if back == "" || back == Plan {
		back = Default
	}
	if back == Bypass && m.DisableBypass {
		back = Default
	}
	return m.Set(sess, back)
}

// Forget 在会话关闭时丢掉它的记录。
func (m *Modes) Forget(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.state, sessionID)
}
