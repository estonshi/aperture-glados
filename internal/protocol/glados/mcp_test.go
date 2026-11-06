package glados

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// App 传来的 mcpServers 连上后，工具数和状态出现在 session/info，prompt 出现在命令列表里；sse 的标成失败。
func TestAppMCPServers(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo", Description: "Echo."}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil, nil
	})
	s.AddPrompt(&sdk.Prompt{Name: "greet", Description: "Greet"}, func(context.Context, *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		return &sdk.GetPromptResult{Messages: []*sdk.PromptMessage{{Role: "user", Content: &sdk.TextContent{Text: "hello"}}}}, nil
	})
	mcpSrv := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil))
	defer mcpSrv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	servers := []map[string]any{{"transport": "http", "name": "tools", "url": mcpSrv.URL}, {"transport": "sse", "name": "old", "url": "https://x.invalid/sse"}}
	if _, e := h.call("session/open", testOpen(work, confDir, "http://127.0.0.1:1", map[string]any{"mcpServers": servers, "promptSuggestions": false})); e != nil {
		t.Fatal(e)
	}
	cmds := h.waitEvent("commands")["commands"].([]any)
	found := false
	for _, c := range cmds {
		found = found || c.(map[string]any)["name"] == "mcp__tools__greet"
	}
	if !found {
		t.Errorf("the MCP prompt is not in the commands: %v", cmds)
	}
	res, e := h.call("session/info", map[string]any{})
	if e != nil {
		t.Fatal(e)
	}
	got := map[string]map[string]any{}
	for _, m := range res["mcp"].([]any) {
		got[m.(map[string]any)["name"].(string)] = m.(map[string]any)
	}
	if got["tools"]["status"] != "connected" || got["tools"]["tools"] != 1.0 || got["old"]["status"] != "failed" {
		t.Errorf("mcp in info: %v", res["mcp"])
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// App 停用一个 MCP server：命令列表随之撤掉它的 prompt，状态是 disabled，重连被拒；再启用就回来，记录也去掉。
func TestAppMCPControl(t *testing.T) {
	s := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "1"}, nil)
	s.AddPrompt(&sdk.Prompt{Name: "greet", Description: "Greet"}, func(context.Context, *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		return &sdk.GetPromptResult{Messages: []*sdk.PromptMessage{{Role: "user", Content: &sdk.TextContent{Text: "hello"}}}}, nil
	})
	mcpSrv := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil))
	defer mcpSrv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	servers := []map[string]any{{"transport": "http", "name": "tools", "url": mcpSrv.URL}}
	if _, e := h.call("session/open", testOpen(work, confDir, "http://127.0.0.1:1", map[string]any{"mcpServers": servers, "promptSuggestions": false})); e != nil {
		t.Fatal(e)
	}
	waitGreet := func(want bool) {
		t.Helper()
		for range 10 {
			found := false
			for _, c := range h.waitEvent("commands")["commands"].([]any) {
				found = found || c.(map[string]any)["name"] == "mcp__tools__greet"
			}
			if found == want {
				return
			}
		}
		t.Fatalf("no commands event with greet=%v", want)
	}
	waitGreet(true)
	if _, e := h.call("session/mcpToggle", map[string]any{"serverName": "tools", "enabled": false}); e != nil {
		t.Fatal(e)
	}
	waitGreet(false)
	res, _ := h.call("session/info", map[string]any{})
	if m := res["mcp"].([]any)[0].(map[string]any); m["status"] != "disabled" {
		t.Errorf("mcp in info: %v", m)
	}
	for _, bad := range []struct {
		method string
		params map[string]any
	}{
		{"session/mcpReconnect", map[string]any{"serverName": "tools"}},
		{"session/mcpReconnect", map[string]any{"serverName": "nope"}},
		{"session/mcpToggle", map[string]any{"serverName": "tools"}},
	} {
		if _, e := h.call(bad.method, bad.params); e == nil || e["code"] != -32602.0 {
			t.Errorf("%s %v: %v", bad.method, bad.params, e)
		}
	}
	if _, e := h.call("session/mcpToggle", map[string]any{"serverName": "tools", "enabled": true}); e != nil {
		t.Fatal(e)
	}
	waitGreet(true)
	if raw, _ := os.ReadFile(filepath.Join(confDir, "projects.json")); !strings.Contains(string(raw), `"disabledMcpServers": []`) {
		t.Errorf("projects.json %s", raw)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}
