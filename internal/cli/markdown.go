package cli

import (
	"regexp"
	"strings"

	"golang.org/x/text/width"
)

const (
	bold      = "\x1b[1m"
	italic    = "\x1b[3m"
	underline = "\x1b[4m"
	strike    = "\x1b[9m"
	cyan      = "\x1b[36m"
)

// markdown 一行一行地渲染模型的回复：回复本来就按整行写出去，只有代码块和表格要记住前面的行。
type markdown struct {
	fence string   // 正在代码块里时是开头的 ``` 或 ~~~
	table []string // 攒着的表格行，表格结束才对齐画出来
}

var (
	fenceRe   = regexp.MustCompile("^\\s*(`{3,}|~{3,})")
	headingRe = regexp.MustCompile(`^\s{0,3}#{1,6}\s+(.*?)\s*#*\s*$`)
	hrRe      = regexp.MustCompile(`^\s{0,3}(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,})$`)
	quoteRe   = regexp.MustCompile(`^\s{0,3}>\s?(.*)$`)
	taskRe    = regexp.MustCompile(`^(\s*)[-*+]\s+\[([ xX])\]\s+(.*)$`)
	bulletRe  = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	tableSep  = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$`)
)

// line 收一行（不带换行），返回现在可以画出去的行；表格中间返回空。
func (m *markdown) line(s string) []string {
	if m.fence != "" {
		if f := fenceRe.FindStringSubmatch(s); f != nil && strings.HasPrefix(f[1], m.fence[:1]) && len(f[1]) >= len(m.fence) && strings.TrimSpace(s) == f[1] {
			m.fence = ""
			return []string{dim + s + reset}
		}
		return []string{s} // 代码原样输出，复制出来不走样
	}
	if strings.HasPrefix(strings.TrimSpace(s), "|") {
		m.table = append(m.table, s)
		return nil
	}
	out := m.flush()
	if f := fenceRe.FindStringSubmatch(s); f != nil {
		m.fence = f[1]
		return append(out, dim+s+reset)
	}
	return append(out, block(s))
}

// flush 画出攒着的表格；回复结束或者表格后面来了别的行时调用。
func (m *markdown) flush() []string {
	rows := m.table
	m.table = nil
	if len(rows) < 2 || !tableSep.MatchString(rows[1]) {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = inline(r)
		}
		return out
	}
	return drawTable(rows)
}

func block(s string) string {
	if hrRe.MatchString(s) {
		return dim + strings.Repeat("─", 40) + reset
	}
	if h := headingRe.FindStringSubmatch(s); h != nil {
		return bold + inline(h[1]) + reset
	}
	if q := quoteRe.FindStringSubmatch(s); q != nil {
		return dim + "│ " + reset + inline(q[1])
	}
	if t := taskRe.FindStringSubmatch(s); t != nil {
		if t[2] == " " {
			return t[1] + "☐ " + inline(t[3])
		}
		return t[1] + "☒ " + inline(t[3])
	}
	if b := bulletRe.FindStringSubmatch(s); b != nil {
		return b[1] + "• " + inline(b[2])
	}
	return inline(s)
}

var (
	codeRe   = regexp.MustCompile("(`+)(.+?)(`+)")
	escRe    = regexp.MustCompile("\\\\([\\\\`*_{}\\[\\]()#+\\-.!|~>])")
	linkRe   = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	strongRe = regexp.MustCompile(`\*\*([^*\s](?:[^*]*[^*\s])?)\*\*`)
	strong2  = regexp.MustCompile(`(^|[^\w])__([^_\s](?:[^_]*[^_\s])?)__([^\w]|$)`)
	emRe     = regexp.MustCompile(`\*([^*\s](?:[^*]*[^*\s])?)\*`)
	em2      = regexp.MustCompile(`(^|[^\w])_([^_\s](?:[^_]*[^_\s])?)_([^\w]|$)`)
	strikeRe = regexp.MustCompile(`~~([^~]+)~~`)
)

// inline 渲染一行里的行内格式；代码段和转义的符号先用私用区字符占住，格式处理完再换回来。
func inline(s string) string {
	var codes []string
	s = codeRe.ReplaceAllStringFunc(s, func(m string) string {
		g := codeRe.FindStringSubmatch(m)
		if len(g[1]) != len(g[3]) {
			return m
		}
		codes = append(codes, cyan+strings.TrimSpace(g[2])+"\x1b[39m")
		return string(rune(0xF000 + len(codes) - 1))
	})
	s = escRe.ReplaceAllStringFunc(s, func(m string) string { return string(rune(0xE000 + int(m[1]))) })
	s = linkRe.ReplaceAllStringFunc(s, func(m string) string {
		g := linkRe.FindStringSubmatch(m)
		if g[1] == g[2] {
			return underline + g[1] + "\x1b[24m"
		}
		return underline + g[1] + "\x1b[24m" + dim + " (" + g[2] + ")" + "\x1b[22m"
	})
	s = strongRe.ReplaceAllString(s, bold+"$1\x1b[22m")
	s = strong2.ReplaceAllString(s, "$1"+bold+"$2\x1b[22m$3")
	s = emRe.ReplaceAllString(s, italic+"$1\x1b[23m")
	s = em2.ReplaceAllString(s, "$1"+italic+"$2\x1b[23m$3")
	s = strikeRe.ReplaceAllString(s, strike+"$1\x1b[29m")
	s = strings.Map(func(r rune) rune {
		if r >= 0xE000 && r < 0xE080 {
			return r - 0xE000
		}
		return r
	}, s)
	return restoreCodes(s, codes)
}

func restoreCodes(s string, codes []string) string {
	if len(codes) == 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if r >= 0xF000 && int(r-0xF000) < len(codes) {
			b.WriteString(codes[r-0xF000])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// drawTable 按显示宽度对齐（中文算两格），用框线画；第二行是分隔行，决定每列怎么对齐。
func drawTable(rows []string) []string {
	head, aligns := cells(rows[0]), cells(rows[1])
	var body [][]string
	for _, r := range rows[2:] {
		body = append(body, cells(r))
	}
	n := len(head)
	for _, r := range body {
		n = max(n, len(r))
	}
	all := append([][]string{head}, body...)
	widths := make([]int, n)
	for i, r := range all {
		for j := range r {
			r[j] = inline(r[j])
			widths[j] = max(widths[j], textWidth(r[j]))
		}
		all[i] = r
	}
	edge := func(l, mid, r string) string {
		parts := make([]string, n)
		for j, w := range widths {
			parts[j] = strings.Repeat("─", w+2)
		}
		return dim + l + strings.Join(parts, mid) + r + reset
	}
	row := func(r []string, style string) string {
		var b strings.Builder
		b.WriteString(dim + "│" + reset)
		for j, w := range widths {
			c := ""
			if j < len(r) {
				c = r[j]
			}
			pad := w - textWidth(c)
			left := 0
			if j < len(aligns) {
				a := strings.TrimSpace(aligns[j])
				switch {
				case strings.HasPrefix(a, ":") && strings.HasSuffix(a, ":"):
					left = pad / 2
				case strings.HasSuffix(a, ":"):
					left = pad
				}
			}
			b.WriteString(" " + strings.Repeat(" ", left) + style + c + reset + strings.Repeat(" ", pad-left) + " " + dim + "│" + reset)
		}
		return b.String()
	}
	out := []string{edge("┌", "┬", "┐"), row(all[0], bold), edge("├", "┼", "┤")}
	for _, r := range all[1:] {
		out = append(out, row(r, ""))
	}
	return append(out, edge("└", "┴", "┘"))
}

// cells 拆开表格的一行，\| 不算分隔。
func cells(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "|")
	if strings.HasSuffix(s, "|") && !strings.HasSuffix(s, `\|`) {
		s = s[:len(s)-1]
	}
	var out []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s) && s[i+1] == '|':
			cur.WriteByte('|')
			i++
		case s[i] == '|':
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(s[i])
		}
	}
	return append(out, strings.TrimSpace(cur.String()))
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// textWidth 是终端里占的列数：去掉颜色，东亚宽字符算两格。
func textWidth(s string) int {
	n := 0
	for _, r := range ansiRe.ReplaceAllString(s, "") {
		switch width.LookupRune(r).Kind() {
		case width.EastAsianWide, width.EastAsianFullwidth:
			n += 2
		default:
			n++
		}
	}
	return n
}
