package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseMCPConfig(t *testing.T) {
	t.Setenv("MCP_TEST_HOST", "mcp.example.com")
	t.Setenv("ANTHROPIC_API_KEY", "secret")
	list, w := ParseMCPConfig([]byte(`{"mcpServers":{
		"my.server":{"type":"streamable-http","url":"https://${MCP_TEST_HOST}/mcp","headers":{"X-Key":"${ANTHROPIC_API_KEY}","X-Def":"${MCP_TEST_UNSET:-fallback}"}},
		"local":{"command":"npx","args":["-y","${MCP_TEST_UNSET}"],"env":{"K":"${ANTHROPIC_API_KEY}"},"background":true},
		"broken":{"url":"https://x.invalid"},
		"`+strings.Repeat("n", 65)+`":{"command":"x"}}}`), "project", "test")
	if len(w) != 2 || len(list) != 2 {
		t.Fatalf("servers %+v warnings %q", list, w)
	}
	local, remote := list[0], list[1]
	if local.Name != "local" || local.Type != "stdio" || local.Args[1] != "${MCP_TEST_UNSET}" || local.Env["K"] != "secret" || !local.Background || remote.Background {
		t.Errorf("stdio: %+v (unset stays as written, a stdio env may use credentials; background %v / %v)", local, local.Background, remote.Background)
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

// glados mcp add / remove 写的文件：别的字段原样留着，重名、sse、http 没地址都拒；新建的文件是 0600。
func TestEditMCPFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "mcp.json")
	if err := AddMCPServer(path, "db", json.RawMessage(`{"type":"stdio","command":"db-mcp","env":{"K":"v"}}`)); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("new file mode %v %v", st, err)
	}
	raw, _ := os.ReadFile(path)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	doc["other"] = "kept"
	raw, _ = json.Marshal(doc)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct{ name, entry string }{
		{"db", `{"type":"stdio","command":"x"}`},
		{"s", `{"type":"sse","url":"https://x"}`},
		{"h", `{"type":"http"}`},
		{"c", `{"type":"stdio"}`},
	} {
		if err := AddMCPServer(path, bad.name, json.RawMessage(bad.entry)); err == nil {
			t.Errorf("%s %s should be refused", bad.name, bad.entry)
		}
	}
	if err := AddMCPServer(path, "gh", json.RawMessage(`{"type":"http","url":"https://x/mcp"}`)); err != nil {
		t.Fatal(err)
	}
	if !HasMCPServer(path, "db") || !HasMCPServer(path, "gh") {
		t.Error("both servers should be there")
	}
	if ok, err := RemoveMCPServer(path, "db"); !ok || err != nil {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if ok, _ := RemoveMCPServer(path, "db"); ok {
		t.Error("removing twice should report not found")
	}
	raw, _ = os.ReadFile(path)
	if !strings.Contains(string(raw), `"other": "kept"`) || strings.Contains(string(raw), "db-mcp") || !HasMCPServer(path, "gh") {
		t.Errorf("file after remove: %s", raw)
	}
	list, warnings := ParseMCPConfig(raw, "user", path)
	if len(warnings) > 0 || len(list) != 1 || list[0].URL != "https://x/mcp" {
		t.Errorf("re-read: %+v %v", list, warnings)
	}
}

// 停用照 CC 按项目根记：别的项目和别的字段不动，兼容时也读出 CC 记的，坏文件报错而不是盖掉。
func TestDisabledMCP(t *testing.T) {
	cfg, home := fakeHome(t, true)
	repo := filepath.Join(home, "repo")
	file := filepath.Join(cfg.ConfigDir, "projects.json")
	if err := os.MkdirAll(cfg.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"`+repo+`":{"other":1},"/elsewhere":{"disabledMcpServers":["x"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"projects":{"`+repo+`":{"disabledMcpServers":["from-cc"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		off  bool
	}{{"a", true}, {"b", true}, {"a", true}, {"a", false}} {
		if err := cfg.SetMCPDisabled(step.name, step.off); err != nil {
			t.Fatal(err)
		}
	}
	own, claude := cfg.DisabledMCP()
	if !slices.Equal(own, []string{"b"}) || !slices.Equal(claude, []string{"from-cc"}) {
		t.Errorf("own %q claude %q", own, claude)
	}
	var doc map[string]map[string]any
	raw, _ := os.ReadFile(file)
	if err := json.Unmarshal(raw, &doc); err != nil || doc[repo]["other"] != 1.0 || doc["/elsewhere"]["disabledMcpServers"] == nil {
		t.Errorf("other entries changed: %s", raw)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	plain := *cfg
	plain.ClaudeCompat = false
	if _, claude := plain.DisabledMCP(); claude != nil {
		t.Errorf("read Claude Code's list outside compat mode: %q", claude)
	}
	if err := os.WriteFile(file, []byte(`{bad`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetMCPDisabled("c", true); err == nil {
		t.Error("a broken projects.json was overwritten")
	}
}
