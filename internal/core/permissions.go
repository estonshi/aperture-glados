package core

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
	"github.com/estonshi/aperture-glados/internal/tools/fs"
)

// Agent 包着 *kernel.Agent，建会话时顺带装上权限模式和「始终允许」；漏了这一步会话就没有规则，等于全放行。
type Agent struct {
	*kernel.Agent
	cfg *config.Config
	*permissions
	ws      *fs.Workspace     // 恢复会话时要从历史里补回读过的文件
	prov    provider.Provider // 换模型、旁路提问换档时沿用
	noOff   sync.Map          // 关不掉思考的模型名，标题和预测对它们要 low
	skills  []skillDir        // 会话信息面板列 skill 用
	mcp     *mcpState
	plugins []PluginInfo
	agents  []AgentInfo

	// 指定了主 agent 时（dev-docs/17-main-agent.md）：Agent 换成 Derive 出来的那个，parent 是关闭时要一起关的父 agent。
	parent      *kernel.Agent
	agentName   string // 主 agent 的名字；空是默认的 GLaDOS
	modelName   string // 实际用的模型和思考强度：CLI 标题、serve 的会话信息按它显示
	modelEffort string
}

// MainAgent 是这个会话用的主 agent 名字，空是默认的。
func (a *Agent) MainAgent() string { return a.agentName }

// ModelName 是主 agent 实际用的模型名。
func (a *Agent) ModelName() string { return a.modelName }

// ModelEffort 是主 agent 实际用的思考强度。
func (a *Agent) ModelEffort() string { return a.modelEffort }

type permissions struct {
	broker  *perm.Broker
	modes   *perm.Modes
	mode    perm.Mode
	policy  *perm.Policy
	layered *perm.Layered         // MCP 要它的白名单、黑名单和项目放行
	rules   []kernel.ApprovalRule // agent 级规则：托管的、用户的
}

// newPermissions 把配置里的模式和规则串变成 Broker、模式管理和 agent 级规则（dev-docs/06-permissions.md §6.1、§6.3）；pluginHooks 排在各份 settings 的 hook 后面。
func newPermissions(cfg *config.Config, pluginHooks []perm.HookSource) (*permissions, []kernel.Option, error) {
	// 托管设置读不懂就不启动，不能当没有策略继续跑；它压过 App 和用户的配置（§6.7）。
	policy, err := perm.LoadPolicy(cfg.PolicyPaths)
	if err != nil {
		return nil, nil, err
	}
	layered, warnings := perm.LoadSettings(settingsFiles(cfg), cfg.Workdir, cfg.Home)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "glados: settings: %v\n", w)
	}
	for _, f := range layered.Untrusted {
		fmt.Fprintf(os.Stderr, "glados: this workspace has not been trusted, so the allow rules and additional directories in %s are ignored\n", f)
	}
	// 托管的 env 最后设，压过各份 settings 的；代理被清空也要照做，Go 的 http 首次用代理时才读环境。
	for _, env := range []map[string]string{layered.Env, policy.Env} {
		for k, v := range env {
			if err := os.Setenv(k, v); err != nil {
				return nil, nil, err
			}
		}
	}
	for _, d := range layered.Dirs {
		if !slices.Contains(cfg.ExtraDirs, d) {
			cfg.ExtraDirs = append(cfg.ExtraDirs, d) // settings 的 additionalDirectories 和 --add-dir 一样，工作区、Bash、skills 都要看到
		}
	}
	images := layered.Images // images：公司策略整条压过各份 settings 的；都没配就是不限制
	if policy.Images.Enabled() {
		images = policy.Images
	}
	if err := images.Validate(); err != nil {
		return nil, nil, fmt.Errorf("settings: %w", err)
	}
	cfg.Images = images
	mode, err := perm.ParseMode(cmp.Or(cfg.PermissionMode, policy.DefaultMode, layered.DefaultMode, string(perm.Default)))
	if err != nil {
		return nil, nil, err
	}
	if mode == perm.Bypass && policy.DisableBypass {
		return nil, nil, fmt.Errorf("bypassPermissions is disabled by your organization's policy")
	}
	base := perm.Base{Cwd: cfg.Workdir, Home: cfg.Home, SettingsDir: cfg.Workdir} // CLI 和运行期规则里的 / 路径照 CC 相对 cwd
	modes := perm.NewModes()
	modes.Roots = append([]string{cfg.Workdir}, cfg.ExtraDirs...)
	modes.DisableBypass = policy.DisableBypass
	broker := &perm.Broker{Modes: modes, Base: base, SessionsDir: cfg.SessionsDir(), ManagedOnly: policy.ManagedRulesOnly, Timeout: approvalTimeout()}

	rules, warnings := policy.ApprovalRules(base)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "glados: managed rule: %v\n", w)
	}
	type ruleList struct {
		source string
		action kernel.RuleAction
		rules  []string
		dir    string
	}
	lists := []ruleList{{"user", kernel.RuleDeny, cfg.DenyRules, ""}}
	if !policy.ManagedRulesOnly { // allowManagedPermissionRulesOnly：用户的放行规则和 settings.json 里的规则都不算数
		lists = append(lists, ruleList{"user", kernel.RuleAllow, cfg.AllowRules, ""})
		for i, r := range layered.Rules {
			lists = append(lists, ruleList{fmt.Sprintf("settings%d", i), r.Action, []string{r.Rule}, r.Dir})
		}
	}
	for _, l := range lists {
		for i, s := range l.rules {
			b := base
			if l.dir != "" {
				b.SettingsDir = l.dir
			}
			parsed, err := perm.ParseRule(fmt.Sprintf("agent:%s:%s:%d", l.source, l.action, i), s, l.action, b)
			if err != nil && l.action == kernel.RuleDeny {
				return nil, nil, fmt.Errorf("deny rule: %w", err) // 拒绝规则读不懂就不启动，不能当它不存在
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "glados: ignoring %s rule: %v\n", l.action, err)
				continue
			}
			rules = append(rules, parsed...)
		}
	}
	opts := []kernel.Option{
		kernel.WithApprover(broker.Approve),
		kernel.WithHook(kernel.SessionEnd, "permissions", func(ctx context.Context, in kernel.SessionEndInput) (kernel.SessionEndOutput, error) {
			broker.Forget(in.SessionID)
			modes.Forget(in.SessionID)
			return kernel.SessionEndOutput{}, nil
		}),
	}
	if len(rules) > 0 {
		opts = append(opts, kernel.WithApprovalRules(rules...))
	}
	opts = append(opts, perm.AskRules(rules)...)
	// 「以后都允许」默认照 Claude Code 写进项目本地的 settings，App 用 OnForever 换成存进它自己的 allowRules。
	local := cfg.LocalSettingsPath()
	broker.OnForever = func(_ string, rules []string) {
		if err := perm.AddAllow(local, rules); err != nil {
			fmt.Fprintf(os.Stderr, "glados: saving the rule to %s: %v\n", local, err)
		}
	}
	hooks, warnings := perm.NewHooks(policy, append(slices.Clone(layered.Hooks), pluginHooks...), broker)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "glados: hooks: %v\n", w)
	}
	if cfg.Model.API == config.APIAnthropic && cfg.Model.BaseURL != "" {
		hooks.Env = []string{"ANTHROPIC_BASE_URL=" + cfg.Model.BaseURL} // --base-url 给的地址进程环境里没有，云枢 hook 要看它（§6.7）
	}
	if !cfg.NoHooks {
		opts = append(opts, hooks.Options()...)
	}
	return &permissions{broker: broker, modes: modes, mode: mode, policy: policy, layered: layered, rules: rules}, opts, nil
}

// Announcements 是托管设置里的公司公告，会话开始时给前端看。
func (a *Agent) Announcements() []string { return a.policy.Announcements }

// SetAsk 接上问人的前端；不接就没人能批，要审批的调用一律拒绝（-p 照 Claude Code 这么做）。会话开始前调用。
func (a *Agent) SetAsk(ask func(ctx context.Context, q perm.Question) (perm.Answer, error)) {
	a.broker.Ask = ask
}

// OnForever 接收「以后都允许」的规则串，App 存进自己的 allowRules。
func (a *Agent) OnForever(fn func(sessionID string, rules []string)) { a.broker.OnForever = fn }

// NewSession 建会话并装上权限：配置的模式、这个会话以前记下的「始终允许」。
func (a *Agent) NewSession(ctx context.Context, opts ...kernel.SessionOption) (*kernel.Session, error) {
	labels := map[string]string{labelCwd: a.cfg.Workdir}
	if a.agentName != "" {
		labels[labelAgent] = a.agentName // 恢复和分叉时按它重新套用同一个主 agent
	}
	opts = append([]kernel.SessionOption{kernel.WithLabels(labels)}, opts...)
	sess, err := a.Agent.NewSession(ctx, append(SessionOptions(a.cfg), opts...)...)
	if err != nil {
		return nil, err
	}
	return a.attach(ctx, sess)
}

// attach 给新建、恢复、fork 出来的会话装上权限模式和记下的「始终允许」。
func (a *Agent) attach(ctx context.Context, sess *kernel.Session) (*kernel.Session, error) {
	if err := a.modes.Set(sess, a.mode); err != nil {
		_ = sess.Close(ctx)
		return nil, err
	}
	if err := a.broker.Track(sess); err != nil {
		_ = sess.Close(ctx)
		return nil, err
	}
	return sess, nil
}

// OnModeChange 在权限模式变了时回调，会话开始前调用。
func (a *Agent) OnModeChange(fn func(sessionID, mode string)) {
	a.modes.OnChange = func(id string, m perm.Mode) { fn(id, string(m)) }
}

// Mode 是会话当前的权限模式。
func (a *Agent) Mode(sess *kernel.Session) string { return string(a.modes.Get(sess.Info().SessionID)) }

// SetMode 是会话中途切换权限模式（App 的 setPermissionMode）。
func (a *Agent) SetMode(sess *kernel.Session, mode string) error {
	m, err := perm.ParseMode(mode)
	if err != nil {
		return err
	}
	return a.modes.Set(sess, m)
}

// settingsFiles 把配置来源转成 perm 要的样子：没信任的项目，共享 settings 和被 git 跟踪的本地 settings 照 CC 只认限制、不认放行。
func settingsFiles(cfg *config.Config) []perm.SettingsFile {
	var out []perm.SettingsFile
	for _, f := range cfg.SettingsFiles() {
		project := f.Scope != "user"
		gated := project && !cfg.Trusted && (f.Scope == "project" || repoSupplied(cfg, f.Path))
		out = append(out, perm.SettingsFile{Path: f.Path, Anchor: f.Anchor, Project: project, Gated: gated, Claude: f.Claude})
	}
	return out
}

// repoSupplied 是本地 settings 其实来自仓库：被 git 跟踪，或者所在目录是链接（照 CC）。
func repoSupplied(cfg *config.Config, path string) bool {
	if _, err := os.Stat(path); err != nil || cfg.RepoRoot == "" {
		return false
	}
	if st, err := os.Lstat(filepath.Dir(path)); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return true
	}
	return exec.Command("git", "-C", cfg.RepoRoot, "ls-files", "--error-unmatch", "--", path).Run() == nil
}

// approvalTimeout 在 settings 的 env 设进环境之后读，所以 settings.json 里也能配；0 照 CC 一直等。
func approvalTimeout() time.Duration {
	v, ok := os.LookupEnv("GLADOS_APPROVAL_TIMEOUT_MS")
	ms, err := strconv.Atoi(strings.TrimSpace(v))
	switch {
	case !ok || v == "":
		return 0
	case err != nil || ms < 0:
		fmt.Fprintf(os.Stderr, "glados: ignoring GLADOS_APPROVAL_TIMEOUT_MS=%q, it is not a number of milliseconds\n", v)
		return 0
	case ms == 0:
		return -1
	}
	return time.Duration(ms) * time.Millisecond
}
