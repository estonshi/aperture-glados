package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/ext/mcp"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/estonshi/aperture-glados/internal/config"
)

// fakeMCP 是一个 HTTP 的 MCP server，有 echo 工具和 greet prompt；token 非空时要 Bearer token，并且带一个能走完的 OAuth 授权服务器。
func fakeMCP(t *testing.T, token string) *httptest.Server {
	t.Helper()
	s := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "echo", Description: "Echo the text."}, func(_ context.Context, _ *sdk.CallToolRequest, in struct {
		Text string `json:"text"`
	}) (*sdk.CallToolResult, any, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "echo: " + in.Text}}}, nil, nil
	})
	s.AddPrompt(&sdk.Prompt{Name: "greet", Description: "Greet someone", Arguments: []*sdk.PromptArgument{{Name: "who", Required: true}}},
		func(_ context.Context, req *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
			return &sdk.GetPromptResult{Messages: []*sdk.PromptMessage{{Role: "user", Content: &sdk.TextContent{Text: "Say hello to " + req.Params.Arguments["who"]}}}}, nil
		})
	mcpHandler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil)
	mux := http.NewServeMux()
	var srv *httptest.Server
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource/mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token",
			"registration_endpoint": srv.URL + "/register", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		m["client_id"] = "cid"
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, m)
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=abc&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": 3600, "refresh_token": "r1"})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func mcpConfig(t *testing.T, cfg *config.Config, servers string) {
	t.Helper()
	list, w := config.ParseMCPConfig([]byte(`{"mcpServers":{`+servers+`}}`), "dynamic", "test")
	if len(w) > 0 {
		t.Fatal(w)
	}
	cfg.MCPDynamic = list
}

func buildMCP(t *testing.T, cfg *config.Config, sp provider.Provider) (*Agent, *kernel.Session) {
	t.Helper()
	ctx := context.Background()
	ag, err := Build(cfg, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ag.Close(ctx) })
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ag, sess
}

func statusOf(ag *Agent, sess *kernel.Session, name string) MCPStatus {
	for _, st := range ag.MCP(sess) {
		if st.Name == name {
			return st
		}
	}
	return MCPStatus{}
}

// 模型调到 MCP 工具，server 的 prompt 成了 /mcp__名字__prompt；公司策略禁掉的、项目里禁用的、sse 的不装。
func TestMCPTools(t *testing.T) {
	srv := fakeMCP(t, "")
	cfg := testConfig(t)
	cfg.PermissionMode = "bypassPermissions"
	mcpConfig(t, cfg, `"lo.cal":{"type":"http","url":"`+srv.URL+`/mcp"},"old":{"type":"sse","url":"https://x.invalid/sse"},"blocked":{"type":"http","url":"`+srv.URL+`/mcp"}`)
	writeFiles(t, cfg.Workdir, map[string]string{
		".glados/mcp.json":            `{"mcpServers":{"proj":{"command":"definitely-not-a-command"}}}`,
		".glados/settings.local.json": `{"disabledMcpjsonServers":["proj"]}`,
	})
	managed := filepath.Join(t.TempDir(), "managed-settings.json")
	if err := os.WriteFile(managed, []byte(`{"deniedMcpServers":[{"serverName":"blocked"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.PolicyPaths = []string{managed}
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("e1", "mcp__lo_cal__echo", `{"text":"hi"}`),
		textSteps("done"))
	ag, sess := buildMCP(t, cfg, sp)
	want := map[string]string{"lo_cal": "connected", "old": "failed", "blocked": "disabled", "proj": "disabled"}
	for name, st := range want {
		if got := statusOf(ag, sess, name); got.Status != st {
			t.Errorf("%s: %+v, want %s", name, got, st)
		}
	}
	if got := statusOf(ag, sess, "lo_cal"); got.Tools != 1 || !strings.Contains(got.Line(), "(HTTP) - ✔ Connected") {
		t.Errorf("status line %q tools %d", got.Line(), got.Tools)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if res := toolResults(sp.Requests()[1]); !strings.Contains(res["e1"], "echo: hi") {
		t.Errorf("echo result %v", res)
	}
	found := false
	for _, c := range sess.Commands() {
		found = found || c.Name == "mcp__lo_cal__greet"
	}
	if !found {
		t.Errorf("the prompt is not a command: %v", sess.Commands())
	}
}

// 要登录的 server 先标 needs-auth、会话照常起来；glados mcp login 走完授权写进 token 后，会话自己连上。
func TestMCPLoginPickup(t *testing.T) {
	srv := fakeMCP(t, "good")
	cfg := testConfig(t)
	mcpConfig(t, cfg, `"secure":{"type":"http","url":"`+srv.URL+`/mcp"}`)
	start := time.Now()
	ag, sess := buildMCP(t, cfg, providertest.NewScriptProvider(provider.APIAnthropicMessages))
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("a server waiting for a sign-in held the start for %s", d)
	}
	if st := statusOf(ag, sess, "secure"); st.Status != "needs-auth" {
		t.Fatalf("before login: %+v", st)
	}

	old := openBrowser
	defer func() { openBrowser = old }()
	openBrowser = func(u string) error {
		go func() {
			if resp, err := http.Get(u); err == nil { // 跟着跳转回到本机的回调，就像人在浏览器里点了同意
				resp.Body.Close()
			}
		}()
		return nil
	}
	s, ok := FindMCP(cfg, "secure")
	if !ok {
		t.Fatal("FindMCP")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := MCPLogin(ctx, cfg, s); err != nil {
		t.Fatalf("login: %v", err)
	}
	if g := newTokenStore(cfg).load("secure", srv.URL+"/mcp"); g == nil || g.Token.AccessToken != "good" || g.Token.RefreshToken != "r1" || g.ClientID != "cid" {
		t.Fatalf("stored grant %+v", g)
	}
	if st, _ := os.Stat(filepath.Join(cfg.ConfigDir, "mcp-credentials.json")); st == nil || st.Mode().Perm() != 0o600 {
		t.Errorf("credentials file mode %v", st)
	}
	deadline := time.Now().Add(15 * time.Second)
	for statusOf(ag, sess, "secure").Status != "connected" && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if st := statusOf(ag, sess, "secure"); st.Status != "connected" || st.Tools != 1 {
		t.Errorf("after login: %+v", st)
	}
	if found, err := MCPLogout(cfg, "secure"); !found || err != nil {
		t.Errorf("logout %v %v", found, err)
	}
	if g := newTokenStore(cfg).load("secure", srv.URL+"/mcp"); g != nil {
		t.Error("logout left the grant")
	}
}

// 授权服务器不让客户端自己注册时，登录报 CC 的原话，App 靠它认出「只能在 claude.ai 上连」。
func TestMCPLoginNoRegistration(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource/mcp"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token",
			"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"}})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := MCPLogin(ctx, testConfig(t), config.MCPServer{Name: "g", Type: "http", URL: srv.URL + "/mcp"})
	if err == nil || !strings.Contains(err.Error(), "does not support dynamic client registration") {
		t.Fatalf("login: %v", err)
	}
}

// NoHooks（glados mcp list 用）照 CC 不跑任何 hook，连 SessionStart 也不跑。
func TestNoHooks(t *testing.T) {
	cfg := testConfig(t)
	mark := filepath.Join(t.TempDir(), "ran")
	settings := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"touch ` + mark + `"}]}]}}`
	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.NoHooks = true
	buildMCP(t, cfg, providertest.NewScriptProvider(provider.APIAnthropicMessages))
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(mark); err == nil {
		t.Error("a SessionStart hook ran with NoHooks")
	}
}

func hasMCPTools(sess *kernel.Session, name string) bool {
	for _, t := range sess.Tools() {
		if strings.HasPrefix(t.Name, "mcp__"+name+"__") {
			return true
		}
	}
	return false
}

func waitMCP(t *testing.T, ag *Agent, sess *kernel.Session, name, status string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for statusOf(ag, sess, name).Status != status && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if st := statusOf(ag, sess, name); st.Status != status {
		t.Fatalf("%s: %+v, want %s", name, st, status)
	}
}

// 停用撤掉工具、按项目记下，重启后还停着也不去连；启用后连回来；重连和启停照 CC 拒绝停用的、策略挡掉的和没有的。
func TestMCPToggle(t *testing.T) {
	srv := fakeMCP(t, "")
	cfg := testConfig(t)
	mcpConfig(t, cfg, `"lo":{"type":"http","url":"`+srv.URL+`/mcp"},"blocked":{"type":"http","url":"`+srv.URL+`/mcp"}`)
	managed := filepath.Join(t.TempDir(), "managed-settings.json")
	if err := os.WriteFile(managed, []byte(`{"deniedMcpServers":[{"serverName":"blocked"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.PolicyPaths = []string{managed}
	ag, sess := buildMCP(t, cfg, providertest.NewScriptProvider(provider.APIAnthropicMessages))
	waitMCP(t, ag, sess, "lo", "connected")
	if err := ag.SetMCPEnabled("lo", false); err != nil {
		t.Fatal(err)
	}
	if st := statusOf(ag, sess, "lo"); st.Status != "disabled" || hasMCPTools(sess, "lo") {
		t.Errorf("after disable: %+v, tools left %v", st, hasMCPTools(sess, "lo"))
	}
	if own, _ := cfg.DisabledMCP(); !slices.Equal(own, []string{"lo"}) {
		t.Errorf("recorded %q", own)
	}
	for what, err := range map[string]error{
		"reconnect disabled": ag.ReconnectMCP("lo"),
		"reconnect blocked":  ag.ReconnectMCP("blocked"),
		"enable blocked":     ag.SetMCPEnabled("blocked", true),
		"enable unknown":     ag.SetMCPEnabled("nope", true),
	} {
		if r := MCPRefusal(""); !errors.As(err, &r) {
			t.Errorf("%s: %v, want a refusal", what, err)
		}
	}

	ag2, sess2 := buildMCP(t, cfg, providertest.NewScriptProvider(provider.APIAnthropicMessages))
	time.Sleep(500 * time.Millisecond)
	if st := statusOf(ag2, sess2, "lo"); st.Status != "disabled" || hasMCPTools(sess2, "lo") {
		t.Fatalf("after restart: %+v, tools %v", st, hasMCPTools(sess2, "lo"))
	}
	if err := ag2.SetMCPEnabled("lo", true); err != nil {
		t.Fatal(err)
	}
	waitMCP(t, ag2, sess2, "lo", "connected")
	if own, _ := cfg.DisabledMCP(); len(own) != 0 {
		t.Errorf("still recorded %q", own)
	}
	if err := ag2.ReconnectMCP("lo"); err != nil {
		t.Fatal(err)
	}
	waitMCP(t, ag2, sess2, "lo", "connected")
}

// 兼容时 CC 自己记的停用，glados 改不了 CC 的文件，启用照实拒绝。
func TestMCPEnableClaudeDisabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.ClaudeCompat, cfg.Home = true, t.TempDir()
	doc := `{"projects":{"` + cfg.ProjectRoot() + `":{"disabledMcpServers":["lo"]}}}`
	if err := os.WriteFile(filepath.Join(cfg.Home, ".claude.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := &mcpState{live: map[string]bool{"lo": true}, ext: mcp.New(mcp.Options{})}
	st.add(MCPStatus{Name: "lo", Status: "disabled"})
	if err := st.toggle(cfg, "lo", true); !errors.As(err, new(MCPRefusal)) || !strings.Contains(err.Error(), "Claude Code") {
		t.Errorf("enable: %v", err)
	}
}

// slowMCP 是一个只有 slow 工具的 HTTP MCP server：记下每次收到的原始参数并发到 started，然后等 release 或 ctx 取消才返回。
func slowMCP(t *testing.T, started chan<- map[string]any, release <-chan struct{}, calls *atomic.Int32) *httptest.Server {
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

func toolSchemaProps(t *testing.T, req *provider.Request, name string) map[string]any {
	t.Helper()
	for _, td := range req.Tools {
		if td.Name == name {
			var m map[string]any
			if err := json.Unmarshal(td.InputSchema, &m); err != nil {
				t.Fatal(err)
			}
			props, _ := m["properties"].(map[string]any)
			return props
		}
	}
	t.Fatalf("tool %s not in request (%d tools)", name, len(req.Tools))
	return nil
}

func requestText(req *provider.Request) string {
	var parts []string
	for _, m := range req.Messages {
		parts = append(parts, m.Text())
	}
	return strings.Join(parts, "\n")
}

func recvToolArgs(t *testing.T, started <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case a := <-started:
		return a
	case <-time.After(10 * time.Second):
		t.Fatal("the MCP tool did not start")
		return nil
	}
}

func runMCPTurn(ctx context.Context, sess *kernel.Session, text string) error {
	for _, err := range sess.Run(ctx, kernel.Text(text)) {
		if err != nil {
			return err
		}
	}
	return nil
}

// buildMCPCompat 经 BuildWithProvider 装配，让脚本化模型也走 compat 改名（run_in_background ↔ background）。
func buildMCPCompat(t *testing.T, cfg *config.Config, sp provider.Provider) *kernel.Session {
	t.Helper()
	ctx := context.Background()
	ag, err := BuildWithProvider(cfg, sp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ag.Close(ctx) })
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// background 开在某个服务上时：模型可用 run_in_background 自选后台、宿主可把前台调用转后台（不重跑）、跑完另起一轮把结果交给模型；没开的服务照旧。
func TestMCPBackground(t *testing.T) {
	t.Run("模型自己选后台", func(t *testing.T) {
		started := make(chan map[string]any, 4)
		release := make(chan struct{})
		var once sync.Once
		closeRelease := func() { once.Do(func() { close(release) }) }
		t.Cleanup(closeRelease)
		var calls atomic.Int32
		srv := slowMCP(t, started, release, &calls)
		cfg := testConfig(t)
		cfg.PermissionMode = "bypassPermissions"
		mcpConfig(t, cfg, `"bg":{"type":"http","url":"`+srv.URL+`","background":true}`)
		sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
			toolCallSteps("b1", "mcp__bg__slow", `{"text":"alpha","run_in_background":true}`),
			textSteps("turn one done"),
			textSteps("bg handled"))
		sess := buildMCPCompat(t, cfg, sp)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := runMCPTurn(ctx, sess, "go"); err != nil {
			t.Fatal(err)
		}
		reqs := sp.Requests()
		if len(reqs) != 2 { // 后台工具还堵在 release 上，第一轮已经跑完，通知那一轮不可能开始
			t.Fatalf("requests after the first turn: %d, want 2 (the background run must not hold the turn)", len(reqs))
		}
		props := toolSchemaProps(t, reqs[0], "mcp__bg__slow")
		if _, ok := props["run_in_background"]; !ok {
			t.Errorf("schema properties %v, want run_in_background", props)
		}
		if _, ok := props["background"]; ok {
			t.Errorf("kernel switch name leaked into schema: %v", props)
		}
		if res := toolResults(reqs[1])["b1"]; !strings.Contains(res, "started in the background") || strings.Contains(res, "slow done:") {
			t.Errorf("tool result %q, want an immediate background start", res)
		}
		args := recvToolArgs(t, started)
		if args["text"] != "alpha" {
			t.Errorf("tool args %v", args)
		}
		if _, ok := args["background"]; ok {
			t.Errorf("background switch reached the MCP server: %v", args)
		}
		if _, ok := args["run_in_background"]; ok {
			t.Errorf("run_in_background reached the MCP server: %v", args)
		}
		closeRelease()
		if _, err := sess.WaitQuiet(ctx); err != nil {
			t.Fatal(err)
		}
		reqs = sp.Requests()
		if len(reqs) != 3 {
			t.Fatalf("requests after the background task finished: %d, want 3 (one extra turn)", len(reqs))
		}
		if !strings.Contains(requestText(reqs[2]), "slow done: alpha") {
			t.Errorf("the extra turn did not get the tool result: %s", requestText(reqs[2]))
		}
		if calls.Load() != 1 {
			t.Errorf("tool ran %d times, want 1", calls.Load())
		}
	})

	t.Run("宿主中途转后台", func(t *testing.T) {
		started := make(chan map[string]any, 4)
		release := make(chan struct{})
		var once sync.Once
		closeRelease := func() { once.Do(func() { close(release) }) }
		t.Cleanup(closeRelease)
		var calls atomic.Int32
		srv := slowMCP(t, started, release, &calls)
		cfg := testConfig(t)
		cfg.PermissionMode = "bypassPermissions"
		mcpConfig(t, cfg, `"bg":{"type":"http","url":"`+srv.URL+`","background":true}`)
		sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
			toolCallSteps("m1", "mcp__bg__slow", `{"text":"beta"}`),
			textSteps("turn after move"),
			textSteps("moved bg handled"))
		sess := buildMCPCompat(t, cfg, sp)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- runMCPTurn(ctx, sess, "go") }()
		if args := recvToolArgs(t, started); args["text"] != "beta" {
			t.Fatalf("tool args %v", args)
		}
		info, err := sess.BackgroundCall(ctx, "m1")
		if err != nil {
			t.Fatalf("BackgroundCall: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("the foreground turn did not finish after moving the call to background")
		}
		if res := toolResults(sp.Requests()[1])["m1"]; !strings.Contains(res, "continues in the background") {
			t.Errorf("moved call result %q, want it to continue in the background", res)
		}
		if info.ID == "" || calls.Load() != 1 {
			t.Errorf("task %q, calls %d (moving must not re-run the tool)", info.ID, calls.Load())
		}
		closeRelease()
		if _, err := sess.WaitQuiet(ctx); err != nil {
			t.Fatal(err)
		}
		reqs := sp.Requests()
		if len(reqs) != 3 {
			t.Fatalf("requests after the moved task finished: %d, want 3", len(reqs))
		}
		if !strings.Contains(requestText(reqs[2]), "slow done: beta") {
			t.Errorf("the extra turn did not get the moved tool's result: %s", requestText(reqs[2]))
		}
		if calls.Load() != 1 {
			t.Errorf("moved tool ran %d times, want 1", calls.Load())
		}
	})

	t.Run("没开启的服务不变", func(t *testing.T) {
		started := make(chan map[string]any, 4)
		release := make(chan struct{})
		var once sync.Once
		closeRelease := func() { once.Do(func() { close(release) }) }
		t.Cleanup(closeRelease)
		var calls atomic.Int32
		srv := slowMCP(t, started, release, &calls)
		cfg := testConfig(t)
		cfg.PermissionMode = "bypassPermissions"
		mcpConfig(t, cfg, `"plain":{"type":"http","url":"`+srv.URL+`"}`)
		sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
			toolCallSteps("p1", "mcp__plain__slow", `{"text":"gamma"}`),
			textSteps("fg done"))
		sess := buildMCPCompat(t, cfg, sp)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- runMCPTurn(ctx, sess, "go") }()
		_ = recvToolArgs(t, started)
		props := toolSchemaProps(t, sp.Requests()[0], "mcp__plain__slow")
		if _, ok := props["run_in_background"]; ok {
			t.Errorf("plain server got run_in_background: %v", props)
		}
		if _, err := sess.BackgroundCall(ctx, "p1"); !errors.Is(err, kernel.ErrNotMovable) {
			t.Errorf("BackgroundCall on plain server: %v, want ErrNotMovable", err)
		}
		closeRelease()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("the foreground call did not finish")
		}
		if reqs := sp.Requests(); len(reqs) != 2 || !strings.Contains(toolResults(reqs[1])["p1"], "slow done: gamma") {
			t.Errorf("foreground call result / requests: %d requests, results %v", len(reqs), toolResults(sp.Requests()[1]))
		}
		if calls.Load() != 1 {
			t.Errorf("tool ran %d times, want 1", calls.Load())
		}
	})
}
