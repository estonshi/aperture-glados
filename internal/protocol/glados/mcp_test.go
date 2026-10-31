package glados

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	h := startHost(t, map[string]string{"ANTHROPIC_API_KEY": "test"})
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
