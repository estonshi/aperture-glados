package perm

import "testing"

func TestURLMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, url string
		ok           bool
	}{
		{"https://mcp.example.com/*", "https://mcp.example.com/api", true},
		{"https://mcp.example.com/*", "https://mcp.example.com", true},
		{"https://mcp.example.com", "https://MCP.example.com/x/y", true},
		{"https://mcp.example.com/*", "https://mcp.example.com:8443/api", false},
		{"https://mcp.example.com:*/*", "https://mcp.example.com:8443/api", true},
		{"https://*.example.com/*", "https://a.example.com:9000/mcp", true},
		{"https://*.example.com/*", "https://example.org/mcp", false},
		{"*://mcp.example.com/*", "http://mcp.example.com/x", true},
		{"http://localhost:*/*", "http://localhost:3000/mcp", true},
		{"https://mcp.example.com/api/*", "https://mcp.example.com/other", false},
	} {
		if got := urlMatches(c.pattern, c.url); got != c.ok {
			t.Errorf("%s ~ %s = %v", c.pattern, c.url, got)
		}
	}
}

func TestCheckMCP(t *testing.T) {
	allowed := []MCPRule{{ServerURL: "https://*.good.com/*"}, {ServerName: "named"}}
	p := &Policy{MCP: MCPLists{Allowed: allowed, AllowSet: true, Denied: []MCPRule{{ServerName: "evil"}}}}
	cases := []struct {
		name      string
		cmd       []string
		url       string
		skipAllow bool
		ok        bool
	}{
		{"x", nil, "https://mcp.good.com/mcp", false, true},
		{"x", nil, "https://bad.com/mcp", false, false},
		{"named", nil, "https://bad.com/mcp", false, false}, // 有 serverUrl 条目时远程 server 只按地址认
		{"named", []string{"npx", "srv"}, "", false, true},  // 没有 serverCommand 条目，stdio 按名字认
		{"evil", nil, "https://mcp.good.com/mcp", true, false},
		{"other", []string{"x"}, "", true, true}, // 托管的不过白名单
	}
	for _, c := range cases {
		if got := p.CheckMCP(MCPLists{}, c.name, c.cmd, c.url, c.skipAllow) == ""; got != c.ok {
			t.Errorf("%+v: allowed=%v", c, got)
		}
	}
	empty := []MCPRule{}
	user := MCPLists{Allowed: []MCPRule{{ServerName: "mine"}}, AllowSet: true}
	if (&Policy{}).CheckMCP(user, "mine", []string{"x"}, "", false) != "" || (&Policy{}).CheckMCP(user, "other", []string{"x"}, "", false) == "" {
		t.Error("a user's own allowlist applies without a managed one")
	}
	locked := &Policy{MCP: MCPLists{Allowed: empty, AllowSet: true}, MCPOnly: true}
	if locked.CheckMCP(user, "mine", []string{"x"}, "", false) == "" {
		t.Error("allowManagedMcpServersOnly with an empty list blocks everything")
	}
}
