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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/imaging"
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
	sendMu     sync.Mutex      // 见 send：发消息和 pump 查消息 id 对应关系之间的先后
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
	cfg        *config.Config // 会话的配置：send / sideQuestion 要它的 images 策略
}

func (s *server) emit(ev map[string]any) { _ = s.conn.Notify("event", ev) }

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
		return s.info(ctx, sess)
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
	case "session/mcpReconnect", "session/mcpToggle":
		return s.mcpControl(method, params)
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
	return map[string]any{"protocolVersion": ProtocolVersion, "glados": s.opt.Version, "potatos": potat.PotatosVersion(), "spec": potat.SpecVersion(), "capabilities": capabilities()}, nil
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
	AliasModels    map[string]string     `json:"aliasModels"` // App 的 defaultTier 不用：没配的档不补
	PermissionMode string                `json:"permissionMode"`
	AllowRules     []string              `json:"allowRules"`
	Agent          string                `json:"agent"` // 主 agent 名字（glados 的扩展，App 的 CreateSessionOptions 里还没有）
	SystemPrompt   string                `json:"systemPrompt"`
	Suggestions    *bool                 `json:"promptSuggestions"` // 盖过 initialize 里的
	McpConfig      string                `json:"mcpConfig"`
	McpServers     []json.RawMessage     `json:"mcpServers"`  // App 的 CreateSessionOptions 直接给数组
	PluginPaths    []string              `json:"pluginPaths"` // 当 --plugin-dir 用，叠在装好的插件上（dev-docs/reminders.md 第 19 条）
	Subagents      []config.SubagentSpec `json:"subagents"`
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
	f.Agent = first(p.Agent, f.Agent) // session/open 盖在 serve 的 --agent 上
	if p.Resume != nil {
		f.ResumeSessionID = p.Resume.SessionID // 没指定 agent 时按它的标签装配
	}
	if p.Fork != nil {
		f.ResumeSessionID = p.Fork.SessionID
	}
	f.AllowedTools = append(f.AllowedTools, p.AllowRules...)
	if len(p.McpServers) > 0 {
		raw, err := appMCP(p.McpServers)
		if err != nil {
			return nil, err
		}
		f.MCPConfigs = append(slices.Clone(f.MCPConfigs), raw) // 和 --mcp-config 一样排在所有配置文件前面
	}
	if p.McpConfig != "" {
		f.MCPConfigs = append(slices.Clone(f.MCPConfigs), p.McpConfig)
	}
	f.PluginDirs = append(slices.Clone(f.PluginDirs), p.PluginPaths...)
	if pr := p.Provider; pr != nil {
		f.API = first(pr.API, f.API)
		f.BaseURL = first(pr.BaseURL, f.BaseURL)
		f.Model = first(pr.Model, f.Model)
	}
	cfg, err := config.Load(f, o.Getenv)
	if err == nil {
		err = cfg.CheckModel()
	}
	if err != nil {
		return nil, err
	}
	cfg.SystemPrompt = p.SystemPrompt
	cfg.Subagents = p.Subagents
	if pr := p.Provider; pr != nil {
		cfg.Model.Effort = pr.Effort
		if pr.ContextWindow > 0 {
			cfg.Model.ContextWindow = pr.ContextWindow
		}
	}
	for _, tier := range config.Tiers {
		m := p.AliasModels[tier] // 没配的档不补：分档说明和 Agent 工具只列配了的档，用户点名没配的档时模型照实说（2026-10-30 定）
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

// appMCP 把 App 的 McpServerConfig 数组转成 --mcp-config 认的 JSON；同名的留第一个。
func appMCP(list []json.RawMessage) (string, error) {
	servers := map[string]any{}
	for _, raw := range list {
		var m struct {
			Transport  string            `json:"transport"`
			Name       string            `json:"name"`
			Command    string            `json:"command"`
			Args       []string          `json:"args"`
			Env        map[string]string `json:"env"`
			URL        string            `json:"url"`
			Headers    map[string]string `json:"headers"`
			Timeout    int               `json:"timeout"`
			Background bool              `json:"background"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return "", stdio.Errorf(stdio.CodeInvalidParams, "mcpServers: %v", err)
		}
		if _, dup := servers[m.Name]; !dup {
			entry := map[string]any{"type": m.Transport, "command": m.Command, "args": m.Args, "env": m.Env, "url": m.URL, "headers": m.Headers}
			if m.Timeout > 0 {
				entry["timeout"] = m.Timeout
			}
			if m.Background {
				entry["background"] = true
			}
			servers[m.Name] = entry
		}
	}
	b, err := json.Marshal(map[string]any{"mcpServers": servers})
	return string(b), err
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
	cfg, err := p.config(s.opt)
	if err != nil {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
	}
	ag, err := potat.New(cfg, s.asker)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "disabled by your organization"):
			return nil, stdio.Errorf(stdio.CodePolicy, "%v", err)
		case errors.Is(err, potat.ErrUnknownAgent):
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
		}
		return nil, err
	}
	ag.OnForever(func(rules []string) { s.emit(map[string]any{"type": "allow_rules", "rules": rules}) })
	var sess *potat.Session
	var from, before string
	switch {
	case p.Fork != nil:
		from = p.Fork.SessionID
		var at string
		if before, at, err = forkCut(cfg.SessionsDir(), from, p.Fork.Before, p.Fork.UpTo); err != nil {
			closeAgent(ag)
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
		}
		sess, err = ag.ResumeFork(ctx, from, at)
	case p.Resume != nil:
		from = p.Resume.SessionID
		var at string
		if before, at, err = resumeCut(cfg.SessionsDir(), from, p.Resume.At); err != nil {
			closeAgent(ag)
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
		}
		if sess, err = ag.Resume(ctx, from); err == nil && at != "" {
			if err = sess.Rewind(ctx, at); err != nil {
				_ = sess.Close(ctx)
			}
		}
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
	pm := newPump(s, uuids, sess.Tasks, sess.Prompted, ag.CodeChanges)
	stop, err := sess.Subscribe(pm.handle, true) // 先订阅再回结果，宿主随后发的消息的事件才不会漏
	if err != nil {
		closeAgent(ag)
		return nil, err
	}
	s.mu.Lock()
	s.ag, s.sess, s.stop, s.pump, s.uuids, s.cfg = ag, sess, stop, pm, uuids, cfg
	s.model, s.effort = ag.ModelName(), ag.ModelEffort() // 主 agent 可能换过模型和强度
	if p.Suggestions != nil {
		s.suggest = *p.Suggestions
	}
	s.mu.Unlock()

	return &stdio.Then{Result: map[string]any{"sessionId": sess.ID()}, Fn: func() { s.greet(cfg, ag, sess) }}, nil
}

// greet 在回了 session/open 之后补发会话信息，App 拿到 sessionId 才开始读事件。
func (s *server) greet(cfg *config.Config, ag *potat.Agent, sess *potat.Session) {
	s.emit(map[string]any{"type": "session", "sessionId": sess.ID(), "model": ag.ModelName(), "cwd": cfg.Workdir})
	s.emitCommands(sess)
	s.emit(map[string]any{"type": "capabilities", "caps": capabilities()})
	opts := map[string]any{"type": "config_options", "models": []any{}, "efforts": efforts, "modes": modes, "mode": ag.Mode(sess), "model": ag.ModelName()}
	if e := ag.ModelEffort(); e != "" {
		opts["effort"] = e
	}
	s.emit(opts)
	for _, a := range ag.Announcements() {
		s.emit(map[string]any{"type": "notice", "source": "policy", "kind": "announcement", "text": a})
	}
}

// emitCommands 发命令列表；MCP server 连上后它的 prompts 才注册成命令，要再发一次。
func (s *server) emitCommands(sess *potat.Session) {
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
}

type sendParams struct {
	MessageID string       `json:"messageId"`
	Text      string       `json:"text"`
	Images    []imageParam `json:"images"`
	Interrupt bool         `json:"interrupt"`
}

// imageParam 是协议里的一张图片：MIME 类型和 base64 的 data。
type imageParam struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// images 是这次会话的图片策略，open 之前是零值（不限制）。
func (s *server) images() imaging.Policy {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return imaging.Policy{}
	}
	return s.cfg.Images
}

// decodeImages 把协议里的图片变成消息里的图片块；超过 images.maxSide 的按配置压缩、切开或报错。
func decodeImages(policy imaging.Policy, in []imageParam) ([]potat.Image, error) {
	var out []potat.Image
	for i, img := range in {
		data, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "image %d is not base64: %v", i, err)
		}
		fitted, err := policy.Apply(imaging.Image{MediaType: img.MimeType, Data: data})
		if err != nil {
			return nil, stdio.Errorf(stdio.CodeInvalidParams, "image %d: %v", i, err)
		}
		for _, f := range fitted {
			out = append(out, potat.Image{MediaType: f.MediaType, Data: f.Data})
		}
	}
	return out, nil
}

func (s *server) send(sess *potat.Session, params json.RawMessage) (any, error) {
	var p sendParams
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	imgs, err := decodeImages(s.images(), p.Images)
	if err != nil {
		return nil, err
	}
	in := potat.Input{Text: p.Text, MessageID: p.MessageID, Images: imgs, Interrupt: p.Interrupt}
	// 锚点先发、对应关系记好之前不让 pump 查：立即执行的命令可能先出结果，App 收到锚点前会吞掉 done；轮次开始也可能先于对应关系落盘。
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if p.MessageID != "" {
		s.emit(map[string]any{"type": "user_anchor", "messageId": p.MessageID})
	}
	id, err := sess.SendInput(in)
	if err != nil {
		return nil, stdio.Errorf(stdio.CodeInvalidParams, "%v", err)
	}
	if p.MessageID != "" {
		if err := s.uuids.add(id, p.MessageID); err != nil {
			return nil, err
		}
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

// forkCut 把 fork 的截点换成「截在哪条消息之前」：before 就是这条消息；upTo 是留下这一整轮，截在它后面那条消息之前，
// 后面没有就整段复制（App 对 GLaDOS 传 upTo，本地事件留到这一轮的回复为止）；upTo 为 null 是第一条消息之前。
// resumeCut 解析 resume.at（跟 fork 一样是 {before} 或 {upTo}）：恢复以后原地截到那里，App 现在不传，GLaDOS 回滚是原地的。
func resumeCut(dir, from string, raw json.RawMessage) (before, inputID string, err error) {
	if len(raw) == 0 {
		return "", "", nil
	}
	var at struct {
		Before json.RawMessage `json:"before"`
		UpTo   json.RawMessage `json:"upTo"`
	}
	if err := json.Unmarshal(raw, &at); err != nil {
		return "", "", fmt.Errorf("resume.at: %v", err)
	}
	return forkCut(dir, from, at.Before, at.UpTo)
}

func forkCut(dir, from string, beforeRaw, upToRaw json.RawMessage) (before, inputID string, err error) {
	if len(beforeRaw) == 0 && len(upToRaw) == 0 {
		return "", "", nil
	}
	src, err := loadUUIDs(dir, from, "")
	if err != nil {
		return "", "", err
	}
	if len(beforeRaw) > 0 {
		if err := json.Unmarshal(beforeRaw, &before); err != nil {
			return "", "", fmt.Errorf("fork.before: %v", err)
		}
	} else {
		var upTo *string
		if err := json.Unmarshal(upToRaw, &upTo); err != nil {
			return "", "", fmt.Errorf("fork.upTo: %v", err)
		}
		var ok bool
		if before, ok = src.next(upTo); !ok {
			return "", "", fmt.Errorf("no message %s in session %s", *upTo, from)
		}
	}
	if before == "" {
		return "", "", nil
	}
	if inputID, _, ok := src.find(before); ok {
		return before, inputID, nil
	}
	return "", "", fmt.Errorf("no message %s in session %s", before, from)
}
