package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

func server(t *testing.T) *httptest.Server {
	t.Helper()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(other.Close)
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><title>Greeting &amp; more</title></head><body><h1>Title</h1><p>Hello <b>world</b></p></body></html>`))
	})
	mux.HandleFunc("/plain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("just text"))
	})
	mux.HandleFunc("/png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG"))
	})
	mux.HandleFunc("/same", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/plain", http.StatusFound) })
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+"/x", http.StatusFound)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func TestFetchPage(t *testing.T) {
	s := server(t)
	ctx := context.Background()
	c := &http.Client{Timeout: 5 * time.Second}
	if page, _, err := fetchPage(ctx, c, s.URL+"/page"); err != nil || !strings.HasPrefix(page, "Title: Greeting & more\n\n") || !strings.Contains(page, "# Title") || !strings.Contains(page, "Hello **world**") {
		t.Errorf("html: %q %v", page, err)
	}
	if page, _, err := fetchPage(ctx, c, s.URL+"/same"); err != nil || page != "just text" {
		t.Errorf("same-host redirect: %q %v", page, err)
	}
	if _, redirect, err := fetchPage(ctx, c, s.URL+"/away"); err != nil || !strings.HasPrefix(redirect, "http://localhost:") {
		t.Errorf("cross-host redirect should not be followed: %q %v", redirect, err)
	}
	if _, _, err := fetchPage(ctx, c, s.URL+"/png"); err == nil || !strings.Contains(err.Error(), "unsupported content type") {
		t.Errorf("png: %v", err)
	}
	if _, _, err := fetchPage(ctx, c, s.URL+"/missing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("404: %v", err)
	}
}

func TestNormalizeURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://example.com/a":   "https://example.com/a",
		"https://example.com":    "https://example.com",
		"http://localhost:8080/": "http://localhost:8080/",
		"http://127.0.0.1/x":     "http://127.0.0.1/x",
	} {
		if got, err := normalizeURL(in); err != nil || got != want {
			t.Errorf("%s -> %s (%v), want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{"ftp://x", "example.com", ""} {
		if _, err := normalizeURL(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

// run 用脚本化模型跑一轮：主循环和工具里的那次模型调用都从同一个脚本取。
func run(t *testing.T, tool kernel.Tool, scripts ...[]providertest.Step) (map[string]string, []*provider.Request) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, scripts...)
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}), kernel.WithTool(tool))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for ev, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := ev.Data.(*event.ToolCompleted); ok {
			prefix := ""
			if d.IsError {
				prefix = "ERROR: "
			}
			got[d.CallID] = prefix + (message.Message{Content: d.Content}).Text()
		}
	}
	return got, sp.Requests()
}

func TestWebFetchTool(t *testing.T) {
	s := server(t)
	got, reqs := run(t, Fetch(nil, nil),
		toolSteps("c1", "WebFetch", `{"url":"`+s.URL+`/page","prompt":"What does it greet?"}`),
		endSteps(message.Content{&message.TextBlock{Text: "It greets the world."}}),
		endSteps(message.Content{&message.TextBlock{Text: "done"}}))
	if got["c1"] != "It greets the world." {
		t.Fatalf("result: %q", got["c1"])
	}
	side := reqs[1]
	if len(side.Tools) != 0 || side.System[0].Text != fetchSystem {
		t.Errorf("side request should carry only the fetch prompt: %+v", side.System)
	}
	sent := (message.Message{Content: side.Messages[0].Content}).Text()
	if !strings.Contains(sent, "# Title") || !strings.Contains(sent, "What does it greet?") {
		t.Errorf("page not sent as markdown: %q", sent)
	}
}

func TestFormatSearch(t *testing.T) {
	m := &message.Message{Content: message.Content{
		&message.TextBlock{Text: "Answer.", Citations: []message.Citation{{URL: "https://go.dev/doc/go1.27", Title: "Notes"}, {URL: "https://blog.example.com/x", Title: "Blog"}}},
		&message.HostedResultBlock{Sources: []message.Source{{URL: "https://go.dev/doc/go1.27"}, {URL: "https://other.org/y"}}},
	}}
	if got := formatSearch(m, nil, nil); got != "Answer.\n\nSources:\n- Notes — https://go.dev/doc/go1.27\n- Blog — https://blog.example.com/x" {
		t.Errorf("cited sources first:\n%s", got)
	}
	if got := formatSearch(m, []string{"go.dev"}, nil); got != "Answer.\n\nSources:\n- Notes — https://go.dev/doc/go1.27\n\nLeft out 1 sources outside the requested domains. The search service did not apply the domain filter, so the answer above may still rely on them." {
		t.Errorf("allowed filter:\n%s", got)
	}
	if got := formatSearch(m, nil, []string{"example.com"}); strings.Contains(got, "blog.example.com") || !strings.Contains(got, "Left out 1") {
		t.Errorf("blocked filter covers subdomains:\n%s", got)
	}
	bare := &message.Message{Content: message.Content{&message.TextBlock{Text: "Answer."}, &message.HostedCallBlock{Name: "web_search"}}}
	if got := formatSearch(bare, nil, nil); got != "Answer." {
		t.Errorf("no filter, no sources:\n%s", got)
	}
	if got := formatSearch(bare, nil, []string{"example.com"}); got != "Answer.\n\nThe search service did not say which pages it used, so the domain filter could not be checked; the answer may rely on other domains." {
		t.Errorf("a filter with no sources to check:\n%s", got)
	}
}

func TestWebSearchTool(t *testing.T) {
	answer := message.Content{
		&message.TextBlock{Text: "Go 1.26 is out."},
		&message.HostedCallBlock{ID: "s1", Name: "web_search"},
		&message.HostedResultBlock{CallID: "s1", Name: "web_search", Sources: []message.Source{
			{URL: "https://go.dev/doc/go1.26", Title: "Go 1.26 Release Notes"}, {URL: "https://go.dev/doc/go1.26"}, {URL: "https://go.dev/blog"}}},
	}
	got, reqs := run(t, Search(),
		toolSteps("c1", "WebSearch", `{"query":"latest Go release","allowed_domains":["go.dev"]}`),
		endSteps(answer),
		toolSteps("c2", "WebSearch", `{"query":"x","allowed_domains":["a"],"blocked_domains":["b"]}`),
		toolSteps("c3", "WebSearch", `{"query":"x"}`),
		append([]providertest.Step{{Event: provider.StreamEvent{Kind: provider.SENotice, Notice: &provider.Notice{Kind: "hosted_tool_unsupported"}}}}, endSteps(nil)...),
		toolSteps("c4", "WebSearch", `{"query":"y"}`),
		endSteps(message.Content{&message.TextBlock{Text: "From memory: Go 1.25"}}),
		endSteps(message.Content{&message.TextBlock{Text: "done"}}))
	want := "Go 1.26 is out.\n\nSources:\n- Go 1.26 Release Notes — https://go.dev/doc/go1.26\n- https://go.dev/blog"
	if got["c1"] != want {
		t.Errorf("c1:\n got %q\nwant %q", got["c1"], want)
	}
	hosted := reqs[1].HostedTools
	if len(hosted) != 1 || hosted[0].Name != "web_search" || hosted[0].WebSearch.AllowedDomains[0] != "go.dev" {
		t.Errorf("hosted tools: %+v", hosted)
	}
	if !strings.Contains(got["c2"], "ERROR: Set allowed_domains or blocked_domains, not both.") {
		t.Errorf("c2: %q", got["c2"])
	}
	if !strings.Contains(got["c3"], "ERROR: Web search is not available") {
		t.Errorf("c3: %q", got["c3"])
	}
	if got["c4"] != "ERROR: "+noSearch {
		t.Errorf("an answer without a search must not pass as one: %q", got["c4"])
	}
}

var scriptUsage = message.Usage{InputTokens: 100, OutputTokens: 10}

func scriptMessage(stop provider.StopReason, c message.Content) *message.Message {
	return &message.Message{Role: message.RoleAssistant, Origin: message.Origin{Kind: message.OriginModel}, Content: c,
		Producer: &message.Producer{API: string(provider.APIAnthropicMessages), Endpoint: "script.invalid", Model: "m"}, Usage: &scriptUsage, StopReason: string(stop)}
}

// endSteps 直接给出整条消息，不逐块流式，工具里那次调用只看 SEEnd。
func endSteps(c message.Content) []providertest.Step {
	if c == nil {
		c = message.Content{}
	}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopEndTurn, c), Stop: &provider.Stop{Reason: provider.StopEndTurn, Raw: "end_turn"}, Usage: &scriptUsage}},
	}
}

func toolSteps(id, name, input string) []providertest.Step {
	b := &message.ToolCallBlock{ID: id, Name: name, Input: json.RawMessage(input)}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStart, Index: 0, BlockType: message.TypeToolCall, ToolCallID: id, ToolName: name}},
		{Event: provider.StreamEvent{Kind: provider.SEToolArgsDelta, Index: 0, ToolCallID: id, Text: input}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStop, Index: 0, Block: b}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopToolUse, message.Content{b}), Stop: &provider.Stop{Reason: provider.StopToolUse, Raw: "tool_use"}, Usage: &scriptUsage}},
	}
}
