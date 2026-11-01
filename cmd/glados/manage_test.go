package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 管理命令的参数照 claude：长短写法、--x=值、可重复、-- 后面原样是命令；通用参数照旧生效。
func TestParseSubAndMCPEntry(t *testing.T) {
	flags := []subFlag{{[]string{"--transport", "-t"}, true}, {[]string{"--env", "-e"}, true}, {[]string{"--header", "-H"}, true}, scopeFlag}
	a, err := parseSub([]string{"db", "-e", "A=1", "--env=B=2", "-s", "project", "--cwd", "/tmp", "--", "npx", "-y", "pkg"}, flags)
	if err != nil {
		t.Fatal(err)
	}
	if a.one("--scope") != "project" || len(a.vals["--env"]) != 2 || a.o.flags.Workdir != "/tmp" {
		t.Errorf("parsed %+v %+v", a.vals, a.o.flags)
	}
	raw, err := mcpEntry(a)
	if err != nil {
		t.Fatal(err)
	}
	var e struct {
		Type, Command string
		Args          []string
		Env           map[string]string
	}
	_ = json.Unmarshal(raw, &e)
	if e.Type != "stdio" || e.Command != "npx" || len(e.Args) != 2 || e.Env["A"] != "1" || e.Env["B"] != "2" {
		t.Errorf("stdio entry %s", raw)
	}

	a, _ = parseSub([]string{"-t", "http", "gh", "https://x/mcp", "-H", "Authorization: Bearer k"}, flags)
	raw, err = mcpEntry(a)
	if err != nil || string(raw) != `{"headers":{"Authorization":"Bearer k"},"type":"http","url":"https://x/mcp"}` {
		t.Errorf("http entry %s %v", raw, err)
	}
	for _, bad := range [][]string{
		{"-t", "http", "gh", "https://x", "-e", "A=1"},
		{"db", "cmd", "-H", "X: y"},
		{"db", "cmd", "-e", "noequals"},
		{"-t", "sse", "s", "https://x"},
	} {
		a, _ := parseSub(bad, flags)
		if _, err := mcpEntry(a); err == nil {
			t.Errorf("%v should be refused", bad)
		}
	}
	if _, err := parseSub([]string{"--nope"}, flags); err == nil {
		t.Error("unknown options should be refused")
	}
}

// glados plugin marketplace / install / uninstall 的 --json 输出是 App 要解析的：成功带 outcome ok，失败带 failureCode，空字段不出现。
func TestPluginMarketCommands(t *testing.T) {
	dir, cwd, cfgDir := t.TempDir(), t.TempDir(), t.TempDir()
	files := map[string]string{
		".claude-plugin/marketplace.json": `{"name":"mine","plugins":[{"name":"p","description":"d","source":"./p"}]}`,
		"p/.claude-plugin/plugin.json":    `{"name":"p","version":"1.0.0"}`,
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (int, string) {
		var out, errb strings.Builder
		code := runPlugin(append(args, "--cwd", cwd, "--config-dir", cfgDir), &out, &errb)
		return code, out.String()
	}
	if code, out := run("marketplace", "add", dir); code != 0 || !strings.Contains(out, "Added marketplace mine") {
		t.Fatalf("add %d %s", code, out)
	}
	if code, out := run("marketplace", "list", "--json"); code != 0 || strings.Contains(out, `"repo"`) || !strings.Contains(out, `"path":"`+dir+`"`) {
		t.Errorf("list %d %s", code, out)
	}
	if code, out := run("list", "--available", "--json"); code != 0 || !strings.Contains(out, `"available":[{"pluginId":"p@mine"`) {
		t.Errorf("available %d %s", code, out)
	}
	if code, out := run("install", "p", "--json"); code != 0 || !strings.HasPrefix(out, `{"outcome":"ok","id":"p@mine","scope":"user","version":"1.0.0"`) {
		t.Errorf("install %d %s", code, out)
	}
	if code, out := run("install", "q@mine", "--json"); code != 1 || !strings.Contains(out, `"failureCode":"not_found"`) {
		t.Errorf("missing %d %s", code, out)
	}
	if code, out := run("uninstall", "p@mine"); code != 0 || !strings.Contains(out, "Uninstalled p@mine (user scope)") {
		t.Errorf("uninstall %d %s", code, out)
	}
}
