package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
)

const searchSystem = "Search the web for the query and answer it from the results. Be brief; the sources are listed after your answer automatically."

type searchIn struct {
	Query          string   `json:"query"`
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	BlockedDomains []string `json:"blocked_domains,omitempty"`
}

// Search 的说明、入参说明和 searchSystem 都是系统提示词，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。
// 主循环不注册 hosted web search：这里批准后才发一次带 hosted web_search 的请求，避开 hosted tool 绕过审批（A8）。
func Search() kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "WebSearch",
		Description: "Searches the web and returns an answer with its sources. Set at most one of allowed_domains and blocked_domains.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "The search query"},
    "allowed_domains": {"type": "array", "items": {"type": "string"}, "description": "Only use results from these domains"},
    "blocked_domains": {"type": "array", "items": {"type": "string"}, "description": "Never use results from these domains"}
  },
  "required": ["query"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Parallel,
		Timeout:     3 * time.Minute,
	}, func(ctx context.Context, tc *kernel.ToolContext, in searchIn) (kernel.ToolResult, error) {
		if strings.TrimSpace(in.Query) == "" {
			return kernel.ErrorResult("query is empty"), nil
		}
		if len(in.AllowedDomains) > 0 && len(in.BlockedDomains) > 0 {
			return kernel.ErrorResult("Set allowed_domains or blocked_domains, not both."), nil
		}
		msg, err := complete(ctx, tc, tc.Session().Model(), &provider.Request{
			System:   []provider.SystemBlock{{Slot: "core", Text: searchSystem}},
			Messages: userText(in.Query),
			HostedTools: []message.HostedTool{{Name: "web_search", WebSearch: &message.WebSearch{
				AllowedDomains: in.AllowedDomains, BlockedDomains: in.BlockedDomains}}},
		})
		switch {
		case errors.Is(err, errHostedUnsupported):
			return kernel.ErrorResult("Web search is not available with this model or API. Use another way to find the information, such as WebFetch on a known URL."), nil
		case err != nil:
			return kernel.ErrorResult("Web search failed: %v", err), nil
		case !searched(msg):
			return kernel.ErrorResult("%s", noSearch), nil
		}
		return kernel.TextResult(formatSearch(msg, in.AllowedDomains, in.BlockedDomains)), nil
	})
}

// noSearch 用在网关悄悄丢掉 hosted 工具的时候：模型没搜就凭记忆回答，不能当搜索结果交出去。
const noSearch = "The web search did not run: this model or gateway returned an answer without searching. Use another way to find the information, such as WebFetch on a known URL."

func searched(m *message.Message) bool {
	for _, b := range m.Content {
		switch b.(type) {
		case *message.HostedCallBlock, *message.HostedResultBlock:
			return true
		}
	}
	return false
}

type source struct{ title, url string }

// formatSearch 把回答和来源拼在一起：优先列回答里引用的，没有引用才列全部搜索结果；
// 域名限制在这里再过一遍，有的搜索服务不认 allowed_domains / blocked_domains。
func formatSearch(m *message.Message, allowed, blocked []string) string {
	var b strings.Builder
	answer := text(m)
	if answer == "" {
		answer = "(the search returned no answer)"
	}
	b.WriteString(answer)

	var cited, results []source
	var errs []string
	for _, blk := range m.Content {
		switch v := blk.(type) {
		case *message.TextBlock:
			for _, c := range v.Citations {
				cited = append(cited, source{c.Title, c.URL})
			}
		case *message.HostedResultBlock:
			if v.Error != "" {
				errs = append(errs, v.Error)
			}
			for _, s := range v.Sources {
				results = append(results, source{s.Title, s.URL})
			}
		}
	}
	list := cited
	if len(list) == 0 {
		list = results
	}
	seen := map[string]bool{}
	var lines []string
	dropped := 0
	for _, s := range list {
		if s.url == "" || seen[s.url] {
			continue
		}
		seen[s.url] = true
		if !domainAllowed(s.url, allowed, blocked) {
			dropped++
			continue
		}
		if s.title != "" {
			lines = append(lines, fmt.Sprintf("- %s — %s", s.title, s.url))
		} else {
			lines = append(lines, "- "+s.url)
		}
	}
	if len(lines) > 0 {
		fmt.Fprintf(&b, "\n\nSources:\n%s", strings.Join(lines, "\n"))
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "\n\nLeft out %d sources outside the requested domains. The search service did not apply the domain filter, so the answer above may still rely on them.", dropped)
	}
	// 有的服务不认过滤也不给来源（2026-10-31 实测 DeepSeek），不说的话模型会以为结果只来自它要的域名。
	if len(seen) == 0 && (len(allowed) > 0 || len(blocked) > 0) {
		b.WriteString("\n\nThe search service did not say which pages it used, so the domain filter could not be checked; the answer may rely on other domains.")
	}
	if len(errs) > 0 {
		fmt.Fprintf(&b, "\n\nThe search reported: %s", strings.Join(errs, ", "))
	}
	return b.String()
}

// domainAllowed 按 hosted search 的规则比域名：列表里的域名也覆盖它的子域名。
func domainAllowed(raw string, allowed, blocked []string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return len(allowed) == 0
	}
	host := strings.ToLower(u.Hostname())
	match := func(list []string) bool {
		for _, d := range list {
			d = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "*."))
			if host == d || strings.HasSuffix(host, "."+d) {
				return true
			}
		}
		return false
	}
	if len(allowed) > 0 {
		return match(allowed)
	}
	return !match(blocked)
}
