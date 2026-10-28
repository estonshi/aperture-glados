package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
)

const (
	maxBodyBytes  = 10 << 20
	maxPageChars  = 100_000
	fetchTimeout  = 30 * time.Second
	fetchUA       = "Mozilla/5.0 (compatible; GLaDOS)"
	fetchSystem   = "You answer a question about a web page. Use only the page content you are given, quote it briefly where it helps, and say so when the page does not answer the question."
	pageCutNotice = "\n\n[The page was cut here because it is too long.]"
)

var titleTag = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

type fetchIn struct {
	URL    string `json:"url"`
	Prompt string `json:"prompt"`
}

// Fetch 的说明、入参说明和 fetchSystem 都是系统提示词，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。
// mini 是提炼用的小模型，nil 时用会话当前的模型；client 走环境里的代理，托管策略的代理在 M3 并进环境。
func Fetch(mini *provider.ModelRef, client *http.Client) kernel.Tool {
	if client == nil {
		client = &http.Client{Timeout: fetchTimeout}
	}
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "WebFetch",
		Description: "Fetches a web page and answers prompt about it with a small model, returning that answer rather than the raw page.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "url": {"type": "string", "description": "The URL to fetch"},
    "prompt": {"type": "string", "description": "What to find out from the page"}
  },
  "required": ["url", "prompt"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Parallel,
		Timeout:     3 * time.Minute,
	}, func(ctx context.Context, tc *kernel.ToolContext, in fetchIn) (kernel.ToolResult, error) {
		u, err := normalizeURL(in.URL)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		page, redirect, err := fetchPage(ctx, client, u)
		switch {
		case err != nil:
			return kernel.ErrorResult("Cannot fetch %s: %v", u, err), nil
		case redirect != "":
			return kernel.TextResult(fmt.Sprintf("%s redirects to a different host: %s\nFetch that URL if you want its content.", u, redirect)), nil
		}
		ref := tc.Session().Model()
		if mini != nil {
			ref = *mini
		}
		msg, err := complete(ctx, tc, ref, &provider.Request{
			System:   []provider.SystemBlock{{Slot: "core", Text: fetchSystem}},
			Messages: userText(fmt.Sprintf("<page url=%q>\n%s\n</page>\n\n%s", u, page, in.Prompt)),
		})
		if err != nil {
			return kernel.ErrorResult("Fetched %s but could not process it: %v", u, err), nil
		}
		return kernel.TextResult(text(msg)), nil
	})
}

// normalizeURL 照 Claude Code 把 http 升成 https；本机地址不升，开发时的本地服务大多没有 https。
func normalizeURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("not an http(s) URL: %s", raw)
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		u.Scheme = "https"
	}
	return u.String(), nil
}

func isLoopback(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// fetchPage 不跟着跳到别的主机，交给模型决定要不要去；HTML 转成 Markdown，其他文本原样给。
func fetchPage(ctx context.Context, client *http.Client, u string) (page, redirect string, err error) {
	c := *client
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Hostname() != via[0].URL.Hostname() {
			return http.ErrUseLastResponse
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", fetchUA)
	req.Header.Set("Accept", "text/html,text/markdown,text/plain,application/json;q=0.9,*/*;q=0.5")
	resp, err := c.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc, err := resp.Location(); err == nil {
			return "", loc.String(), nil
		}
	}
	if resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", "", err
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case mt == "text/html" || mt == "application/xhtml+xml":
		md, err := htmltomarkdown.ConvertString(string(body))
		if err != nil {
			return "", "", fmt.Errorf("cannot convert the HTML: %w", err)
		}
		page = md
		if m := titleTag.FindSubmatch(body); m != nil {
			page = "Title: " + strings.TrimSpace(html.UnescapeString(string(m[1]))) + "\n\n" + md // <head> 里的标题转换时会丢，常常是页面上唯一的标题
		}
	case strings.HasPrefix(mt, "text/") || mt == "application/json" || mt == "application/xml" || mt == "":
		page = string(body)
	default:
		return "", "", fmt.Errorf("unsupported content type %s", mt)
	}
	if r := []rune(page); len(r) > maxPageChars {
		page = string(r[:maxPageChars]) + pageCutNotice
	}
	return page, "", nil
}
