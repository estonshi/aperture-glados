package core

import (
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// splitFrontmatter 拆出命令和 agent 文件开头 --- 之间的 YAML；没有就是空表，正文原样。
func splitFrontmatter(doc string) (map[string]any, string, error) {
	doc = strings.TrimPrefix(strings.ReplaceAll(doc, "\r\n", "\n"), "\ufeff")
	rest, ok := strings.CutPrefix(doc, "---\n")
	if !ok {
		return map[string]any{}, strings.TrimSpace(doc), nil
	}
	head, body, ok := strings.Cut(rest, "\n---")
	if !ok {
		return map[string]any{}, strings.TrimSpace(doc), nil
	}
	body = strings.TrimPrefix(body, "-") // 结束行写成 ---- 的也认
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	} else {
		body = ""
	}
	fm := map[string]any{}
	if err := yaml.Unmarshal([]byte(head), &fm); err != nil {
		// 照 CC 宽松一点：description: a: b 这类没加引号的冒号，整行当字符串再读一次
		if err2 := yaml.Unmarshal([]byte(quotePlainColons(head)), &fm); err2 != nil {
			return nil, body, err
		}
	}
	return fm, strings.TrimSpace(body), nil
}

var plainColonLine = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]*):\s+([^'"\[{|>].*: .*)$`)

func quotePlainColons(head string) string {
	lines := strings.Split(head, "\n")
	for i, l := range lines {
		if m := plainColonLine.FindStringSubmatch(l); m != nil {
			lines[i] = m[1] + ": " + fmt.Sprintf("%q", m[2])
		}
	}
	return strings.Join(lines, "\n")
}

func fmString(fm map[string]any, key string) string {
	switch v := fm[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case nil:
		return ""
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func fmBool(fm map[string]any, key string, def bool) bool {
	switch v := fm[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return def
}

// fmList 认 YAML 列表，或者照 CC 用逗号、空白分隔的一串；括号里的空格和逗号不算分隔，Bash(git status *) 是一项。
func fmList(fm map[string]any, key string) ([]string, bool) {
	switch v := fm[key].(type) {
	case []any:
		var out []string
		for _, x := range v {
			if s := strings.TrimSpace(fmt.Sprint(x)); s != "" {
				out = append(out, s)
			}
		}
		return out, true
	case string:
		return splitToolList(v), true
	}
	return nil, false
}

func splitToolList(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, t)
		}
		cur.Reset()
	}
	for _, r := range s {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case depth == 0 && (r == ',' || r == ' ' || r == '\t' || r == '\n'):
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return out
}
