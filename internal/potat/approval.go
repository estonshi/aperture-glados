package potat

import (
	"context"
	"encoding/json"

	"github.com/estonshi/aperture-glados/internal/perm"
)

// ApprovalAsk 是宿主层看到的一次审批，工具名和参数是 Claude Code 的（dev-docs/06-permissions.md §6.3）。
type ApprovalAsk struct {
	ID          string          `json:"id"`
	SessionID   string          `json:"session_id"`
	ToolCallID  string          `json:"tool_call_id"`
	Tool        string          `json:"tool"`
	Input       json.RawMessage `json:"input"`
	Options     []Option        `json:"options"`
	Suggestions []string        `json:"suggestions,omitempty"` // 「本会话」「以后都允许」按这些规则串放行
	Reason      string          `json:"reason,omitempty"`      // rules 模式下要问的原因，审批卡上给人看
}

// Option 的形状对齐 App 的 PermissionOption。
type Option struct {
	ID   string `json:"optionId"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// ApprovalAnswer 的 OptionID 是 allow_once / allow_always / allow_forever / reject_once，空串表示取消。
type ApprovalAnswer struct {
	OptionID     string
	Answers      map[string]string // AskUserQuestion：问题原文 → 选中项
	UpdatedInput json.RawMessage   // Claude Code 形状
	Message      string
}

// Asker 由前端实现：终端里问人、stdio 里发 permission_request。超时、取消、「始终允许」都由 Broker 管，Asker 只管问，但要响应 ctx。
type Asker interface {
	Ask(ctx context.Context, a ApprovalAsk) (ApprovalAnswer, error)
}

func askFunc(a Asker) func(ctx context.Context, q perm.Question) (perm.Answer, error) {
	return func(ctx context.Context, q perm.Question) (perm.Answer, error) {
		opts := make([]Option, len(q.Options))
		for i, o := range q.Options {
			opts[i] = Option(o)
		}
		ans, err := a.Ask(ctx, ApprovalAsk{ID: q.ApprovalID, SessionID: q.SessionID, ToolCallID: q.CallID, Tool: q.Tool, Input: q.Input, Options: opts, Suggestions: q.Suggestions, Reason: q.Reason})
		if err != nil {
			return perm.Answer{}, err
		}
		return perm.Answer{Option: ans.OptionID, Answers: ans.Answers, UpdatedInput: ans.UpdatedInput, Message: ans.Message}, nil
	}
}
