package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMCPConfig(t *testing.T) {
	t.Setenv("MCP_TEST_HOST", "mcp.example.com")
	t.Setenv("ANTHROPIC_API_KEY", "secret")
	list, w := ParseMCPConfig([]byte(`{"mcpServers":{
		"my.server":{"type":"streamable-http","url":"https://${MCP_TEST_HOST}/mcp","headers":{"X-Key":"${ANTHROPIC_API_KEY}","X-Def":"${MCP_TEST_UNSET:-fallback}"}},
		"local":{"command":"npx","args":["-y","${MCP_TEST_UNSET}"],"env":{"K":"${ANTHROPIC_API_KEY}"}},
		"broken":{"url":"https://x.invalid"},
		"`+strings.Repeat("n", 65)+`":{"command":"x"}}}`), "project", "test")
	if len(w) != 2 || len(list) != 2 {
		t.Fatalf("servers %+v warnings %q", list, w)
	}
	local, remote := list[0], list[1]
	if local.Name != "local" || local.Type != "stdio" || local.Args[1] != "${MCP_TEST_UNSET}" || local.Env["K"] != "secret" {
		t.Errorf("stdio: %+v (unset stays as written, a stdio env may use credentials)", local)
	}
	if remote.Name != "my_server" || remote.Type != "http" || remote.URL != "https://mcp.example.com/mcp" || remote.Headers["X-Key"] != "" || remote.Headers["X-Def"] != "fallback" {
		t.Errorf("remote: %+v (credential variables read as empty)", remote)
	}
}

func TestMCPServersPrecedence(t *testing.T) {
	cfg, home := fakeHome(t, true)
	repo := filepath.Join(home, "repo")
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	srv := func(names ...string) string {
		var parts []string
		for _, n := range names {
			parts = append(parts, `"`+n+`":{"command":"`+n+`"}`)
		}
		return `{"mcpServers":{` + strings.Join(parts, ",") + `}}`
	}
	write(filepath.Join(repo, ".glados", "mcp.json"), srv("a", "b"))
	write(filepath.Join(cfg.ConfigDir, "mcp.json"), srv("b", "c"))
	write(filepath.Join(repo, ".mcp.json"), srv("c", "d"))
	write(filepath.Join(home, ".claude.json"), `{"mcpServers":`+srv("e")[len(`{"mcpServers":`):len(srv("e"))-1]+`,"projects":{"`+repo+`":{"mcpServers":{"d":{"command":"local-d"}}}}}`)
	dyn := []MCPServer{{Name: "a", Type: "stdio", Command: "dyn-a", Scope: "dynamic"}}
	list, w := cfg.MCPServers(dyn, false)
	if len(w) > 0 {
		t.Fatal(w)
	}
	got := map[string]string{}
	for _, s := range list {
		got[s.Name] = s.Scope + ":" + s.Command
	}
	want := map[string]string{"a": "dynamic:dyn-a", "b": "project:b", "c": "user:c", "d": "local:local-d", "e": "user:e"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %s, want %s", k, got[k], v)
		}
	}
	if list, _ := cfg.MCPServers(dyn, true); len(list) != 1 {
		t.Errorf("strict: %v", list)
	}
	cfg.ClaudeCompat = false
	if list, _ := cfg.MCPServers(nil, false); len(list) != 3 {
		t.Errorf("without compat only glados's files: %v", list)
	}
}
