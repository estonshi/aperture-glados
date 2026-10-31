package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
