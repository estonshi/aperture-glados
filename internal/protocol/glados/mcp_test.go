package glados

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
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

// appMCP 转发的条目要留住 background 和 timeout，否则 App 通过 session/open 下发的服务开不了后台、也没有超时。
func TestAppMCPForwardsBackgroundAndTimeout(t *testing.T) {
	out, err := appMCP([]json.RawMessage{
		json.RawMessage(`{"transport":"http","name":"bg","url":"https://mcp.example.com/mcp","background":true,"timeout":60000}`),
		json.RawMessage(`{"transport":"stdio","name":"plain","command":"npx","args":["-y","x"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	bg, plain := doc.MCPServers["bg"], doc.MCPServers["plain"]
	if bg["background"] != true || bg["timeout"] != 60000.0 {
		t.Errorf("bg entry %v, want background true and timeout 60000", bg)
	}
	if _, ok := plain["background"]; ok {
		t.Errorf("plain entry got background: %v", plain)
	}
	if _, ok := plain["timeout"]; ok {
		t.Errorf("plain entry got timeout: %v", plain)
	}
}

// slowMCPHTTP 是只有 slow 工具的 HTTP MCP server：记下收到的参数并发到 started，等 release 或 ctx 取消才返回。
func slowMCPHTTP(t *testing.T, started chan<- map[string]any, release <-chan struct{}, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	s := sdk.NewServer(&sdk.Implementation{Name: "slow", Version: "1"}, nil)
	s.AddTool(&sdk.Tool{Name: "slow", Description: "Runs slowly.", InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`)},
		func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			calls.Add(1)
			var args map[string]any
			_ = json.Unmarshal(req.Params.Arguments, &args)
			started <- args
			select {
			case <-release:
				text, _ := args["text"].(string)
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "slow done: " + text}}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	srv := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil))
	t.Cleanup(srv.Close)
	return srv
}

func recvStarted(t *testing.T, started <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case a := <-started:
		return a
	case <-time.After(10 * time.Second):
		t.Fatal("the MCP tool did not start")
		return nil
	}
}

func nonTitleRequests(model *fakemodel.Model) []string {
	var out []string
	for _, body := range model.Requests() {
		if !strings.Contains(body, "Write a title for this conversation") {
			out = append(out, body)
		}
	}
	return out
}

func anyRequestContains(model *fakemodel.Model, substr string) bool {
	for _, body := range nonTitleRequests(model) {
		if strings.Contains(body, substr) {
			return true
		}
	}
	return false
}

// App 通过 session/open 下发的 background:true 服务，default 模式：先确认，放行后才进后台，跑完另起一轮把结果交给模型。
func TestAppMCPBackgroundApproval(t *testing.T) {
	started := make(chan map[string]any, 4)
	release := make(chan struct{})
	var once sync.Once
	closeRelease := func() { once.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)
	var calls atomic.Int32
	mcpSrv := slowMCPHTTP(t, started, release, &calls)
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Tool: "mcp__bg__slow", In: `{"text":"approved","run_in_background":true}`},
		{Text: "turn one done"},
		{Text: "bg handled"},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h.call("initialize", map[string]any{"protocolVersion": 1}); e != nil {
		t.Fatal(e)
	}
	servers := []map[string]any{{"transport": "http", "name": "bg", "url": mcpSrv.URL, "background": true, "timeout": 60000}}
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"mcpServers": servers, "promptSuggestions": false})); e != nil {
		t.Fatal(e)
	}
	if _, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "go"}); e != nil {
		t.Fatal(e)
	}
	perm := h.waitEvent("permission_request")
	if perm["toolName"] != "mcp__bg__slow" {
		t.Fatalf("permission_request %v", perm)
	}
	select {
	case a := <-started:
		t.Fatalf("the tool ran before approval: %v", a)
	default:
	}
	if _, e := h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}}); e != nil {
		t.Fatal(e)
	}
	if done := h.waitEvent("done"); done["stopReason"] != "end_turn" {
		t.Errorf("done %v", done)
	}
	args := recvStarted(t, started)
	if args["text"] != "approved" {
		t.Errorf("tool args %v", args)
	}
	if _, ok := args["run_in_background"]; ok {
		t.Errorf("run_in_background reached the MCP server: %v", args)
	}
	if _, ok := args["background"]; ok {
		t.Errorf("background switch reached the MCP server: %v", args)
	}
	if !anyRequestContains(model, "started in the background") {
		t.Errorf("the model did not get the immediate background start: %v", nonTitleRequests(model))
	}
	if anyRequestContains(model, "slow done: approved") {
		t.Errorf("the background result arrived before the task finished")
	}
	closeRelease()
	h.waitEvent("done")
	if !anyRequestContains(model, "slow done: approved") {
		t.Errorf("the extra turn did not get the background result: %v", nonTitleRequests(model))
	}
	if calls.Load() != 1 {
		t.Errorf("the tool ran %d times, want 1", calls.Load())
	}
	h.call("session/close", map[string]any{})
	<-h.done
}

// default 模式下的前台调用：未审批前不能转后台，放行并开始跑后宿主转后台不重跑，跑完另起一轮把结果交给模型。
func TestAppMCPToBackgroundAfterApproval(t *testing.T) {
	started := make(chan map[string]any, 4)
	release := make(chan struct{})
	var once sync.Once
	closeRelease := func() { once.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)
	var calls atomic.Int32
	mcpSrv := slowMCPHTTP(t, started, release, &calls)
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{
		{Tool: "mcp__bg__slow", In: `{"text":"moved"}`},
		{Text: "turn after move"},
		{Text: "moved handled"},
	}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h.call("initialize", map[string]any{"protocolVersion": 1}); e != nil {
		t.Fatal(e)
	}
	servers := []map[string]any{{"transport": "http", "name": "bg", "url": mcpSrv.URL, "background": true}}
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"mcpServers": servers, "promptSuggestions": false})); e != nil {
		t.Fatal(e)
	}
	if _, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "go"}); e != nil {
		t.Fatal(e)
	}
	perm := h.waitEvent("permission_request")
	callID, _ := perm["toolCallId"].(string)
	if callID == "" || perm["toolName"] != "mcp__bg__slow" {
		t.Fatalf("permission_request %v", perm)
	}
	if res, _ := h.call("session/toBackground", map[string]any{"toolCallId": callID}); res["backgrounded"] != false {
		t.Errorf("an unapproved call was moved to background: %v", res)
	}
	if _, e := h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}}); e != nil {
		t.Fatal(e)
	}
	if args := recvStarted(t, started); args["text"] != "moved" {
		t.Fatalf("tool args %v", args)
	}
	if res, e := h.call("session/toBackground", map[string]any{"toolCallId": callID}); e != nil || res["backgrounded"] != true {
		t.Fatalf("session/toBackground: %v %v", res, e)
	}
	if done := h.waitEvent("done"); done["stopReason"] != "end_turn" {
		t.Errorf("done %v", done)
	}
	if !anyRequestContains(model, "continues in the background") {
		t.Errorf("the model did not get the moved-call result: %v", nonTitleRequests(model))
	}
	if anyRequestContains(model, "slow done: moved") {
		t.Errorf("the background result arrived before the task finished")
	}
	closeRelease()
	h.waitEvent("done")
	if !anyRequestContains(model, "slow done: moved") {
		t.Errorf("the extra turn did not get the moved result: %v", nonTitleRequests(model))
	}
	if calls.Load() != 1 {
		t.Errorf("the moved tool ran %d times, want 1", calls.Load())
	}
	h.call("session/close", map[string]any{})
	<-h.done
}
