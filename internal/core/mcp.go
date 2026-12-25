package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/ext/mcp"
	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
)

// MCPStatus 是一个 MCP server 现在的样子；Status 照 App 的说法：connected / failed / needs-auth / pending / disabled。
type MCPStatus struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Tools  int    `json:"tools,omitempty"`
	Scope  string `json:"-"`
	Type   string `json:"-"`
	Where  string `json:"-"` // 地址或命令，/mcp 给人看
	Reason string `json:"-"`
}

// Line 照 claude mcp list 的一行：「名字: 地址 (HTTP) - ✔ Connected」，App 按这个格式解析。
func (st MCPStatus) Line() string {
	where := st.Where
	if st.Type == "http" || st.Type == "sse" || st.Type == "ws" {
		where += " (" + strings.ToUpper(st.Type) + ")"
	}
	state := map[string]string{"connected": "✔ Connected", "needs-auth": "! Needs authentication", "failed": "✗ Failed to connect", "pending": "… Connecting", "disabled": "⊘ Disabled"}[st.Status]
	if st.Reason != "" {
		state += " (" + st.Reason + ")"
	}
	return st.Name + ": " + where + " - " + state
}

// mcpState 记着各 server 的状态：potatOS 只把状态事件发给已经开着的会话，装配时第一次连的结果收不到，只能靠日志和工具数补。
type mcpState struct {
	mu      sync.Mutex
	order   []string
	byNam   map[string]*MCPStatus
	started atomic.Bool // 装配完了：之后要登录的连接等新 token，装配时不等，免得会话起不来
	ext     *mcp.Extension
	live    map[string]bool // 交给了 potatOS 的，只有这些能重连、启停
}

// MCPRefusal 是重连、启停被拒的原因，宿主按参数错误回给调用方；别的错误是写文件之类的意外。
type MCPRefusal string

func (r MCPRefusal) Error() string { return string(r) }

func (s *mcpState) add(st MCPStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byNam == nil {
		s.byNam = map[string]*MCPStatus{}
	}
	if _, ok := s.byNam[st.Name]; !ok {
		s.order = append(s.order, st.Name)
	}
	s.byNam[st.Name] = &st
}

func (s *mcpState) status(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.byNam[name]; st != nil {
		return st.Status
	}
	return ""
}

func (s *mcpState) set(name, status string, tools int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.byNam[name]
	if st == nil || st.Status == "disabled" {
		return
	}
	if status == "failed" && st.Status == "needs-auth" {
		return // 要登录的连不上是意料之中，别盖掉
	}
	st.Status = status
	if status == "connected" {
		st.Tools = tools
	}
}

// mcpSetup 算出这次要装的 server：公司策略、项目放行、传输方式都在这里过一遍，跳过的也记下状态（dev-docs/reminders.md 第 18 条）。
func mcpSetup(cfg *config.Config, perms *permissions, tokens *tokenStore, plugins []config.MCPServer) ([]mcp.Server, *mcpState, []string) {
	state := &mcpState{live: map[string]bool{}}
	list, managed, warnings := mcpConfigs(cfg, perms.policy, plugins)
	own, claude := cfg.DisabledMCP()
	var servers []mcp.Server
	for _, s := range list {
		st := MCPStatus{Name: s.Name, Status: "pending", Scope: s.Scope, Type: s.Type, Where: s.URL}
		if s.Type == "stdio" {
			st.Where = strings.Join(s.MCPCommand(), " ")
		}
		reason := perms.policy.CheckMCP(perms.layered.MCP, s.Name, s.MCPCommand(), s.URL, managed && s.Scope == "managed")
		switch {
		case reason != "":
		case s.Scope == "project" && slices.Contains(perms.layered.MCPDisabled, s.Name):
			reason = "disabled for this project"
		case s.Type == "sse" || s.Type == "ws":
			st.Status, st.Reason = "failed", s.Type+" servers are not supported"
			warnings = append(warnings, fmt.Sprintf("mcp server %s: %s", s.Name, st.Reason))
		}
		if reason != "" {
			st.Status, st.Reason = "disabled", reason
		} else if st.Status == "pending" && (slices.Contains(own, s.Name) || slices.ContainsFunc(claude, func(n string) bool { return config.SanitizeMCPName(n) == s.Name })) {
			st.Status = "disabled" // 手动停用的照样交给 potatOS，之后不用重启就能再打开
		}
		state.add(st)
		if st.Reason != "" {
			continue
		}
		state.live[s.Name] = true
		servers = append(servers, mcpServer(cfg, s, tokens, state))
	}
	return servers, state, warnings
}

// mcpConfigs 合起各处配置，插件的排在最后；有 managed-mcp.json 时只用它和 managedMcpServers（照 CC 的独占），第二个返回值表示是这种情况。
func mcpConfigs(cfg *config.Config, policy *perm.Policy, plugins []config.MCPServer) ([]config.MCPServer, bool, []string) {
	var exclusive []config.MCPServer
	var warnings []string
	found := false
	for _, path := range cfg.ManagedMCPFiles() {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		found = true
		list, w := config.ParseMCPConfig(raw, "managed", path)
		exclusive, warnings = append(exclusive, list...), append(warnings, w...)
	}
	provided, w := providedMCP(policy)
	warnings = append(warnings, w...)
	if found {
		if len(cfg.MCPDynamic) > 0 || cfg.MCPStrict {
			warnings = append(warnings, "ignoring --mcp-config and the host's MCP servers: an enterprise MCP config is present")
		}
		return dedupeMCP(append(exclusive, provided...)), true, warnings
	}
	if cfg.MCPStrict {
		list, w := cfg.MCPServers(cfg.MCPDynamic, true)
		return list, false, append(warnings, w...)
	}
	list, w := cfg.MCPServers(append(slices.Clone(cfg.MCPDynamic), provided...), false)
	return dedupeMCP(append(list, plugins...)), false, append(warnings, w...)
}

// providedMCP 是公司在托管设置里给每个人的远程 server，照 CC 只认 https 的 http / sse，不展开变量、不跑命令。
func providedMCP(policy *perm.Policy) ([]config.MCPServer, []string) {
	var out []config.MCPServer
	var warnings []string
	for name, raw := range policy.ManagedMCP {
		list, w := config.ParseMCPConfig([]byte(`{"mcpServers":{`+strconv.Quote(name)+`:`+string(raw)+`}}`), "managed", "managed settings")
		warnings = append(warnings, w...)
		for _, s := range list {
			if (s.Type != "http" && s.Type != "sse") || !strings.HasPrefix(s.URL, "https://") || strings.Contains(string(raw), "${") {
				warnings = append(warnings, fmt.Sprintf("managed settings: mcp server %s: only https http/sse servers without ${} may be provided", name))
				continue
			}
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b config.MCPServer) int { return strings.Compare(a.Name, b.Name) })
	return out, warnings
}

func dedupeMCP(list []config.MCPServer) []config.MCPServer {
	var out []config.MCPServer
	seen := map[string]bool{}
	for _, s := range list {
		if !seen[s.Name] {
			seen[s.Name] = true
			out = append(out, s)
		}
	}
	return out
}

// mcpProtocol 是先报给 server 的协议版本：最新的 2026-07-28 先发 server/discover，有的 server（飞书项目）回不对，连接直接断掉，用上一个稳定版本走 initialize。
const mcpProtocol = "2025-11-25"

func mcpServer(cfg *config.Config, s config.MCPServer, tokens *tokenStore, state *mcpState) mcp.Server {
	srv := mcp.Server{Name: s.Name, Prompts: true, ProtocolVersion: mcpProtocol, Background: s.Background}
	if ms := s.Timeout; ms > 0 {
		srv.Timeout = time.Duration(ms) * time.Millisecond
	} else if ms, _ := strconv.Atoi(os.Getenv("MCP_TOOL_TIMEOUT")); ms > 0 {
		srv.Timeout = time.Duration(ms) * time.Millisecond
	}
	if s.Type == "stdio" {
		env := os.Environ()
		for k, v := range s.Env {
			env = append(env, k+"="+v)
		}
		srv.Command = func() *exec.Cmd {
			c := exec.Command(s.Command, s.Args...)
			c.Env, c.Dir = env, cfg.Workdir // 照 CC 在项目目录里起
			return c
		}
		return srv
	}
	srv.URL, srv.Headers = s.URL, s.Headers
	if !hasHeader(s.Headers, "Authorization") { // 照 CC：自己写了 Authorization 的不走 OAuth
		srv.OAuthHandler = &mcpAuth{name: s.Name, url: s.URL, tokens: tokens, state: state}
	}
	return srv
}

func hasHeader(h map[string]string, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// mcpOptions 照 CC 的环境变量：MCP_TIMEOUT 是起 server 的超时，MAX_MCP_OUTPUT_TOKENS 是结果的上限。
func mcpOptions(cfg *config.Config, servers []mcp.Server) mcp.Options {
	o := mcp.Options{Servers: servers, Discovery: mcp.Auto, NativeSearch: true, ContextWindow: cfg.Model.ContextWindow}
	if cfg.Images.Enabled() {
		// 配了 images 就放宽 potatos 的媒体上限：超限的图要留给 imageHook 压缩或切开，
		// 在这一层被换成文字就轮不到它了。留下来的只是防解码吃光内存的保险。
		o.MaxMediaBytes = maxMCPMediaBytes
	}
	if ms, _ := strconv.Atoi(os.Getenv("MCP_TIMEOUT")); ms > 0 {
		o.ConnectTimeout = time.Duration(ms) * time.Millisecond
	}
	if n, _ := strconv.Atoi(os.Getenv("MAX_MCP_OUTPUT_TOKENS")); n > 0 {
		o.MaxResultChars = n * 4
	}
	return o
}

// maxMCPMediaBytes 是 MCP 结果里单张图片的保险丝：比模型 API 的 5 MiB 宽，给 imageHook 留出处理的空间。
const maxMCPMediaBytes = 32 << 20

// mcpLogHandler 从 potatOS 的告警里认出第一次连接失败：那时还没有会话，状态事件收不到。
type mcpLogHandler struct {
	slog.Handler
	state *mcpState
}

func (h mcpLogHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "mcp: connection failed" {
		quiet := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "server" {
				h.state.set(a.Value.String(), "failed", 0)
				quiet = h.state.status(a.Value.String()) == "needs-auth" // 要登录的状态里看得到，不用每次都告警
			}
			return true
		})
		if quiet {
			return nil
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h mcpLogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return mcpLogHandler{h.Handler.WithAttrs(as), h.state}
}

func (h mcpLogHandler) WithGroup(name string) slog.Handler {
	return mcpLogHandler{h.Handler.WithGroup(name), h.state}
}

// watchMCP 跟着之后的状态事件更新（重连、登录后连上）。
func (a *Agent) watchMCP() error {
	_, err := a.SubscribeFunc(func(_ context.Context, ev event.Event) error {
		if d, ok := ev.Data.(*mcp.ServerStatusEvent); ok {
			switch d.State {
			case "ready":
				a.mcp.set(d.Server, "connected", d.Tools)
			case "failed", "closed":
				a.mcp.set(d.Server, "failed", 0)
			}
		}
		return nil
	}, kernel.WithMaxDepth(0))
	return err
}

// MCP 是各 server 的状态；工具数和「连上了」按会话里注册了的工具算，装配时连上的没有事件。
func (a *Agent) MCP(s *kernel.Session) []MCPStatus { return a.mcp.list(s) }

// ReconnectMCP 照 CC 的 mcp_reconnect，但不等结果：/mcp 跑在会话自己的循环里，等状态事件会把自己卡住。
func (a *Agent) ReconnectMCP(name string) error { return a.mcp.reconnect(config.SanitizeMCPName(name)) }

// SetMCPEnabled 照 CC 的 mcp_toggle：停用撤掉工具并按项目记下，下次启动还停着。
func (a *Agent) SetMCPEnabled(name string, on bool) error {
	return a.mcp.toggle(a.cfg, config.SanitizeMCPName(name), on)
}

// attach 接上 potatOS 的扩展；记了停用的要在装上之前关掉，装的时候才不会去连。
func (s *mcpState) attach(ext *mcp.Extension) {
	s.mu.Lock()
	s.ext = ext
	var off []string
	for name := range s.live {
		if s.byNam[name].Status == "disabled" {
			off = append(off, name)
		}
	}
	s.mu.Unlock()
	for _, name := range off {
		_ = ext.SetEnabled(name, false) // 名字都是交给它的，不会报不认识
	}
}

// usable 照 CC 的 mcp_reconnect 拒绝装配时就挡掉的 server：公司策略、项目里禁用的、不支持的传输。
func (s *mcpState) usable(name string) (*mcp.Extension, MCPStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.byNam[name]
	switch {
	case st == nil:
		return nil, MCPStatus{}, MCPRefusal(fmt.Sprintf("no MCP server named %q", name))
	case !s.live[name] || s.ext == nil:
		return nil, *st, MCPRefusal(fmt.Sprintf("MCP server %q is unavailable: %s", name, st.Reason))
	}
	return s.ext, *st, nil
}

// force 直接改状态：停用的 set 不认，免得断线的事件晚到把它盖掉。
func (s *mcpState) force(name, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.byNam[name]; st != nil {
		st.Status, st.Tools = status, 0
	}
}

func (s *mcpState) reconnect(name string) error {
	ext, st, err := s.usable(name)
	switch {
	case err != nil:
		return err
	case st.Status == "disabled":
		return MCPRefusal(fmt.Sprintf("MCP server %q is disabled; enable it first", name))
	case st.Status == "needs-auth": // 连接卡在等新 token，重连叫不醒它
		return MCPRefusal(fmt.Sprintf("MCP server %q needs authentication; run /mcp login %s", name, name))
	}
	if err := ext.Reconnect(name); err != nil {
		return err
	}
	s.force(name, "pending")
	return nil
}

// toggle 先落盘再启停，记不下就不动；CC 记的停用 glados 只读改不了，启用时照实拒绝。
func (s *mcpState) toggle(cfg *config.Config, name string, on bool) error {
	ext, st, err := s.usable(name)
	if err != nil {
		return err
	}
	if _, claude := cfg.DisabledMCP(); on && slices.ContainsFunc(claude, func(n string) bool { return config.SanitizeMCPName(n) == name }) {
		return MCPRefusal(fmt.Sprintf("MCP server %q is disabled in Claude Code for this project; enable it there", name))
	}
	if err := cfg.SetMCPDisabled(name, !on); err != nil {
		return err
	}
	if on == (st.Status != "disabled") {
		return nil
	}
	if err := ext.SetEnabled(name, on); err != nil {
		return err
	}
	s.force(name, map[bool]string{true: "pending", false: "disabled"}[on])
	return nil
}

func (state *mcpState) list(s *kernel.Session) []MCPStatus {
	counts := map[string]int{}
	if s != nil {
		for _, t := range s.Tools() {
			if rest, ok := strings.CutPrefix(t.Name, "mcp__"); ok {
				name, _, _ := strings.Cut(rest, "__")
				counts[name]++
			}
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	out := make([]MCPStatus, 0, len(state.order))
	for _, n := range state.order {
		st := *state.byNam[n]
		if c := counts[n]; c > 0 && st.Status != "disabled" {
			st.Status, st.Tools = "connected", c
		}
		out = append(out, st)
	}
	return out
}

// PendingProjectMCP 是项目里还没放行也没禁用过的 MCP server，REPL 启动时照 CC 逐个问；公司策略不许的不问。
func PendingProjectMCP(cfg *config.Config) []config.MCPServer {
	policy, err := perm.LoadPolicy(cfg.PolicyPaths)
	if err != nil {
		return nil // 策略读不懂，装配时会拒绝启动
	}
	layered, _ := perm.LoadSettings(settingsFiles(cfg), cfg.Workdir, cfg.Home)
	if layered.MCPAll {
		return nil
	}
	list, _, _ := mcpConfigs(cfg, policy, nil)
	var out []config.MCPServer
	for _, s := range list {
		if s.Scope == "project" && !slices.Contains(layered.MCPEnabled, s.Name) && !slices.Contains(layered.MCPDisabled, s.Name) &&
			policy.CheckMCP(layered.MCP, s.Name, s.MCPCommand(), s.URL, false) == "" {
			out = append(out, s)
		}
	}
	return out
}

// RecordProjectMCP 把选择记进项目本地的 settings（yes / all / no）。
func RecordProjectMCP(cfg *config.Config, name, choice string) error {
	return perm.ApproveProjectMCP(cfg.LocalSettingsPath(), name, choice)
}

// FindMCP 按名字找配置里的 server（名字照 CC 清洗后比），给 glados mcp login 用。
func FindMCP(cfg *config.Config, name string) (config.MCPServer, bool) {
	policy, err := perm.LoadPolicy(cfg.PolicyPaths)
	if err != nil {
		return config.MCPServer{}, false
	}
	list, _, _ := mcpConfigs(cfg, policy, loadPlugins(cfg).mcp)
	i := slices.IndexFunc(list, func(s config.MCPServer) bool { return s.Name == config.SanitizeMCPName(name) })
	if i < 0 {
		return config.MCPServer{}, false
	}
	return list[i], true
}

// mcpCommand 是 /mcp：列出各 server 的状态；/mcp login <名字> 照 CC 在这里开浏览器登录，登好后连接自己带上新 token。
func mcpCommand(cfg *config.Config, state *mcpState) kernel.Command {
	return kernel.Command{Name: "mcp", Description: "Show MCP servers, sign in to one, reconnect it, or turn it on or off", ArgHint: "[login|reconnect|enable|disable <server>]", Busy: kernel.RunNow,
		Run: func(ctx context.Context, cc *kernel.CommandContext) (kernel.CommandResult, error) {
			if name, ok := strings.CutPrefix(strings.TrimSpace(cc.Args()), "login"); ok && strings.TrimSpace(name) != "" {
				name = strings.TrimSpace(name)
				s, found := FindMCP(cfg, name)
				if !found {
					return kernel.CommandResult{}, fmt.Errorf("no MCP server named %q", name)
				}
				cc.Output("Opening the browser to sign in to " + s.Name + "…\n")
				if err := MCPLogin(ctx, cfg, s); err != nil {
					return kernel.CommandResult{}, fmt.Errorf("couldn't complete authentication for %q: %w", s.Name, err)
				}
				return kernel.CommandResult{Text: "Authenticated with " + s.Name + "."}, nil
			}
			if sub, name, _ := strings.Cut(strings.TrimSpace(cc.Args()), " "); strings.TrimSpace(name) != "" {
				name = config.SanitizeMCPName(strings.TrimSpace(name))
				switch sub {
				case "reconnect":
					if err := state.reconnect(name); err != nil {
						return kernel.CommandResult{}, err
					}
					return kernel.CommandResult{Text: "Reconnecting to " + name + "… Run /mcp to see how it went."}, nil
				case "enable", "disable":
					if err := state.toggle(cfg, name, sub == "enable"); err != nil {
						return kernel.CommandResult{}, err
					}
					return kernel.CommandResult{Text: map[string]string{"enable": "Enabled ", "disable": "Disabled "}[sub] + name + "."}, nil
				}
			}
			list := state.list(cc.Session())
			if len(list) == 0 {
				return kernel.CommandResult{Text: "No MCP servers configured."}, nil
			}
			lines := make([]string, len(list))
			for i, st := range list {
				lines[i] = st.Line()
				if st.Tools > 0 {
					lines[i] += fmt.Sprintf(" · %d tools", st.Tools)
				}
			}
			return kernel.CommandResult{Text: strings.Join(lines, "\n")}, nil
		}}
}
