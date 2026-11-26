package perm

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/tools/compat"
)

// Option 对齐 App 的 PermissionOption，名字也照 App 现在给 GLaDOS 的（native/kernel.ts 的 PERMISSION_OPTIONS）。
type Option struct {
	ID   string `json:"optionId"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Question 是要问人的一次审批，工具名和参数已经换成 Claude Code 的形状。
type Question struct {
	ApprovalID  string
	SessionID   string
	CallID      string
	Tool        string
	Input       json.RawMessage
	Options     []Option
	Suggestions []string // Claude Code 规则串，「本会话」和「以后都允许」都按它放行
	Reason      string   // rules 模式下为什么要问：危险判断给的原因，审批卡上给人看
}

// Answer 是人的回答；Option 为空表示取消。
type Answer struct {
	Option       string
	Answers      map[string]string // AskUserQuestion 的回答：问题原文 → 选中项
	UpdatedInput json.RawMessage   // Claude Code 形状
	Message      string
}

const defaultTimeout = 5 * time.Minute

// CanceledReason 是用户取消审批时 Broker 给的理由；协议层靠它把这一轮认成「已取消」，不报「被 hook 拦下」。
const CanceledReason = "The user canceled."

// Broker 是挂给内核的审批者：超时、ctx、panic 防护、「始终允许」都在这里，问人交给 Ask（dev-docs/06-permissions.md §6.3–6.5）。
type Broker struct {
	Ask         func(ctx context.Context, q Question) (Answer, error)
	Timeout     time.Duration // 0 用 5 分钟，负数一直等
	Modes       *Modes
	Base        Base
	SessionsDir string                                 // 「始终允许」的规则串存在 <sessions_dir>/<id>.allow.json
	ManagedOnly bool                                   // 托管策略 allowManagedPermissionRulesOnly：不再记「始终允许」
	OnForever   func(sessionID string, rules []string) // 「以后都允许」：App 把规则串存进自己的 allowRules
	Notify      func(env kernel.HookEnv, tool string)  // 问人之前通知 Claude Code 的 Notification hook，由 NewHooks 接上

	mu          sync.Mutex
	sessions    map[string]*kernel.Session
	allow       []kernel.ApprovalRule // 和运行期 allow 规则同一批，兜住 hook 发起的 ask（§6.4.3）
	hookAllowed map[string]string     // PreToolUse hook 回了 allow 的调用：会话 id/call id → 根会话（§6.8）
}

// Track 让 Broker 能在根会话上加运行期规则，并装回这个会话以前记下的「始终允许」。
func (b *Broker) Track(sess *kernel.Session) error {
	id := sess.Info().SessionID
	b.mu.Lock()
	if b.sessions == nil {
		b.sessions = map[string]*kernel.Session{}
	}
	b.sessions[id] = sess
	b.mu.Unlock()
	if b.ManagedOnly {
		return nil
	}
	saved, err := loadAllow(b.SessionsDir, id)
	if err != nil {
		return err
	}
	return b.addAllow(sess, saved)
}

// Forget 在会话关闭时调用。
func (b *Broker) Forget(sessionID string) {
	b.mu.Lock()
	delete(b.sessions, sessionID)
	maps.DeleteFunc(b.hookAllowed, func(_, root string) bool { return root == sessionID })
	b.mu.Unlock()
}

// hookAllow 记下 PreToolUse hook 放行的调用；要人回答的两个工具不算，hook 替不了人。
func (b *Broker) hookAllow(env kernel.HookEnv, tool, callID string) {
	if tool == "AskUserQuestion" || tool == "ExitPlanMode" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.hookAllowed == nil {
		b.hookAllowed = map[string]string{}
	}
	b.hookAllowed[env.SessionID+"/"+callID] = rootSession(env)
}

// takeHookAllow 用掉一次 hook 的放行；托管或用户写明的 ask 规则照样问人，hook 只免掉权限模式带来的那一问。
func (b *Broker) takeHookAllow(req kernel.ApprovalRequest) bool {
	key := req.SessionID + "/" + req.Call.CallID
	b.mu.Lock()
	_, ok := b.hookAllowed[key]
	delete(b.hookAllowed, key)
	b.mu.Unlock()
	return ok && !askRuled(req)
}

// Approve 是 kernel.WithApprover 的实现：Ask、超时、ctx 谁先到听谁的，ctx 一取消立刻拒绝，内核只给 1 秒宽限（§6.5）。
func (b *Broker) Approve(ctx context.Context, req kernel.ApprovalRequest) (dec kernel.ApprovalDecision, err error) {
	defer func() {
		if r := recover(); r != nil {
			dec, err = deny("The approval failed."), nil
		}
	}()
	if b.takeHookAllow(req) || !askRuled(req) && b.allowed(req.Call) {
		return kernel.ApprovalDecision{Verdict: kernel.VerdictApprove}, nil
	}
	if req.Session != nil && req.Session.Info().SideChat != "" {
		// 旁路只有只读工具、没人可问：模式带来的那一问直接放行，配置写明的 ask 和 hook 要问人的照 App 那边的 dontAsk 拒掉（2026-11-01 定）
		if len(req.HookReasons) > 0 || askRuled(req) {
			return deny("This is a side chat, where calls that need approval are not allowed. Use another way, or tell the user to ask in the main session."), nil
		}
		return kernel.ApprovalDecision{Verdict: kernel.VerdictApprove}, nil
	}
	if b.Ask == nil {
		return deny("No one is available to approve this call."), nil
	}
	if b.Notify != nil {
		b.Notify(req.HookEnv, req.Call.Name)
	}
	q := b.question(req)
	timeout := b.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	actx, cancel := context.WithCancel(ctx)
	if timeout > 0 {
		actx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	type result struct {
		a   Answer
		err error
	}
	got := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				got <- result{err: errors.New("the asker panicked")} // 前端出错按拒绝处理，不能把整个进程带崩
			}
		}()
		a, err := b.Ask(actx, q)
		got <- result{a, err}
	}()
	var a Answer
	select {
	case <-ctx.Done():
		return deny("Interrupted while waiting for approval."), nil
	case <-actx.Done():
		return deny("No one answered the approval request in time."), nil
	case r := <-got:
		if r.err != nil {
			return deny("The approval request failed."), nil
		}
		a = r.a
	}
	return b.decide(req, q, a), nil
}

func (b *Broker) decide(req kernel.ApprovalRequest, q Question, a Answer) kernel.ApprovalDecision {
	switch a.Option {
	case "":
		return kernel.ApprovalDecision{Verdict: kernel.VerdictDenyAndStop, Reason: CanceledReason}
	case "reject_once":
		if a.Message != "" {
			return deny(a.Message)
		}
		return deny("The user denied this call.")
	}
	d := kernel.ApprovalDecision{Verdict: kernel.VerdictApprove}
	if len(a.UpdatedInput) > 0 {
		d.UpdatedInput = compat.KernelInput(q.Tool, a.UpdatedInput)
	}
	if len(a.Answers) > 0 {
		base := d.UpdatedInput // 宿主修正过参数时，回答要合进修正后的参数，合进原始参数会把修正盖掉（AskUserQuestion 的 questions 常是坏的）
		if len(base) == 0 {
			base = req.Call.Input
		}
		d.UpdatedInput = withAnswers(base, a.Answers)
	}
	if (a.Option == "allow_always" || a.Option == "allow_forever") && len(q.Suggestions) > 0 && !b.ManagedOnly {
		root := rootID(req)
		if sess := b.session(root); sess != nil {
			if err := b.addAllow(sess, q.Suggestions); err == nil {
				_ = appendAllow(b.SessionsDir, root, q.Suggestions)
			}
		}
		if a.Option == "allow_forever" && b.OnForever != nil {
			b.OnForever(root, q.Suggestions)
		}
	}
	if req.Call.Name == "ExitPlanMode" && b.Modes != nil {
		if sess := b.session(rootID(req)); sess != nil {
			_ = b.Modes.LeavePlan(sess) // 批准计划就是同意离开 plan（§5.5）
		}
	}
	return d
}

// addAllow 把规则串加成根会话的运行期 allow 规则；子会话实时继承，同一条再加一次按已允许处理（§6.4）。
func (b *Broker) addAllow(sess *kernel.Session, rules []string) error {
	for _, s := range rules {
		parsed, err := ParseRule("sess:always:"+s, s, kernel.RuleAllow, b.Base)
		if err != nil {
			continue
		}
		for _, r := range parsed {
			if _, err := sess.Registrar().ApprovalRule(r); err != nil && !errors.Is(err, kernel.ErrDuplicate) {
				return err
			}
			b.mu.Lock()
			b.allow = append(b.allow, r)
			b.mu.Unlock()
		}
	}
	return nil
}

// Verdict 照内核的判法算一次调用不问人会怎样：deny 先、再 allow、再 ask，都没命中是放行，agent 级的 ask 照 CC 先于 allow；给不能问人的地方用，比如 skill 正文里的 !`命令`。
// agent 是 agent 级规则，extra 是会话里另加的；模式规则和「始终允许」按根会话取。
func (b *Broker) Verdict(rootID string, agent, extra []kernel.ApprovalRule, call kernel.ToolCallView) kernel.RuleAction {
	rules := slices.Concat(agent, extra)
	if b.Modes != nil {
		rules = append(rules, modeRules(b.Modes.Get(rootID), b.Modes.Roots)...)
	}
	b.mu.Lock()
	rules = append(rules, b.allow...)
	b.mu.Unlock()
	var allow, ask bool
	for _, r := range rules {
		if !toolMatches(r.Tool, call.Name) || !safeMatch(r, call) {
			continue
		}
		switch r.Action {
		case kernel.RuleDeny:
			return kernel.RuleDeny
		case kernel.RuleAllow:
			allow = true
		case kernel.RuleAsk:
			ask = true
		}
	}
	if ask && (!allow || askHit(agent, call)) {
		return kernel.RuleAsk
	}
	return kernel.RuleAllow
}

// safeMatch 照内核：谓词 panic 时 deny、ask 算命中，allow 不算，出错只会更严。
func safeMatch(r kernel.ApprovalRule, call kernel.ToolCallView) (ok bool) {
	if r.Match == nil {
		return true
	}
	defer func() {
		if recover() != nil {
			ok = r.Action != kernel.RuleAllow
		}
	}()
	return r.Match(call)
}

func (b *Broker) allowed(call kernel.ToolCallView) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.allow {
		if toolMatches(r.Tool, call.Name) && (r.Match == nil || r.Match(call)) {
			return true
		}
	}
	return false
}

func (b *Broker) session(id string) *kernel.Session {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessions[id]
}

func (b *Broker) question(req kernel.ApprovalRequest) Question {
	q := Question{
		ApprovalID: req.ApprovalID, SessionID: req.SessionID, CallID: req.Call.CallID,
		Tool: compat.ModelName(req.Call.Name), Input: compat.ModelInput(req.Call.Name, req.Call.Input),
	}
	once := Option{"allow_once", "允许一次", "allow_once"}
	reject := Option{"reject_once", "拒绝", "reject_once"}
	if req.Call.Name == "AskUserQuestion" || req.Call.Name == "ExitPlanMode" {
		q.Options = []Option{once, reject} // 要的是人的回答或同意，不能「总是允许」
		return q
	}
	q.Suggestions = suggest(req.Call, b.Base.Cwd)
	if b.Modes != nil && b.Modes.Get(rootID(req)) == Rules {
		var in map[string]any
		_ = json.Unmarshal(req.Call.Input, &in)
		q.Reason = Danger(req.Call.Name, in, b.Modes.Roots)
	}
	q.Options = []Option{once, {"allow_always", "本会话内总是允许", "allow_always"}}
	if len(q.Suggestions) > 0 {
		q.Options = append(q.Options, Option{"allow_forever", "以后都允许 " + clip(strings.Join(q.Suggestions, "、"), 48), "allow_always"})
	}
	q.Options = append(q.Options, reject)
	return q
}

// suggest 按工具生成建议规则（§6.4）：Bash 每个子命令取前两个词，写文件给所在目录，WebFetch 给域名，其他给工具名。
func suggest(call kernel.ToolCallView, cwd string) []string {
	model := compat.ModelName(call.Name)
	switch call.Name {
	case "Bash":
		cmd, ok := field(call, "command")
		p := splitCommand(cmd)
		if !ok || !p.ok {
			return nil
		}
		var out []string
		seen := map[string]bool{}
		for _, s := range p.simple {
			words := strings.Fields(s)
			if len(words) > 2 {
				words = words[:2]
			}
			r := "Bash(" + escapeRule(strings.Join(words, " ")) + ":*)"
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
		return out
	case "Write", "Edit":
		p, ok := field(call, "file_path")
		if !ok {
			return nil
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		dir := filepath.Dir(filepath.Clean(p))
		if rel, err := filepath.Rel(cwd, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			if rel == "." {
				return []string{"Edit(./**)"}
			}
			return []string{"Edit(" + escapeRule(rel) + "/**)"}
		}
		return []string{"Edit(/" + escapeRule(dir) + "/**)"} // 工作目录外用 // 开头的绝对路径
	case "WebFetch":
		raw, ok := field(call, "url")
		u, err := url.Parse(raw)
		if !ok || err != nil || u.Hostname() == "" {
			return nil
		}
		return []string{"WebFetch(domain:" + u.Hostname() + ")"}
	}
	return []string{model}
}

func escapeRule(s string) string {
	return strings.NewReplacer(`\`, `\\`, "(", `\(`, ")", `\)`).Replace(s)
}

func withAnswers(input json.RawMessage, answers map[string]string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(input, &m) != nil {
		m = map[string]json.RawMessage{}
	}
	m["answers"], _ = json.Marshal(answers)
	out, _ := json.Marshal(m)
	return out
}

// rootID 取根会话：子会话发起的请求带 Path，首跳挂在根会话上。
func rootID(req kernel.ApprovalRequest) string {
	if len(req.Path) > 0 {
		return req.Path[0].SessionID
	}
	return req.SessionID
}

func toolMatches(pattern, name string) bool {
	if pattern == "*" || pattern == name {
		return true
	}
	if p, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(name, p)
	}
	return false
}

func deny(reason string) kernel.ApprovalDecision {
	return kernel.ApprovalDecision{Verdict: kernel.VerdictDeny, Reason: reason}
}

func clip(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

// allowPath 是「始终允许」的落盘位置：运行期规则不进会话文件，--resume 只能靠它（§6.4 第 1 点）。
func allowPath(dir, sessionID string) string {
	return filepath.Join(dir, unsafeName(sessionID)+".allow.json")
}

func unsafeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == 0 {
			return '_'
		}
		return r
	}, s)
}

var fileMu sync.Mutex

func loadAllow(dir, sessionID string) ([]string, error) {
	if dir == "" {
		return nil, nil
	}
	fileMu.Lock()
	defer fileMu.Unlock()
	return readAllow(allowPath(dir, sessionID))
}

// CopyAllow 让 fork 出来的会话带上原会话记下的「始终允许」。
func CopyAllow(dir, from, to string) error {
	rules, err := loadAllow(dir, from)
	if err != nil || len(rules) == 0 {
		return err
	}
	return appendAllow(dir, to, rules)
}

func appendAllow(dir, sessionID string, rules []string) error {
	if dir == "" {
		return nil
	}
	fileMu.Lock()
	defer fileMu.Unlock()
	path := allowPath(dir, sessionID)
	have, err := readAllow(path)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, r := range have {
		seen[r] = true
	}
	for _, r := range rules {
		if !seen[r] {
			have, seen[r] = append(have, r), true
		}
	}
	return writeJSON(path, have)
}
