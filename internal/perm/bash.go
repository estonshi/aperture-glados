package perm

import (
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// commandParts 是一条 Bash 命令拆出来的几个层次：整串、每条管道、每个简单命令（含 $(…)、反引号、子 shell 里的）。
type commandParts struct {
	whole     string
	pipelines []string
	simple    []string
	ok        bool // false 表示解析失败，调用方要朝严格方向处理
}

// splitCommand 用 shell 解析器拆命令，开头的 FOO=1 环境赋值不算进命令；能还原成字面量的词去掉引号和反斜杠，"rm" 和 r'm' 都当 rm 看。
func splitCommand(cmd string) commandParts {
	parts := commandParts{whole: collapse(cmd)}
	f, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return parts
	}
	parts.ok = true
	syntax.Walk(f, func(n syntax.Node) bool {
		switch v := n.(type) {
		case *syntax.CallExpr:
			if len(v.Args) > 0 {
				words := make([]string, len(v.Args))
				for i, w := range v.Args {
					words[i] = wordText(cmd, w)
				}
				parts.simple = append(parts.simple, strings.Join(words, " "))
			}
		case *syntax.BinaryCmd:
			if v.Op == syntax.Pipe || v.Op == syntax.PipeAll {
				parts.pipelines = append(parts.pipelines, collapse(source(cmd, v)))
			}
		}
		return true
	})
	return parts
}

func wordText(src string, w *syntax.Word) string {
	var b strings.Builder
	for _, p := range w.Parts {
		switch v := p.(type) {
		case *syntax.Lit:
			b.WriteString(unescape(v.Value))
		case *syntax.SglQuoted:
			b.WriteString(v.Value)
		case *syntax.DblQuoted:
			for _, q := range v.Parts {
				l, ok := q.(*syntax.Lit)
				if !ok {
					return source(src, w) // 引号里有展开，没法确定字面量，保留原文
				}
				b.WriteString(l.Value)
			}
		default:
			return source(src, w)
		}
	}
	return b.String()
}

// unescape 去掉不在引号里的反斜杠，和 shell 求值时一样：\rm 就是 rm。
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func source(src string, n syntax.Node) string {
	start, end := int(n.Pos().Offset()), int(n.End().Offset())
	if start < 0 || end > len(src) || start > end {
		return ""
	}
	return src[start:end]
}

var spaces = regexp.MustCompile(`\s+`)

func collapse(s string) string { return strings.TrimSpace(spaces.ReplaceAllString(s, " ")) }

// bashPattern 把规则内容编译成全串匹配的正则：* 匹配任意字符；结尾的「 *」也匹配不带参数的命令本身；旧写法「前缀:*」等于「前缀 *」。
func bashPattern(content string) (*regexp.Regexp, error) {
	content = collapse(content) // 拆出来的命令词之间都是单个空格，规则也照此归一
	if p, ok := strings.CutSuffix(content, ":*"); ok {
		content = p + " *"
	}
	tail := ""
	if p, ok := strings.CutSuffix(content, " *"); ok {
		content, tail = p, `(?: .*)?`
	}
	pieces := strings.Split(content, "*")
	for i, p := range pieces {
		pieces[i] = regexp.QuoteMeta(p)
	}
	return regexp.Compile(`(?s)^` + strings.Join(pieces, `.*`) + tail + `$`)
}

// bashDenies：整串、任一管道或任一简单命令命中就算；解析失败也算，宁可多拦。
func bashDenies(re *regexp.Regexp, cmd string) bool {
	p := splitCommand(cmd)
	if !p.ok || re.MatchString(p.whole) {
		return true
	}
	for _, s := range append(p.pipelines, p.simple...) {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// bashAllows：每个简单命令都命中才算，否则 ls && rm -rf x 能借 Bash(ls *) 混过去；解析失败不算。
func bashAllows(re *regexp.Regexp, cmd string) bool {
	p := splitCommand(cmd)
	if !p.ok || len(p.simple) == 0 {
		return false
	}
	return !slices.ContainsFunc(p.simple, func(s string) bool { return !re.MatchString(s) })
}
