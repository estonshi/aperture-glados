package main

import (
	"encoding/json"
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
