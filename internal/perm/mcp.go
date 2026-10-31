package perm

import (
	"net/url"
	"slices"
	"strings"
)

// MCPRule 是 allowedMcpServers / deniedMcpServers 的一条，照 CC 只有一个键：名字、命令或地址。
type MCPRule struct {
	ServerName    string   `json:"serverName,omitempty"`
	ServerCommand []string `json:"serverCommand,omitempty"`
	ServerURL     string   `json:"serverUrl,omitempty"`
}

// MCPLists 是合起来的白名单和黑名单；AllowSet 为假时白名单不管事（CC：没设是都许，设成空表是都不许）。
type MCPLists struct {
	Allowed  []MCPRule
	AllowSet bool
	Denied   []MCPRule
}

func (l *MCPLists) add(s settings) {
	if s.AllowedMcpServers != nil {
		l.AllowSet = true
		l.Allowed = append(l.Allowed, *s.AllowedMcpServers...)
	}
	l.Denied = append(l.Denied, s.DeniedMcpServers...)
}

// CheckMCP 照 CC 先查黑名单再查白名单，回空串表示放行：own 是各层 settings 合起来的名单，command 是 stdio server 的命令和参数，rawURL 是远程 server 的地址；托管的 server 不过白名单。
func (p *Policy) CheckMCP(own MCPLists, name string, command []string, rawURL string, skipAllow bool) string {
	managed := p.MCP
	for _, r := range append(slices.Clone(managed.Denied), own.Denied...) {
		if r.matches(name, command, rawURL) {
			return "blocked by your organization's MCP policy"
		}
	}
	allow := managed
	if !p.MCPOnly {
		allow.Allowed = append(slices.Clone(managed.Allowed), own.Allowed...)
		allow.AllowSet = managed.AllowSet || own.AllowSet
	}
	if skipAllow || !allow.AllowSet {
		return ""
	}
	// 照 CC：远程 server 有 serverUrl 条目时只按地址认，stdio 有 serverCommand 条目时只按命令认，名字匹配只在没有这类条目时才算。
	byURL := slices.ContainsFunc(allow.Allowed, func(r MCPRule) bool { return r.ServerURL != "" })
	byCmd := slices.ContainsFunc(allow.Allowed, func(r MCPRule) bool { return len(r.ServerCommand) > 0 })
	for _, r := range allow.Allowed {
		switch {
		case r.ServerURL != "" && rawURL != "" && urlMatches(r.ServerURL, rawURL):
			return ""
		case len(r.ServerCommand) > 0 && command != nil && slices.Equal(r.ServerCommand, command):
			return ""
		case r.ServerName != "" && r.ServerName == name && (rawURL != "" && !byURL || command != nil && !byCmd):
			return ""
		}
	}
	return "not allowed by your organization's MCP policy"
}

func (r MCPRule) matches(name string, command []string, rawURL string) bool {
	switch {
	case r.ServerName != "":
		return r.ServerName == name
	case len(r.ServerCommand) > 0:
		return command != nil && slices.Equal(r.ServerCommand, command)
	case r.ServerURL != "":
		return rawURL != "" && urlMatches(r.ServerURL, rawURL)
	}
	return false
}

// urlMatches 照 CC 的 serverUrl：* 通配，主机不分大小写；没写端口时，主机里没有 * 只认默认端口，有 * 认所有端口；没写路径认所有路径。
func urlMatches(pattern, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	scheme, rest, ok := strings.Cut(pattern, "://")
	if !ok {
		return false
	}
	hostPort, pathPat, hasPath := strings.Cut(rest, "/")
	host, port := hostPort, ""
	if i := strings.LastIndex(hostPort, ":"); i >= 0 && !strings.Contains(hostPort[i:], "]") {
		host, port = hostPort[:i], hostPort[i+1:]
	}
	if !glob(scheme, u.Scheme) || !glob(strings.ToLower(strings.TrimSuffix(host, ".")), strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))) {
		return false
	}
	gotPort := u.Port()
	if gotPort == "" {
		gotPort = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	switch {
	case port == "" && strings.Contains(host, "*"):
	case port == "":
		if gotPort != map[string]string{"https": "443", "http": "80"}[u.Scheme] {
			return false
		}
	case !glob(port, gotPort):
		return false
	}
	if !hasPath {
		return true
	}
	return glob("/"+pathPat, u.EscapedPath()) || glob("/"+pathPat, u.EscapedPath()+"/")
}

// glob 只认 *，可以跨 / 匹配。
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}
