package core

import (
	"context"
	"fmt"
	"os"

	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
)

// Agent 包着 *kernel.Agent，建会话时顺带装上权限模式和「始终允许」；漏了这一步会话就没有规则，等于全放行。
type Agent struct {
	*kernel.Agent
	cfg *config.Config
	*permissions
}

type permissions struct {
	broker *perm.Broker
	modes  *perm.Modes
	mode   perm.Mode
}

// newPermissions 把配置里的模式和规则串变成 Broker、模式管理和 agent 级规则（dev-docs/06-permissions.md §6.1、§6.3）。
func newPermissions(cfg *config.Config) (*permissions, []kernel.Option, error) {
	mode, err := perm.ParseMode(cfg.PermissionMode)
	if err != nil {
		return nil, nil, err
	}
	home, _ := os.UserHomeDir()
	base := perm.Base{Cwd: cfg.Workdir, Home: home, SettingsDir: cfg.ConfigDir}
	modes := perm.NewModes()
	modes.Roots = append([]string{cfg.Workdir}, cfg.ExtraDirs...)
	broker := &perm.Broker{Modes: modes, Base: base, SessionsDir: cfg.SessionsDir()}

	var rules []kernel.ApprovalRule
	for i, s := range cfg.DenyRules {
		parsed, err := perm.ParseRule(fmt.Sprintf("agent:user:deny:%d", i), s, kernel.RuleDeny, base)
		if err != nil {
			return nil, nil, fmt.Errorf("deny rule: %w", err) // 拒绝规则读不懂就不启动，不能当它不存在
		}
		rules = append(rules, parsed...)
	}
	for i, s := range cfg.AllowRules {
		parsed, err := perm.ParseRule(fmt.Sprintf("agent:user:allow:%d", i), s, kernel.RuleAllow, base)
		if err != nil {
			fmt.Fprintf(os.Stderr, "glados: ignoring allow rule: %v\n", err)
			continue
		}
		rules = append(rules, parsed...)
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
	return &permissions{broker: broker, modes: modes, mode: mode}, opts, nil
}

// SetAsk 接上问人的前端；不接就没人能批，要审批的调用一律拒绝（-p 照 Claude Code 这么做）。会话开始前调用。
func (a *Agent) SetAsk(ask func(ctx context.Context, q perm.Question) (perm.Answer, error)) {
	a.broker.Ask = ask
}

// OnForever 接收「以后都允许」的规则串，App 存进自己的 allowRules。
func (a *Agent) OnForever(fn func(sessionID string, rules []string)) { a.broker.OnForever = fn }

// NewSession 建会话并装上权限：配置的模式、这个会话以前记下的「始终允许」。
func (a *Agent) NewSession(ctx context.Context, opts ...kernel.SessionOption) (*kernel.Session, error) {
	sess, err := a.Agent.NewSession(ctx, append(SessionOptions(a.cfg), opts...)...)
	if err != nil {
		return nil, err
	}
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

// SetMode 是会话中途切换权限模式（App 的 setPermissionMode）。
func (a *Agent) SetMode(sess *kernel.Session, mode string) error {
	m, err := perm.ParseMode(mode)
	if err != nil {
		return err
	}
	return a.modes.Set(sess, m)
}
