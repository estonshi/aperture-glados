package glados

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/estonshi/aperture-glados/internal/potat"
)

// outcome 就是 App 的 PermissionOutcome。
type outcome struct {
	Outcome      string            `json:"outcome"` // selected | cancelled
	OptionID     string            `json:"optionId"`
	Answers      map[string]string `json:"answers"`
	UpdatedInput json.RawMessage   `json:"updatedInput"` // 宿主改过的参数（Claude Code 形状），和 answers 一起交给工具
}

// asker 发 permission_request，等宿主调 session/respondPermission；超时、取消由 Broker 管。
type asker struct {
	s *server

	mu      sync.Mutex
	pending map[string]chan outcome
}

func (a *asker) Ask(ctx context.Context, q potat.ApprovalAsk) (potat.ApprovalAnswer, error) {
	a.s.mu.Lock()
	pm := a.s.pump
	a.s.mu.Unlock()
	if pm != nil {
		pm.waitCall(q.ToolCallID, time.Second)
	}
	ch := make(chan outcome, 1)
	a.mu.Lock()
	a.pending[q.ID] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.pending, q.ID)
		a.mu.Unlock()
	}()

	title := toolTitle(q.Tool, q.Input)
	if q.Reason != "" {
		title = q.Reason + " · " + title // 和 App 现在一样：审批挂在工具卡上时看不到标题，原因放前面
	}
	ev := map[string]any{"type": "permission_request", "requestId": q.ID, "title": title, "toolName": q.Tool, "input": q.Input, "options": q.Options}
	if q.ToolCallID != "" {
		ev["toolCallId"] = q.ToolCallID
	}
	if q.Reason != "" {
		ev["reason"] = q.Reason
	}
	a.s.emit(ev)

	select {
	case <-ctx.Done():
		a.s.emit(map[string]any{"type": "permission_resolved", "requestId": q.ID, "label": "已取消"}) // 没等到回答就结束了，宿主不会自己记
		return potat.ApprovalAnswer{}, ctx.Err()
	case o := <-ch:
		if o.Outcome != "selected" {
			return potat.ApprovalAnswer{}, nil // 取消：Broker 拒绝并停下这一轮
		}
		return potat.ApprovalAnswer{OptionID: o.OptionID, Answers: o.Answers, UpdatedInput: o.UpdatedInput}, nil
	}
}

// resolve 把宿主的回答交给等着的 Ask；没有这个请求时返回 false。
func (a *asker) resolve(requestID string, o outcome) bool {
	a.mu.Lock()
	ch, ok := a.pending[requestID]
	a.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- o:
		return true
	default:
		return false // 已经答过了
	}
}
