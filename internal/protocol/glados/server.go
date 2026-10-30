// Package glados 是协议 B：JSON-RPC 方法对应 App 的 AgentSession，事件就是 App 的 AgentEvent（dev-docs/08-protocol.md §8.3）。
package glados

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/potat"
	"github.com/estonshi/aperture-glados/internal/stdio"
)

// ProtocolVersion 是协议 B 的版本，改了不兼容的地方才加。
const ProtocolVersion = 1

// Options 是 serve 进程级的配置：命令行给的 flag 是 session/open 的底子，session/open 的参数盖在上面。
type Options struct {
	Base    config.Flags
	Getenv  func(string) string
	Version string
}

// Serve 跑一个协议 B 连接；一个进程一个会话（§8.1），session/close 或 stdin 结束时返回。
func Serve(ctx context.Context, in io.Reader, out io.Writer, o Options) error {
	s := &server{conn: stdio.NewConn(out), opt: o, done: make(chan struct{})}
	s.bg, s.stopBg = context.WithCancel(context.Background())
	s.asker = &asker{s: s, pending: map[string]chan outcome{}}
	err := stdio.Serve(ctx, in, s.conn, s.handle, s.done)
	s.shutdown()
	return err
}

type server struct {
	conn  *stdio.Conn
	opt   Options
	done  chan struct{}
	asker *asker

	mu         sync.Mutex
	raw        bool            // initialize 要了 rawEvents：另发 potatos/event
	suggest    bool            // 一轮结束后预测下一句（App 的 promptSuggestions）
	bg         context.Context // 标题、预测这些后台调用用它，关会话时取消
	stopBg     context.CancelFunc
	ag         *potat.Agent
	sess       *potat.Session
	stop       func()
	pump       *pump
	uuids      *uuidMap
	model      string // 当前的模型和思考强度，setConfig 只改其中一样时另一样照旧
	effort     string
	sideCancel context.CancelFunc
	closed     bool
}

func (s *server) emit(ev map[string]any) { _ = s.conn.Notify("event", ev) }

func (s *server) notice(kind, text string) {
	ev := map[string]any{"type": "notice", "source": "glados", "text": text}
	if kind != "" {
		ev["kind"] = kind
	}
	s.emit(ev)
}

func (s *server) handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		return s.initialize(params)
	case "session/open":
		return s.open(ctx, params)
	}
	sess := s.session()
	if sess == nil {
		return nil, stdio.Errorf(stdio.CodeNotOpen, "no session is open")
	}
	switch method {
	case "session/send":
		return s.send(sess, params)
	case "session/respondPermission":
		return s.respond(params)
	case "session/cancel":
		sess.Interrupt()
		return struct{}{}, nil
	case "session/setPermissionMode":
		return s.setPermissionMode(sess, params)
	case "session/setConfig":
		return s.setConfig(ctx, sess, params)
	case "session/contextUsage":
		return s.contextUsage(sess)
	case "session/info":
		return s.info(sess)
	case "session/rewind":
		return s.rewind(ctx, sess, params)
	case "session/toBackground":
		return s.toBackground(ctx, sess, params)
	case "session/stopTask":
		return s.stopTask(ctx, sess, params)
	case "session/taskOutput":
		return s.taskOutput(ctx, sess, params)
	case "session/sideQuestion":
		return s.sideQuestion(ctx, sess, params)
	case "session/cancelSideQuestion":
		return s.cancelSideQuestion()
	case "session/close":
		s.shutdown()
		close(s.done)
		return struct{}{}, nil
	}
	return nil, stdio.Errorf(stdio.CodeNoMethod, "method %s is not supported", method)
}

func (s *server) session() *potat.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.sess
}

func decode(params json.RawMessage, v any) error {
	if len(params) == 0 {
		return nil
	}
	if err := json.Unmarshal(params, v); err != nil {
		return stdio.Errorf(stdio.CodeInvalidParams, "invalid params: %v", err)
	}
	return nil
}

func (s *server) initialize(params json.RawMessage) (any, error) {
	var p struct {
		ProtocolVersion int `json:"protocolVersion"`
		Options         struct {
			RawEvents         bool `json:"rawEvents"`
			PromptSuggestions bool `json:"promptSuggestions"`
		} `json:"options"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.raw, s.suggest = p.Options.RawEvents, p.Options.PromptSuggestions
	s.mu.Unlock()
	if p.ProtocolVersion != 0 && p.ProtocolVersion != ProtocolVersion {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "protocol version %d is not supported (want %d)", p.ProtocolVersion, ProtocolVersion)
	}
	return map[string]any{"protocolVersion": ProtocolVersion, "glados": s.opt.Version, "potatos": potat.PotatosVersion(), "capabilities": capabilities()}, nil
}

// capabilities 盖在 App 的静态能力表上。
func capabilities() map[string]bool {
	return map[string]bool{"interject": true, "rewind": true, "toBackground": true, "stopTasks": true}
}

type openParams struct {
	Cwd       string   `json:"cwd"`
	ExtraDirs []string `json:"extraDirs"`
	ConfigDir string   `json:"configDir"`
	Provider  *struct {
		API           string `json:"api"` // glados 的扩展，App 的 ProviderConfig 里没有
		BaseURL       string `json:"baseUrl"`
		Model         string `json:"model"`
		Effort        string `json:"effort"`
		ContextWindow int    `json:"contextWindow"`
	} `json:"provider"`
	AliasModels    map[string]string `json:"aliasModels"`
	DefaultTier    string            `json:"defaultTier"`
	PermissionMode string            `json:"permissionMode"`
	AllowRules     []string          `json:"allowRules"`
	SystemPrompt   string            `json:"systemPrompt"`
	Suggestions    *bool             `json:"promptSuggestions"` // 盖过 initialize 里的
	McpConfig      string            `json:"mcpConfig"`
	PluginPaths    []string          `json:"pluginPaths"`
	Subagents      []json.RawMessage `json:"subagents"`
	Resume         *struct {
		SessionID string          `json:"sessionId"`
		At        json.RawMessage `json:"at"`
	} `json:"resume"`
	Fork *struct {
		SessionID string          `json:"sessionId"`
		Before    json.RawMessage `json:"before"`
		UpTo      json.RawMessage `json:"upTo"`
	} `json:"fork"`
}

// config 把 session/open 的参数盖在 serve 的 flag 上，再按 config.Load 的规矩补环境变量。
func (p *openParams) config(o Options) (*config.Config, error) {
	f := o.Base
	if p.Cwd != "" {
		f.Workdir = p.Cwd
	}
	f.AddDirs = append(f.AddDirs, p.ExtraDirs...)
	if p.ConfigDir != "" {
		f.ConfigDir = p.ConfigDir
	}
	if p.PermissionMode != "" {
		f.PermissionMode = p.PermissionMode
	}
	f.AllowedTools = append(f.AllowedTools, p.AllowRules...)
	if pr := p.Provider; pr != nil {
		f.API = first(pr.API, f.API)
		f.BaseURL = first(pr.BaseURL, f.BaseURL)
		f.Model = first(pr.Model, f.Model)
	}
	cfg, err := config.Load(f, o.Getenv)
	if err != nil {
		return nil, err
	}
	cfg.SystemPrompt = p.SystemPrompt
	if pr := p.Provider; pr != nil {
		cfg.Model.Effort = pr.Effort
		if pr.ContextWindow > 0 {
			cfg.Model.ContextWindow = pr.ContextWindow
		}
	}
	for _, tier := range config.Tiers {
		m := p.AliasModels[tier]
		if m == "" {
			m = p.AliasModels[p.DefaultTier] // 没配的档落到默认档，和 App 一样
		}
		if m == "" {
			continue
		}
		if cfg.Model.Tiers == nil {
			cfg.Model.Tiers = map[string]string{}
		}
		cfg.Model.Tiers[tier] = strings.TrimSuffix(m, "[1m]")
	}
	return cfg, nil
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *server) open(ctx context.Context, params json.RawMessage) (any, error) {
	var p openParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	opened := s.sess != nil || s.closed
	s.mu.Unlock()
	if opened {
		return nil, stdio.Errorf(stdio.CodeInvalidRequest, "a session is already open; start another process for another session")
	}
	if p.Resume != nil && len(p.Resume.At) > 0 || p.Fork != nil && len(p.Fork.UpTo) > 0 {
		return nil, stdio.Errorf(stdio.CodeUnsupported, "GLaDOS only cuts before a user message: use fork.before") // 和 App 现在一样，GLaDOS 只认 before
	}
	cfg, err := p.config(s.opt)
	if err != nil {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
	}
	ag, err := potat.New(cfg, s.asker)
	if err != nil {
		if strings.Contains(err.Error(), "disabled by your organization") {
			return nil, stdio.Errorf(stdio.CodePolicy, "%v", err)
		}
		return nil, err
	}
	ag.OnForever(func(rules []string) { s.emit(map[string]any{"type": "allow_rules", "rules": rules}) })
	var sess *potat.Session
	var from, before string
	switch {
	case p.Fork != nil:
		from = p.Fork.SessionID
		at := ""
		if len(p.Fork.Before) > 0 {
			if err := json.Unmarshal(p.Fork.Before, &before); err != nil {
				closeAgent(ag)
				return nil, stdio.Errorf(stdio.CodeInvalidParams, "fork.before: %v", err)
			}
			src, err := loadUUIDs(cfg.SessionsDir(), from, "")
			if err == nil {
				at, _, _ = src.find(before)
			}
			if at == "" {
				closeAgent(ag)
				return nil, stdio.Errorf(stdio.CodeInvalidParams, "no message %s in session %s", before, from)
			}
		}
		sess, err = ag.ResumeFork(ctx, from, at)
	case p.Resume != nil:
		from = p.Resume.SessionID
		sess, err = ag.Resume(ctx, from)
	default:
		sess, err = ag.NewSession(ctx)
	}
	if err != nil {
		closeAgent(ag)
		if errors.Is(err, potat.ErrSessionNotFound) {
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "no session %s", from)
		}
		if errors.Is(err, potat.ErrUnknownInput) {
			return nil, stdio.Errorf(stdio.CodeUnsupported, "message %s is before the last compaction", before)
		}
		return nil, err
	}
	uuids, err := loadUUIDs(cfg.SessionsDir(), sess.ID(), from)
	if err == nil && before != "" {
		err = uuids.cut(before) // 分叉出来的会话里没有这条和它之后的消息
	}
	if err != nil {
		closeAgent(ag)
		return nil, err
	}
	ag.OnModeChange(func(mode string) { // 会话建好之后再挂：初始模式由 greet 的 config_options 报
		s.emit(map[string]any{"type": "config_options", "models": []any{}, "efforts": []any{}, "mode": mode})
	})
	pm := newPump(s, uuids, sess.Tasks)
	stop, err := sess.Subscribe(pm.handle, true) // 先订阅再回结果，宿主随后发的消息的事件才不会漏
	if err != nil {
		closeAgent(ag)
		return nil, err
	}
	s.mu.Lock()
	s.ag, s.sess, s.stop, s.pump, s.uuids = ag, sess, stop, pm, uuids
	s.model, s.effort = cfg.Model.Name, cfg.Model.Effort
	if p.Suggestions != nil {
		s.suggest = *p.Suggestions
	}
	s.mu.Unlock()

	return &stdio.Then{Result: map[string]any{"sessionId": sess.ID()}, Fn: func() { s.greet(cfg, ag, sess, &p) }}, nil
}

// greet 在回了 session/open 之后补发会话信息，App 拿到 sessionId 才开始读事件。
func (s *server) greet(cfg *config.Config, ag *potat.Agent, sess *potat.Session, p *openParams) {
	s.emit(map[string]any{"type": "session", "sessionId": sess.ID(), "model": cfg.Model.Name, "cwd": cfg.Workdir})
	var cmds []map[string]any
	for _, c := range sess.Commands() {
		cmd := map[string]any{"name": c.Name}
		if c.Description != "" {
			cmd["description"] = c.Description
		}
		if c.ArgHint != "" {
			cmd["hint"] = c.ArgHint
		}
		cmds = append(cmds, cmd)
	}
	s.emit(map[string]any{"type": "commands", "commands": cmds})
	s.emit(map[string]any{"type": "capabilities", "caps": capabilities()})
	opts := map[string]any{"type": "config_options", "models": []any{}, "efforts": efforts, "modes": modes, "mode": ag.Mode(sess), "model": cfg.Model.Name}
	if cfg.Model.Effort != "" {
		opts["effort"] = cfg.Model.Effort
	}
	s.emit(opts)
	for _, a := range ag.Announcements() {
		s.emit(map[string]any{"type": "notice", "source": "policy", "kind": "announcement", "text": a})
	}
	if p.McpConfig != "" || len(p.PluginPaths) > 0 || len(p.Subagents) > 0 {
		s.notice("unsupported", "MCP servers, plugins and custom subagents are not supported yet; they were ignored.")
	}
}

type sendParams struct {
	MessageID string `json:"messageId"`
	Text      string `json:"text"`
	Images    []struct {
		MimeType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"images"`
	Interrupt bool `json:"interrupt"`
}

func (s *server) send(sess *potat.Session, params json.RawMessage) (any, error) {
	var p sendParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	in := potat.Input{Text: p.Text, MessageID: p.MessageID, Interrupt: p.Interrupt}
	for i, img := range p.Images {
		data, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "image %d is not base64: %v", i, err)
		}
		in.Images = append(in.Images, potat.Image{MediaType: img.MimeType, Data: data})
	}
	id, err := sess.SendInput(in)
	if err != nil {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
	}
	if p.MessageID != "" {
		if err := s.uuids.add(id, p.MessageID); err != nil {
			return nil, err
		}
		s.emit(map[string]any{"type": "user_anchor", "messageId": p.MessageID})
	}
	return struct{}{}, nil
}

func (s *server) respond(params json.RawMessage) (any, error) {
	var p struct {
		RequestID string  `json:"requestId"`
		Outcome   outcome `json:"outcome"`
	}
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	if !s.asker.resolve(p.RequestID, p.Outcome) {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "no pending permission request %s", p.RequestID)
	}
	return struct{}{}, nil
}

// shutdown 关会话和 agent；可以重复调用。
func (s *server) shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	ag, sess, stop := s.ag, s.sess, s.stop
	s.mu.Unlock()
	s.stopBg()
	if stop != nil {
		stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if sess != nil {
		_ = sess.Close(ctx)
	}
	if ag != nil {
		closeAgent(ag)
	}
}

func closeAgent(ag *potat.Agent) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ag.Close(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "glados: close:", err) // stdout 只能有协议帧
	}
}
