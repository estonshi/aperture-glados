package perm

import (
	"context"
	"slices"

	"github.com/estonshi/aperture-potatos/kernel"
)

// AskRules 让配置写明的 ask 规则照 Claude Code 先于任何 allow：内核是 allow 先于 ask，能盖过 allow 的只有 hook 的 ask，所以另挂一个 PreToolUse hook 再判一遍（dev-docs/16-app-wiring.md 第五批）。
func AskRules(agent []kernel.ApprovalRule) []kernel.Option {
	asks := slices.DeleteFunc(slices.Clone(agent), func(r kernel.ApprovalRule) bool { return r.Action != kernel.RuleAsk })
	if len(asks) == 0 {
		return nil
	}
	hook := func(_ context.Context, in kernel.PreToolUseInput) (kernel.PreToolUseOutput, error) {
		if askHit(asks, kernel.ToolCallView{CallID: in.Call.ID, Name: in.Call.Name, Input: in.Call.Input}) {
			return kernel.PreToolUseOutput{Decision: kernel.Ask}, nil
		}
		return kernel.PreToolUseOutput{}, nil
	}
	return []kernel.Option{kernel.WithHook(kernel.PreToolUse, "glados_ask_rules", hook, kernel.Priority(1<<20))} // 排在别的 hook 后面，判的是改写后的输入
}

// askHit 是 rules 里有一条 ask 规则命中这次调用。
func askHit(rules []kernel.ApprovalRule, call kernel.ToolCallView) bool {
	return slices.ContainsFunc(rules, func(r kernel.ApprovalRule) bool {
		return r.Action == kernel.RuleAsk && toolMatches(r.Tool, call.Name) && safeMatch(r, call)
	})
}

// askRuled 是审批请求命中了配置写明的 ask 规则（agent 级）：hook 的放行、「始终允许」都免不掉它。
func askRuled(req kernel.ApprovalRequest) bool {
	return slices.ContainsFunc(req.Rules, func(r kernel.MatchedRule) bool { return r.Action == kernel.RuleAsk && r.Scope == "agent" })
}
