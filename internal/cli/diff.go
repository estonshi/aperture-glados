package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	green      = "\x1b[32m"
	diffCtx    = 3  // 改动前后各留几行没变的
	resultMax  = 20 // 结果里的 diff 最多画几行，审批里的不截断
	lcsMaxCell = 4_000_000
)

// diffLine 是 diff 的一行：op 是 ' '、'-'、'+'，行号从 1 开始，0 表示不知道。
type diffLine struct {
	op           byte
	text         string
	oldNo, newNo int
}

func splitText(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

// lineDiff 先去掉相同的头尾再做 LCS；剩下的太大就整段算删了再加，免得大文件吃光内存。
func lineDiff(a, b []string, start int) []diffLine {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	var out []diffLine
	i, j := 0, 0
	add := func(op byte, text string) {
		l := diffLine{op: op, text: text}
		if start > 0 {
			if op != '+' {
				l.oldNo = start + i
			}
			if op != '-' {
				l.newNo = start + j
			}
		}
		switch op {
		case ' ':
			i, j = i+1, j+1
		case '-':
			i++
		case '+':
			j++
		}
		out = append(out, l)
	}
	for _, l := range a[:pre] {
		add(' ', l)
	}
	if (len(ma)+1)*(len(mb)+1) > lcsMaxCell {
		for _, l := range ma {
			add('-', l)
		}
		for _, l := range mb {
			add('+', l)
		}
	} else {
		n, m := len(ma), len(mb)
		dp := make([]int32, (n+1)*(m+1)) // dp[x][y] 是 ma[x:] 和 mb[y:] 的最长公共子序列
		at := func(x, y int) *int32 { return &dp[x*(m+1)+y] }
		for x := n - 1; x >= 0; x-- {
			for y := m - 1; y >= 0; y-- {
				if ma[x] == mb[y] {
					*at(x, y) = *at(x+1, y+1) + 1
				} else {
					*at(x, y) = max(*at(x+1, y), *at(x, y+1))
				}
			}
		}
		x, y := 0, 0
		for x < n || y < m {
			switch {
			case x < n && y < m && ma[x] == mb[y]:
				add(' ', ma[x])
				x, y = x+1, y+1
			case x < n && (y == m || *at(x+1, y) >= *at(x, y+1)): // 一样长时先删后加
				add('-', ma[x])
				x++
			default:
				add('+', mb[y])
				y++
			}
		}
	}
	for _, l := range a[len(a)-suf:] {
		add(' ', l)
	}
	return out
}

// diffCount 数加了几行、删了几行。
func diffCount(lines []diffLine) (added, removed int) {
	for _, l := range lines {
		switch l.op {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return
}

// formatDiff 只留改动和前后几行，隔开的段之间画 ⋮；limit 为 0 不截断。
func formatDiff(lines []diffLine, indent string, limit int) []string {
	keep := make([]bool, len(lines))
	for k, l := range lines {
		if l.op != ' ' {
			for c := max(k-diffCtx, 0); c <= min(k+diffCtx, len(lines)-1); c++ {
				keep[c] = true
			}
		}
	}
	width := 0
	for _, l := range lines {
		width = max(width, len(strconv.Itoa(max(l.oldNo, l.newNo))))
	}
	var out []string
	gap := false
	for k, l := range lines {
		if !keep[k] {
			gap = len(out) > 0
			continue
		}
		if gap {
			out = append(out, dim+indent+strings.Repeat(" ", width)+"⋮"+reset)
			gap = false
		}
		num, no := "", l.newNo
		if l.op == '-' {
			no = l.oldNo
		}
		if no > 0 {
			num = fmt.Sprintf("%*d ", width, no)
		}
		switch l.op {
		case '-':
			out = append(out, red+indent+num+"- "+l.text+reset)
		case '+':
			out = append(out, green+indent+num+"+ "+l.text+reset)
		default:
			out = append(out, indent+dim+num+reset+"  "+l.text)
		}
	}
	if limit > 0 && len(out) > limit {
		out = append(out[:limit], dim+indent+fmt.Sprintf("… +%d lines", len(out)-limit)+reset)
	}
	return out
}

type editIn struct {
	FilePath   string `json:"file_path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	Content    string `json:"content"`
	ReplaceAll bool   `json:"replace_all"`
}

// fileDiff 算 Edit / Write 要改的内容和文件名；before 为真时文件还没改（审批时），否则已经改完（看结果时）。不是这两个工具返回 nil。
func fileDiff(workdir, tool string, input json.RawMessage, before bool) (string, []diffLine) {
	var in editIn
	if json.Unmarshal(input, &in) != nil || in.FilePath == "" {
		return "", nil
	}
	path := in.FilePath
	if !filepath.IsAbs(path) {
		path = filepath.Join(workdir, path)
	}
	data, _ := os.ReadFile(path)
	content := string(data)
	switch tool {
	case "Edit":
		if in.OldString == "" || in.OldString == in.NewString {
			return "", nil
		}
		return in.FilePath, lineDiff(splitText(in.OldString), splitText(in.NewString), editLine(content, in, before))
	case "Write":
		if !before {
			return "", nil // 改完就没有原来的内容了，结果里只给工具的一行摘要
		}
		return in.FilePath, lineDiff(splitText(content), splitText(in.Content), 1)
	}
	return "", nil
}

// editLine 找改动在文件里的起始行；找不到或者不止一处（replace_all、改完的内容在别处也有）就不标行号。
func editLine(content string, in editIn, before bool) int {
	s := in.NewString
	if before {
		s = in.OldString
	}
	if strings.Contains(content, "\r\n") && !strings.Contains(s, "\r\n") {
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	if in.ReplaceAll || s == "" || strings.Count(content, s) != 1 {
		return 0
	}
	return strings.Count(content[:strings.Index(content, s)], "\n") + 1
}

// changeSummary 照 Claude Code 写成「Updated 文件 with 2 additions and 1 removal」。
func changeSummary(path string, lines []diffLine) string {
	added, removed := diffCount(lines)
	plural := func(n int, one, many string) string {
		if n == 1 {
			return "1 " + one
		}
		return strconv.Itoa(n) + " " + many
	}
	return "Updated " + path + " with " + plural(added, "addition", "additions") + " and " + plural(removed, "removal", "removals")
}
