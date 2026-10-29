// Package perm 是权限模型：Claude Code 规则串、权限模式、审批 Broker、托管策略（dev-docs/06-permissions.md）。
package perm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/tools/compat"
)

// Base 决定规则里相对路径的起点（dev-docs/06-permissions.md §6.1.1）。
type Base struct {
	Cwd         string // 不带前缀的路径和 ./ 相对它
	Home        string // ~/ 展开成它
	SettingsDir string // / 开头的路径相对规则所在的 settings 文件；没有文件时用 Cwd
}

// pathFields 是一个规则工具名落到的内核工具和它们存路径的字段：Read 规则也管 Glob / Grep，Edit 规则也管 Write，和 Claude Code 一致。
var pathFields = map[string][]struct{ tool, field string }{
	"Read":  {{"Read", "file_path"}, {"Glob", "path"}, {"Grep", "path"}},
	"Edit":  {{"Edit", "file_path"}, {"Write", "file_path"}},
	"Write": {{"Write", "file_path"}},
}

// ParseRule 把一条 Claude Code 规则串转成内核规则；一条串可能落到几个内核工具上，后面的 id 加 #工具名。
// 带内容的规则都靠谓词匹配，所以只能由代码生成、不能落盘（dev-docs/14-potatos-0.3.md §14.4）。
func ParseRule(id, s string, action kernel.RuleAction, base Base) ([]kernel.ApprovalRule, error) {
	name, content, err := splitRule(s)
	if err != nil {
		return nil, err
	}
	kname := compat.KernelName(name)
	strict := action != kernel.RuleAllow // ask 和 deny 一样：任一子命令命中就算，缺字段、解析失败也算（Claude Code 文档的语义）
	one := func(tool string, match func(kernel.ToolCallView) bool) []kernel.ApprovalRule {
		return []kernel.ApprovalRule{{ID: id, Tool: tool, Action: action, Match: match}}
	}

	if fields, ok := pathFields[kname]; ok {
		var pattern string
		if content != "" {
			if pattern, err = pathPattern(content, base, strict); err != nil {
				return nil, fmt.Errorf("rule %q: %w", s, err)
			}
		}
		var out []kernel.ApprovalRule
		for i, f := range fields {
			r := kernel.ApprovalRule{ID: id, Tool: f.tool, Action: action}
			if i > 0 {
				r.ID = id + "#" + f.tool
			}
			if pattern != "" {
				r.Match = pathMatch(pattern, f.field, base.Cwd, strict)
			}
			out = append(out, r)
		}
		// allow 不扩展，否则一条 Read 放行规则会顺带放行整条 Bash 命令。
		if pattern != "" && action != kernel.RuleAllow && (kname == "Read" || kname == "Edit") {
			out = append(out, bashFileRule(id, kname, pattern, action, base))
		}
		return out, nil
	}

	switch {
	case content == "" && strings.HasPrefix(kname, "mcp__") && strings.Count(kname, "__") == 1:
		return one(kname+"__*", nil), nil // mcp__<server> 管这个 server 的所有工具
	case content == "":
		return one(kname, nil), nil
	case kname == "Bash":
		re, err := bashPattern(content)
		exact := !strings.Contains(content, "*")
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", s, err)
		}
		return one("Bash", func(v kernel.ToolCallView) bool {
			cmd, ok := field(v, "command")
			if !ok {
				return strict
			}
			if strict {
				return bashDenies(re, exact, cmd)
			}
			return bashAllows(re, exact, cmd)
		}), nil
	case kname == "WebFetch":
		domain, ok := strings.CutPrefix(content, "domain:")
		if !ok || domain == "" {
			return nil, fmt.Errorf("rule %q: WebFetch rules take domain:<host>", s)
		}
		domain = strings.ToLower(strings.TrimPrefix(domain, "*."))
		return one("WebFetch", func(v kernel.ToolCallView) bool {
			raw, ok := field(v, "url")
			u, err := url.Parse(raw)
			if !ok || err != nil {
				return strict
			}
			host := strings.ToLower(u.Hostname())
			return host == domain || strings.HasSuffix(host, "."+domain)
		}), nil
	case kname == "subagent":
		return one("subagent", func(v kernel.ToolCallView) bool {
			t, ok := field(v, "agent_type")
			if !ok {
				return strict
			}
			return t == content
		}), nil
	}
	return nil, fmt.Errorf("rule %q: %s rules do not take a specifier", s, name)
}

// splitRule 拆出「工具名(内容)」，内容里的 \( \) \\ 是转义（App 和 Claude Code 写 settings 时都这么转）。
func splitRule(s string) (name, content string, err error) {
	s = strings.TrimSpace(s)
	open := strings.IndexByte(s, '(')
	if open < 0 {
		if s == "" {
			return "", "", errors.New("empty rule")
		}
		return s, "", nil
	}
	if !strings.HasSuffix(s, ")") || open == 0 {
		return "", "", fmt.Errorf("rule %q: expected Tool or Tool(specifier)", s)
	}
	name, inner := s[:open], s[open+1:len(s)-1]
	var b strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) && strings.IndexByte(`()\`, inner[i+1]) >= 0 {
			i++
		}
		b.WriteByte(inner[i])
	}
	return name, strings.TrimSpace(b.String()), nil
}

// pathPattern 照 Claude Code 的写法展开成绝对路径的 glob：// 绝对、~/ 家目录、/ 相对 settings 文件、其余相对 cwd；
// 和 gitignore 一样，不含 / 的模式在 cwd 下任意深度都算；deny 和 ask 规则里 secrets/** 这种只有一个目录段的也是。
func pathPattern(pat string, b Base, anyDepth bool) (string, error) {
	pat = strings.TrimSuffix(strings.TrimSpace(pat), "/")
	var dir, rest string
	switch {
	case strings.HasPrefix(pat, "//"):
		dir, rest = "/", pat[2:]
	case strings.HasPrefix(pat, "~/"):
		dir, rest = b.Home, pat[2:]
	case strings.HasPrefix(pat, "/"):
		dir, rest = b.SettingsDir, pat[1:]
		if dir == "" {
			dir = b.Cwd
		}
	case strings.HasPrefix(pat, "./"):
		dir, rest = b.Cwd, pat[2:]
	default:
		dir, rest = b.Cwd, pat
		if dirName, ok := strings.CutSuffix(rest, "/**"); !strings.Contains(rest, "/") || (anyDepth && ok && !strings.Contains(dirName, "/")) {
			rest = "**/" + rest
		}
	}
	if dir == "" || rest == "" {
		return "", errors.New("cannot resolve the path")
	}
	full := strings.TrimSuffix(escapeMeta(filepath.Clean(dir)), "/") + "/" + rest
	if !doublestar.ValidatePattern(full) {
		return "", fmt.Errorf("invalid pattern %q", pat)
	}
	return full, nil
}

// escapeMeta 让目录本身的名字不被当成 glob（比如目录名里有 [ ]）。
func escapeMeta(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\*?[]{}`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// pathMatch 按归一化后的绝对路径匹配，路径本身或它的任一上级目录命中都算（gitignore：目录命中则里面的都命中）。
func pathMatch(pattern, fieldName, cwd string, strict bool) func(kernel.ToolCallView) bool {
	return func(v kernel.ToolCallView) bool {
		p, ok := field(v, fieldName)
		switch {
		case !ok && fieldName == "path":
			p = cwd // Glob / Grep 不给 path 就是搜工作目录
		case !ok:
			return strict
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		for q := filepath.Clean(p); ; q = filepath.Dir(q) {
			if ok, _ := doublestar.Match(pattern, q); ok {
				return true
			}
			if q == filepath.Dir(q) {
				return false
			}
		}
	}
}

// field 取调用参数里的一个字符串字段；谓词不能做 I/O、要并发安全，这里只解 JSON。
func field(v kernel.ToolCallView, name string) (string, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(v.Input, &m) != nil {
		return "", false
	}
	var s string
	if raw, ok := m[name]; !ok || json.Unmarshal(raw, &s) != nil || s == "" {
		return "", false
	}
	return s, true
}
