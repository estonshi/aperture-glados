package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-potatos/ext/mcp"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/estonshi/aperture-glados/internal/config"
)

// tokenStore 把 MCP 的登录凭据存在 <配置目录>/mcp-credentials.json（0600），按 server 名字和地址记；登录的进程写、会话的进程读。
type tokenStore struct {
	path string
	mu   sync.Mutex
}

type grant struct {
	Token        *oauth2.Token `json:"token"`
	TokenURL     string        `json:"tokenUrl,omitempty"`
	ClientID     string        `json:"clientId,omitempty"`
	ClientSecret string        `json:"clientSecret,omitempty"`
}

func newTokenStore(cfg *config.Config) *tokenStore {
	return &tokenStore{path: filepath.Join(cfg.ConfigDir, "mcp-credentials.json")}
}

func grantKey(name, url string) string { return name + " " + strings.TrimRight(url, "/") }

func (t *tokenStore) all() map[string]*grant {
	m := map[string]*grant{}
	if b, err := os.ReadFile(t.path); err == nil {
		_ = json.Unmarshal(b, &m) // 读不懂当没登录过，再登一次就写好了
	}
	return m
}

func (t *tokenStore) load(name, url string) *grant {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.all()[grantKey(name, url)]
}

// update 读改写整份文件；别的进程同时在写的话以后写的为准，丢的最多是一次刷新。
func (t *tokenStore) update(fn func(map[string]*grant)) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.all()
	fn(m)
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return err
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}

func (t *tokenStore) save(name, url string, g *grant) error {
	return t.update(func(m map[string]*grant) { m[grantKey(name, url)] = g })
}

// source 是会自己刷新的 token，刷新出的新 token 写回去；刷新失败算要重新登录。
func (t *tokenStore) source(name, url string, g *grant, onFail func()) oauth2.TokenSource {
	if g.TokenURL == "" || g.Token.RefreshToken == "" {
		return oauth2.StaticTokenSource(g.Token)
	}
	cfg := &oauth2.Config{ClientID: g.ClientID, ClientSecret: g.ClientSecret, Endpoint: oauth2.Endpoint{TokenURL: g.TokenURL}}
	return &savingSource{ts: cfg.TokenSource(context.Background(), g.Token), last: g.Token.AccessToken, save: func(tok *oauth2.Token) {
		ng := *g
		ng.Token = tok
		_ = t.save(name, url, &ng)
	}, onFail: onFail}
}

type savingSource struct {
	ts     oauth2.TokenSource
	mu     sync.Mutex
	last   string
	save   func(*oauth2.Token)
	onFail func()
}

func (s *savingSource) Token() (*oauth2.Token, error) {
	tok, err := s.ts.Token()
	if err != nil {
		if s.onFail != nil {
			s.onFail()
		}
		return nil, err
	}
	s.mu.Lock()
	changed := tok.AccessToken != s.last
	s.last = tok.AccessToken
	s.mu.Unlock()
	if changed {
		s.save(tok)
	}
	return tok, nil
}

var errNeedsLogin = errors.New("this MCP server needs you to sign in: run glados mcp login")

// mcpAuth 是会话里的 OAuth：只用存好的 token，不开浏览器（dev-docs/reminders.md 第 18 条）；没登录就标 needs-auth，之后的重连等 glados mcp login 写进新 token。
type mcpAuth struct {
	name, url string
	tokens    *tokenStore
	state     *mcpState
}

func (h *mcpAuth) TokenSource(context.Context) (oauth2.TokenSource, error) {
	g := h.tokens.load(h.name, h.url)
	if g == nil || g.Token == nil {
		return nil, nil
	}
	return h.tokens.source(h.name, h.url, g, func() { h.state.set(h.name, "needs-auth", 0) }), nil
}

// Authorize 装配时直接失败，会话照常起来不用等；装好之后的重连在这里等新的 token，登录完马上连上。
func (h *mcpAuth) Authorize(ctx context.Context, _ *http.Request, resp *http.Response) error {
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	h.state.set(h.name, "needs-auth", 0)
	old := h.tokens.load(h.name, h.url)
	if !h.state.started.Load() {
		return errNeedsLogin
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		if g := h.tokens.load(h.name, h.url); g != nil && g.Token != nil && (old == nil || old.Token == nil || g.Token.AccessToken != old.Token.AccessToken) {
			h.state.set(h.name, "pending", 0)
			return nil
		}
	}
}

// MCPLogin 照 CC 的 mcp login 开浏览器走 OAuth，token 存进配置目录；正在跑的会话重连时会带上。
func MCPLogin(ctx context.Context, cfg *config.Config, s config.MCPServer) error {
	if s.Type == "stdio" {
		return errors.New("stdio servers take their credentials from env, not a sign-in")
	}
	tokens := newTokenStore(cfg)
	authorize, redirect, closeFn, err := loginCallback(s.OAuth)
	if err != nil {
		return err
	}
	defer closeFn()
	hc := &auth.AuthorizationCodeHandlerConfig{
		RedirectURL: redirect,
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			code, state, iss, err := authorize(ctx, args.URL)
			if err != nil {
				return nil, err
			}
			return &auth.AuthorizationResult{Code: code, State: state, Iss: iss}, nil
		},
		RequestRefreshToken: true,
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			RedirectURIs: []string{redirect}, GrantTypes: []string{"authorization_code", "refresh_token"}, ClientName: "GLaDOS", TokenEndpointAuthMethod: "none"}},
		NewTokenSource: func(ctx context.Context, oc *oauth2.Config, tok *oauth2.Token) (oauth2.TokenSource, error) {
			if err := tokens.save(s.Name, s.URL, &grant{Token: tok, TokenURL: oc.Endpoint.TokenURL, ClientID: oc.ClientID, ClientSecret: oc.ClientSecret}); err != nil {
				return nil, err
			}
			return oc.TokenSource(ctx, tok), nil
		},
	}
	if o := s.OAuth; o != nil && o.ClientID != "" {
		hc.PreregisteredClient = &oauthex.ClientCredentials{ClientID: o.ClientID}
		if secret := os.Getenv("MCP_CLIENT_SECRET"); secret != "" {
			hc.PreregisteredClient.ClientSecretAuth = &oauthex.ClientSecretAuth{ClientSecret: secret}
		}
	}
	if o := s.OAuth; o != nil && o.Scopes != "" {
		scopes := strings.Fields(o.Scopes)
		hc.ScopeFilter = func([]string) []string { return scopes }
	}
	h, err := auth.NewAuthorizationCodeHandler(hc)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	client := sdk.NewClient(&sdk.Implementation{Name: "glados", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: s.URL, HTTPClient: headerClient(s.Headers), OAuthHandler: h}, &sdk.ClientSessionOptions{ProtocolVersion: mcpProtocol})
	if err != nil && strings.Contains(err.Error(), "no configured client registration methods are supported") {
		return errNoDynamicRegistration // App 按 CC 的这句认出「只能在 claude.ai 上连」
	}
	if err != nil {
		return err
	}
	return cs.Close()
}

// loginCallback 是浏览器授权完回到本机的地方：配了 callbackPort 照 CC 用 http://localhost:端口/callback（预先注册的客户端要它），否则随便挑个端口。
func loginCallback(o *config.MCPOAuth) (func(context.Context, string) (string, string, string, error), string, func(), error) {
	if o == nil || o.CallbackPort == 0 {
		lb, err := mcp.NewLoopbackAuthorizer(openBrowser)
		if err != nil {
			return nil, "", nil, err
		}
		return lb.Authorize, lb.RedirectURL(), func() { _ = lb.Close() }, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(o.CallbackPort))
	if err != nil {
		return nil, "", nil, fmt.Errorf("callback port %d: %w", o.CallbackPort, err)
	}
	cb := mcp.NewCallbackAuthorizer()
	mux := http.NewServeMux()
	mux.Handle("/callback", cb)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	authorize := func(ctx context.Context, u string) (string, string, string, error) {
		if err := openBrowser(u); err != nil {
			return "", "", "", err
		}
		return cb.Authorize(ctx, u)
	}
	return authorize, fmt.Sprintf("http://localhost:%d/callback", o.CallbackPort), func() { _ = srv.Close() }, nil
}

// openBrowser 是登录时开浏览器的办法，测试换成直接访问授权地址。
var openBrowser = mcp.OpenBrowser

// errNoDynamicRegistration 是 CC 的原话。
var errNoDynamicRegistration = errors.New("Incompatible auth server: does not support dynamic client registration") //nolint:staticcheck // 照抄原话，大写开头不改

// MCPLogout 删掉这个名字的所有登录凭据。
func MCPLogout(cfg *config.Config, name string) (bool, error) {
	found := false
	err := newTokenStore(cfg).update(func(m map[string]*grant) {
		for k := range m {
			if strings.HasPrefix(k, name+" ") {
				delete(m, k)
				found = true
			}
		}
	})
	return found, err
}

type headerTransport struct {
	headers map[string]string
	base    http.RoundTripper
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	return t.base.RoundTrip(r)
}

func headerClient(h map[string]string) *http.Client {
	if len(h) == 0 {
		return nil
	}
	return &http.Client{Transport: headerTransport{h, http.DefaultTransport}}
}
