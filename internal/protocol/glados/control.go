package glados

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/estonshi/aperture-glados/internal/potat"
	"github.com/estonshi/aperture-glados/internal/stdio"
)

// efforts 和 modes 照 App 现在给 GLaDOS 的选项（native/kernel.ts 的 EFFORTS、MODES），glados 不认 auto。
var (
	efforts = choices("default", "low", "medium", "high", "xhigh", "max")
	modes   = []map[string]string{
		{"value": "default", "label": "默认", "hint": "写操作需审批"},
		{"value": "acceptEdits", "label": "自动接受编辑", "hint": "改文件不再问，跑命令照样问"},
		{"value": "plan", "label": "只读规划", "hint": "只读不写"},
		{"value": "rules", "label": "规则判断", "hint": "危险操作才问，其余直接放行；本地规则，不调模型、不用等"},
		{"value": "bypassPermissions", "label": "全部放行", "hint": "什么都不问；被策略禁用时会报错"},
	}
)

func choices(vals ...string) []map[string]string {
	out := make([]map[string]string, len(vals))
	for i, v := range vals {
		out[i] = map[string]string{"value": v, "label": v}
	}
	return out
}

func (s *server) setPermissionMode(sess *potat.Session, params json.RawMessage) (any, error) {
	var p struct {
		Mode string `json:"mode"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	if err := s.ag.SetMode(sess, p.Mode); err != nil {
		if strings.Contains(err.Error(), "disabled by your organization") {
			return nil, stdio.Errorf(stdio.CodePolicy, "%v", err)
		}
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
	}
	return struct{}{}, nil // 新模式由 OnModeChange 发 config_options
}

func (s *server) setConfig(ctx context.Context, sess *potat.Session, params json.RawMessage) (any, error) {
	var p struct {
		Kind  string `json:"kind"`
		Value string `json:"value"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	model, effort := s.model, s.effort
	s.mu.Unlock()
	switch p.Kind {
	case "model":
		model = p.Value
	case "effort":
		effort = p.Value
	case "window":
		n, err := strconv.Atoi(p.Value)
		if err != nil || n < 0 {
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "window %q is not a token count", p.Value)
		}
		if err := sess.SetContextWindow(n); err != nil {
			if errors.Is(err, potat.ErrCapability) {
				return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
			}
			return nil, err
		}
		return map[string]string{"applied": "next_call"}, nil
	default:
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "unknown config kind %q", p.Kind)
	}
	if err := s.ag.SwitchModel(ctx, sess, model, effort); err != nil {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
	}
	s.mu.Lock()
	s.model, s.effort = model, effort
	s.mu.Unlock()
	ev := map[string]any{"type": "config_options", "models": []any{}, "efforts": efforts}
	if p.Kind == "model" {
		ev["model"] = model
	} else {
		ev["effort"] = effort
	}
	s.emit(ev)
	return map[string]string{"applied": "next_turn"}, nil
}

func (s *server) contextUsage(sess *potat.Session) (any, error) {
	r := sess.Context()
	return map[string]any{"used": r.Used, "max": r.Window, "autoCompactAt": r.Threshold}, nil
}

func (s *server) info(ctx context.Context, sess *potat.Session) (any, error) {
	r := sess.Context()
	parts := make([]part, len(r.Parts))
	for i, p := range r.Parts {
		parts[i] = part{Kind: p.Kind, Tokens: p.Tokens}
	}
	out := map[string]any{
		"context": map[string]any{"used": r.Used, "max": r.Window, "categories": categories(parts, r.Used, r.Window, r.Threshold)},
		"mcp":     s.ag.MCP(sess),
	}
	if list := s.ag.Skills(ctx); len(list) > 0 {
		out["skills"] = list
	}
	if list := s.ag.Plugins(); len(list) > 0 {
		out["plugins"] = list
	}
	out["agents"] = s.ag.Agents()
	if name := s.ag.MainAgent(); name != "" {
		out["agent"] = name // 整个会话用的主 agent；App 的 SessionInfo 里还没有这一项
	}
	return out, nil
}

// mcpControl 的参数照 CC 的 mcp_reconnect / mcp_toggle；重连不等结果，连没连上用 session/info 查。
func (s *server) mcpControl(method string, params json.RawMessage) (any, error) {
	var p struct {
		ServerName string `json:"serverName"`
		Enabled    *bool  `json:"enabled"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	if p.ServerName == "" || method == "session/mcpToggle" && p.Enabled == nil {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%s needs serverName%s", method, map[bool]string{true: " and enabled"}[method == "session/mcpToggle"])
	}
	var err error
	if method == "session/mcpReconnect" {
		err = s.ag.ReconnectMCP(p.ServerName)
	} else {
		err = s.ag.SetMCPEnabled(p.ServerName, *p.Enabled)
	}
	var refused potat.MCPRefusal
	if errors.As(err, &refused) {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
	}
	if err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// rewind 照 App 的 RewindResult：自己把对话退好，不回 keepUpTo；文件退不了另写在 filesError，对话照样退。
func (s *server) rewind(ctx context.Context, sess *potat.Session, params json.RawMessage) (any, error) {
	var p struct {
		At struct {
			Before string          `json:"before"`
			UpTo   json.RawMessage `json:"upTo"`
		} `json:"at"`
		DryRun bool  `json:"dryRun"`
		Files  *bool `json:"files"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	files := p.Files == nil || *p.Files
	if p.At.Before == "" {
		return map[string]any{"ok": false, "error": "GLaDOS 只能按用户消息自己的 id 回滚"}, nil
	}
	inputID, groups, ok := s.uuids.find(p.At.Before)
	if !ok {
		return map[string]any{"ok": false, "error": "找不到这条消息"}, nil
	}
	res := map[string]any{"ok": true}
	revert := func(dry bool) {
		if !files {
			return
		}
		rep, err := s.ag.RevertFiles(sess, groups, dry)
		if err != nil {
			res["filesError"] = err.Error()
			return
		}
		res["files"], res["insertions"], res["deletions"] = append([]string{}, rep.Files...), rep.Insertions, rep.Deletions // 没改过文件时也给空数组，App 的类型要求是数组
	}
	if p.DryRun {
		revert(true)
		return res, nil
	}
	if inputID != "" { // 为空是这条和它之后的都没进对话，对话里没东西可退
		if err := sess.Rewind(ctx, inputID); err != nil {
			if errors.Is(err, potat.ErrUnknownInput) {
				return map[string]any{"ok": false, "error": "这条消息在上次压缩之前，对话退不回去"}, nil
			}
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
	}
	if err := s.uuids.cut(p.At.Before); err != nil {
		return nil, err
	}
	revert(false)
	return res, nil
}

func (s *server) toBackground(ctx context.Context, sess *potat.Session, params json.RawMessage) (any, error) {
	var p struct {
		ToolCallID string `json:"toolCallId"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	err := sess.BackgroundCall(ctx, p.ToolCallID)
	if errors.Is(err, potat.ErrNotMovable) {
		return map[string]bool{"backgrounded": false}, nil
	}
	if err != nil {
		return nil, err
	}
	s.pump.tasks()
	return map[string]bool{"backgrounded": true}, nil
}

func (s *server) stopTask(ctx context.Context, sess *potat.Session, params json.RawMessage) (any, error) {
	var p struct {
		TaskID string `json:"taskId"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	if err := sess.StopTask(ctx, p.TaskID); err != nil {
		if errors.Is(err, potat.ErrTaskNotFound) {
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "no task %s", p.TaskID)
		}
		return nil, err
	}
	return struct{}{}, nil
}

func (s *server) taskOutput(ctx context.Context, sess *potat.Session, params json.RawMessage) (any, error) {
	var p struct {
		TaskID string `json:"taskId"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	text, err := sess.TaskOutput(ctx, p.TaskID)
	if errors.Is(err, potat.ErrTaskNotFound) {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "no task %s", p.TaskID)
	}
	if err != nil {
		return nil, err
	}
	return map[string]string{"text": text}, nil
}

// sideQuestion 要跑一次模型调用，异步回，期间审批回答、取消照常处理。
func (s *server) sideQuestion(ctx context.Context, sess *potat.Session, params json.RawMessage) (any, error) {
	var p struct {
		Question string            `json:"question"`
		History  []json.RawMessage `json:"history"`
		Live     string            `json:"live"` // App 给这一问的编号，给了就把旁路的工具卡带着它推过去
		Images   []struct {
			MimeType string `json:"mimeType"`
			Data     string `json:"data"`
		} `json:"images"`
		Pick *struct {
			Model    string `json:"model"`
			Effort   string `json:"effort"`
			Provider *struct {
				BaseURL string `json:"baseUrl"`
				APIKey  string `json:"apiKey"`
				API     string `json:"api"` // 别家档的协议，App 编辑提供商时选的
			} `json:"provider"`
		} `json:"pick"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	ask := potat.SideAsk{Question: p.Question, Fresh: len(p.History) == 0} // 没带 history 是新开的旁路面板；带了就接着用存着的旁路会话，它自己记得以前的问答
	for i, img := range p.Images {
		data, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "image %d is not base64: %v", i, err)
		}
		ask.Images = append(ask.Images, potat.Image{MediaType: img.MimeType, Data: data})
	}
	if pk := p.Pick; pk != nil {
		ask.Model, ask.Effort = pk.Model, pk.Effort
		if pk.Provider != nil {
			ask.BaseURL, ask.APIKey, ask.API = pk.Provider.BaseURL, pk.Provider.APIKey, pk.Provider.API
		}
	}
	sctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if s.sideCancel != nil {
		s.sideCancel() // 同一时间只问一个，新的顶掉旧的
	}
	s.sideCancel = cancel
	s.mu.Unlock()
	if p.Live != "" {
		ask.OnEvent = func(ev potat.Event) {
			var out map[string]any
			switch d := ev.Data.(type) {
			case *potat.ToolCallCompleted:
				out = toolCallEvent(d)
			case *potat.ToolCompleted:
				out = toolResultEvent(d)
			case *potat.ApprovalResolved: // 旁路要审批的调用不问直接拒，不会有 tool.completed，靠这个把卡片收成失败
				if d.Verdict != "approve" {
					out = map[string]any{"type": "tool_result", "id": d.CallID, "status": "failed", "content": d.Reason, "isError": true}
				}
			}
			if out != nil && sctx.Err() == nil { // 停了以后不再推，免得挂到下一问上
				s.emit(map[string]any{"type": "side_event", "rid": p.Live, "event": out})
			}
		}
	}
	return &stdio.Async{Fn: func() (any, error) {
		defer cancel()
		text, err := s.ag.SideQuestion(sctx, sess, ask)
		switch {
		case sctx.Err() != nil:
			return map[string]any{"ok": false, "error": "已停止"}, nil
		case err != nil:
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"ok": true, "text": text}, nil
	}}, nil
}

func (s *server) cancelSideQuestion() (any, error) {
	s.mu.Lock()
	cancel := s.sideCancel
	s.sideCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return struct{}{}, nil
}
