package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
)

// MCPServer 是一个 MCP server 的配置，字段照 CC 的 .mcp.json（dev-docs/reminders.md 第 18 条）。
type MCPServer struct {
	Name       string            `json:"-"`
	Type       string            `json:"type"` // stdio / http / sse / ws
	Command    string            `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	URL        string            `json:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	OAuth      *MCPOAuth         `json:"oauth,omitempty"`
	Timeout    int               `json:"timeout,omitempty"`    // 一次调用的超时，毫秒
	Background bool              `json:"background,omitempty"` // 这个服务的工具可以放到后台跑
	Scope      string            `json:"-"`                    // dynamic / managed / project / user / local：项目级的要放行，托管的不过白名单
	Source     string            `json:"-"`
}

// MCPOAuth 是 CC 配置里的 oauth 段：预先注册的客户端和固定的回调端口。
type MCPOAuth struct {
	ClientID     string `json:"clientId,omitempty"`
	CallbackPort int    `json:"callbackPort,omitempty"`
	Scopes       string `json:"scopes,omitempty"`
}

// ParseMCPConfig 读 {"mcpServers": {...}} 这种文件，照 CC 展开变量、清洗名字；有问题的条目跳过并告警，别的照常用。
func ParseMCPConfig(raw []byte, scope, source string) ([]MCPServer, []string) {
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, []string{fmt.Sprintf("%s: %v", source, err)}
	}
	return parseMCPServers(doc.MCPServers, scope, source)
}

func parseMCPServers(entries map[string]json.RawMessage, scope, source string) ([]MCPServer, []string) {
	var out []MCPServer
	var warnings []string
	names := make([]string, 0, len(entries))
	for n := range entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, raw := range names {
		s := MCPServer{Scope: scope, Source: source}
		if err := json.Unmarshal(entries[raw], &s); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: mcp server %q: %v", source, raw, err))
			continue
		}
		s.Name = SanitizeMCPName(raw)
		if len(s.Name) > 64 {
			warnings = append(warnings, fmt.Sprintf("%s: mcp server %q: the name is longer than 64 characters", source, raw))
			continue
		}
		switch s.Type {
		case "":
			if s.URL != "" {
				warnings = append(warnings, fmt.Sprintf("%s: mcp server %q has a url but no type", source, raw)) // CC 把没写 type 的当 stdio，这样的条目是配置错
				continue
			}
			s.Type = "stdio"
		case "streamable-http":
			s.Type = "http"
		}
		if (s.Type == "stdio") != (s.Command != "") {
			warnings = append(warnings, fmt.Sprintf("%s: mcp server %q: a %s server needs %s", source, raw, s.Type, map[bool]string{true: "a command", false: "a url"}[s.Type == "stdio"]))
			continue
		}
		s.expand()
		out = append(out, s)
	}
	return out, warnings
}

var mcpNameBad = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// SanitizeMCPName 照 CC 把 [A-Za-z0-9_-] 以外的字符换成 _，保留大小写。
func SanitizeMCPName(name string) string { return mcpNameBad.ReplaceAllString(name, "_") }

// credentialVars 照 CC：远程 server 的 url 和 headers 里引用这些变量一律当空，项目文件拿不到模型的凭据。
var credentialVars = []string{"GLADOS_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "AWS_BEARER_TOKEN_BEDROCK", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY"}

var varRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// expandVars 照 CC：${VAR} 和 ${VAR:-default}；没设又没默认值的原样留着，设成空串的算设了。
func expandVars(s string, remote bool) string {
	return varRef.ReplaceAllStringFunc(s, func(m string) string {
		sub := varRef.FindStringSubmatch(m)
		if remote && slices.Contains(credentialVars, sub[1]) {
			return ""
		}
		if v, ok := os.LookupEnv(sub[1]); ok {
			return v
		}
		if sub[2] != "" {
			return sub[3]
		}
		return m
	})
}

func (s *MCPServer) expand() {
	remote := s.Type != "stdio"
	s.Command = expandVars(s.Command, false)
	for i, a := range s.Args {
		s.Args[i] = expandVars(a, false)
	}
	for k, v := range s.Env {
		s.Env[k] = expandVars(v, false)
	}
	s.URL = expandVars(s.URL, remote)
	for k, v := range s.Headers {
		s.Headers[k] = expandVars(v, remote)
	}
}

// MCPServers 按优先级合起各处的 MCP 配置，同名的用排前面那条：dynamic 是 --mcp-config 和 App 给的，strict 时只用它们。
func (c *Config) MCPServers(dynamic []MCPServer, strict bool) ([]MCPServer, []string) {
	all := slices.Clone(dynamic)
	var warnings []string
	add := func(path, scope string) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return
		}
		list, w := ParseMCPConfig(raw, scope, path)
		all, warnings = append(all, list...), append(warnings, w...)
	}
	if !strict {
		for _, d := range c.ProjectDirs() {
			add(filepath.Join(d, ".glados", "mcp.json"), "project")
		}
		add(filepath.Join(c.ConfigDir, "mcp.json"), "user")
		if c.ClaudeCompat {
			doc := c.readClaudeJSON()
			for _, key := range []string{c.Workdir, c.ProjectRoot()} {
				list, w := parseMCPServers(doc.Projects[key].MCPServers, "local", c.claudeJSON())
				all, warnings = append(all, list...), append(warnings, w...)
			}
			for _, d := range c.ProjectDirs() {
				add(filepath.Join(d, ".mcp.json"), "project")
			}
			list, w := parseMCPServers(doc.MCPServers, "user", c.claudeJSON())
			all, warnings = append(all, list...), append(warnings, w...)
		}
	}
	var out []MCPServer
	seen := map[string]bool{}
	for _, s := range all {
		if !seen[s.Name] {
			seen[s.Name] = true
			out = append(out, s)
		}
	}
	return out, warnings
}

// ManagedMCPFiles 是公司托管的 managed-mcp.json：glados 自己的一直读，CC 的兼容时读；有一份在，MCP 就只用托管的。
func (c *Config) ManagedMCPFiles() []string {
	var out []string
	switch runtime.GOOS {
	case "darwin":
		out = []string{"/Library/Application Support/GLaDOS/managed-mcp.json"}
	case "linux":
		out = []string{"/etc/glados/managed-mcp.json"}
	case "windows":
		out = []string{`C:\Program Files\GLaDOS\managed-mcp.json`}
	}
	if d := c.ManagedClaude; c.ClaudeCompat && d != "" {
		out = append(out, filepath.Join(d, "managed-mcp.json"))
	}
	return out
}

type claudeJSONDoc struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
	Projects   map[string]struct {
		Accepted    bool                       `json:"hasTrustDialogAccepted"`
		MCPServers  map[string]json.RawMessage `json:"mcpServers"`
		DisabledMCP []string                   `json:"disabledMcpServers"`
	} `json:"projects"`
}

func (c *Config) readClaudeJSON() claudeJSONDoc {
	var doc claudeJSONDoc
	if b, err := os.ReadFile(c.claudeJSON()); err == nil {
		_ = json.Unmarshal(b, &doc) // 读不懂就当没有，CC 自己会报
	}
	return doc
}

// projectsFile 照 CC .claude.json 的 projects 段按项目根记状态，CC 的那份 glados 只读不写。
func (c *Config) projectsFile() string { return filepath.Join(c.ConfigDir, "projects.json") }

func (c *Config) readProjects() (map[string]map[string]json.RawMessage, error) {
	doc := map[string]map[string]json.RawMessage{}
	b, err := os.ReadFile(c.projectsFile())
	if os.IsNotExist(err) {
		return doc, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s: %v", c.projectsFile(), err)
	}
	return doc, nil
}

// DisabledMCP 是这个项目里手动停用的 MCP server：own 是 glados 记的，claude 是兼容时 CC 记的。
func (c *Config) DisabledMCP() (own, claude []string) {
	if doc, err := c.readProjects(); err == nil {
		_ = json.Unmarshal(doc[c.ProjectRoot()]["disabledMcpServers"], &own) // 坏了当没停用，写的时候会报错而不是盖掉
	}
	if c.ClaudeCompat {
		claude = c.readClaudeJSON().Projects[c.ProjectRoot()].DisabledMCP
	}
	return own, claude
}

// SetMCPDisabled 照 CC 的 disabledMcpServers 记下或去掉一个停用的 server，同一份文件里别的字段原样留着。
func (c *Config) SetMCPDisabled(name string, off bool) error {
	doc, err := c.readProjects()
	if err != nil {
		return err
	}
	root := c.ProjectRoot()
	proj := doc[root]
	if proj == nil {
		proj = map[string]json.RawMessage{}
	}
	var list []string
	_ = json.Unmarshal(proj["disabledMcpServers"], &list)
	if slices.Contains(list, name) == off {
		return nil
	}
	if off {
		list = append(list, name)
	} else {
		list = slices.DeleteFunc(list, func(n string) bool { return n == name })
	}
	if proj["disabledMcpServers"], err = json.Marshal(list); err != nil {
		return err
	}
	doc[root] = proj
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.ConfigDir, 0o700); err != nil {
		return err
	}
	tmp := c.projectsFile() + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.projectsFile())
}

// MCPCommand 是 stdio server 的命令和参数，公司策略的 serverCommand 按它比。
func (s MCPServer) MCPCommand() []string {
	if s.Type != "stdio" {
		return nil
	}
	return append([]string{s.Command}, s.Args...)
}

// MCPFile 是 glados mcp add / remove 写的那份配置：user 是配置目录里的，project 是 cwd 下 .glados/ 里的，和读的时候一样。
func (c *Config) MCPFile(scope string) (string, error) {
	switch scope {
	case "user":
		return filepath.Join(c.ConfigDir, "mcp.json"), nil
	case "project":
		return filepath.Join(c.Workdir, ".glados", "mcp.json"), nil
	}
	return "", fmt.Errorf("unknown scope %q (want user or project)", scope)
}

// HasMCPServer 是这份配置里有没有这个名字。
func HasMCPServer(path, name string) bool {
	_, servers, err := readMCPFile(path)
	_, ok := servers[name]
	return err == nil && ok
}

// AddMCPServer 把一个 server 写进 path，校验的规矩和读配置时一样；重名、sse / ws 都报错。
func AddMCPServer(path, name string, entry json.RawMessage) error {
	list, warnings := parseMCPServers(map[string]json.RawMessage{name: entry}, "user", path)
	if len(warnings) > 0 {
		return fmt.Errorf("%s", warnings[0])
	}
	if len(list) != 1 {
		return fmt.Errorf("mcp server %q is not usable", name)
	}
	if t := list[0].Type; t != "stdio" && t != "http" {
		return fmt.Errorf("transport %s is not supported; use stdio or http", t)
	}
	if list[0].Type == "http" && list[0].URL == "" {
		return fmt.Errorf("mcp server %q: an http server needs a url", name)
	}
	doc, servers, err := readMCPFile(path)
	if err != nil {
		return err
	}
	if _, ok := servers[name]; ok {
		return fmt.Errorf("MCP server %s already exists in %s", name, path)
	}
	servers[name] = entry
	return writeMCPFile(path, doc, servers)
}

// RemoveMCPServer 从 path 里删掉这个名字；没有回 false。
func RemoveMCPServer(path, name string) (bool, error) {
	doc, servers, err := readMCPFile(path)
	if err != nil {
		return false, err
	}
	if _, ok := servers[name]; !ok {
		return false, nil
	}
	delete(servers, name)
	return true, writeMCPFile(path, doc, servers)
}

// readMCPFile 读出整份文件和其中的 mcpServers；文件不存在当空的，别的字段原样留着。
func readMCPFile(path string) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	doc, servers := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return doc, servers, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("%s: %v", path, err)
	}
	if s, ok := doc["mcpServers"]; ok {
		if err := json.Unmarshal(s, &servers); err != nil {
			return nil, nil, fmt.Errorf("%s: mcpServers: %v", path, err)
		}
	}
	return doc, servers, nil
}

// writeMCPFile 先写临时文件再改名；新建的用 0600，里面常有 token。
func writeMCPFile(path string, doc, servers map[string]json.RawMessage) error {
	s, err := json.Marshal(servers)
	if err != nil {
		return err
	}
	doc["mcpServers"] = s
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
