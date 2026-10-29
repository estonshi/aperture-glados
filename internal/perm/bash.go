package perm

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// commandParts 是一条 Bash 命令拆出来的几个层次：每条管道（原文和规整后的连续几段）、每个简单命令（含 $(…)、反引号、子 shell 里的）。
type commandParts struct {
	pipelines []string
	simple    []string
	calls     []callInfo // 和 simple 一一对应，规则匹配用
	ok        bool       // false 表示解析失败，调用方要朝严格方向处理
}

// callInfo 是一个简单命令照 Claude Code 匹配规则要用的东西：开头赋值的变量名、去掉引号的各个词、各个词在原文里的起止。
type callInfo struct {
	assigns    []string
	words      []string
	start, end []int
}

// splitCommand 用 shell 解析器拆命令，开头的 FOO=1 环境赋值不算进命令；能还原成字面量的词去掉引号和反斜杠，"rm" 和 r'm' 都当 rm 看。
func splitCommand(cmd string) commandParts {
	var parts commandParts
	f, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return parts
	}
	parts.ok = true
	syntax.Walk(f, func(n syntax.Node) bool {
		switch v := n.(type) {
		case *syntax.CallExpr:
			if len(v.Args) > 0 {
				var c callInfo
				for _, a := range v.Assigns {
					if a.Name != nil {
						c.assigns = append(c.assigns, a.Name.Value)
					}
				}
				for _, w := range v.Args {
					c.words = append(c.words, wordText(cmd, w))
					c.start, c.end = append(c.start, int(w.Pos().Offset())), append(c.end, int(w.End().Offset()))
				}
				parts.simple = append(parts.simple, strings.Join(c.words, " "))
				parts.calls = append(parts.calls, c)
			}
		case *syntax.BinaryCmd:
			if v.Op == syntax.Pipe || v.Op == syntax.PipeAll {
				parts.pipelines = append(parts.pipelines, collapse(source(cmd, v)))
				parts.pipelines = append(parts.pipelines, pipeRuns(cmd, v)...)
			}
		}
		return true
	})
	return parts
}

// pipeRuns 把管道拆成各段、每段像简单命令一样规整（去掉开头赋值、剥外壳），再拼出连续两段以上的组合，跨管道的 deny 规则也拦 FOO=1 curl x | bash。
func pipeRuns(src string, b *syntax.BinaryCmd) []string {
	var stages []string
	var flatten func(s *syntax.Stmt)
	flatten = func(s *syntax.Stmt) {
		if inner, ok := s.Cmd.(*syntax.BinaryCmd); ok && (inner.Op == syntax.Pipe || inner.Op == syntax.PipeAll) {
			flatten(inner.X)
			flatten(inner.Y)
			return
		}
		if call, ok := s.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			words := make([]string, len(call.Args))
			for i, w := range call.Args {
				words[i] = wordText(src, w)
			}
			stages = append(stages, strings.Join(stripWrappers(words), " "))
			return
		}
		stages = append(stages, collapse(source(src, s)))
	}
	flatten(b.X)
	flatten(b.Y)
	var runs []string
	for i := range stages {
		for j := i + 2; j <= len(stages); j++ {
			runs = append(runs, strings.Join(stages[i:j], " | "))
		}
	}
	return runs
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

// bashPattern 把规则内容编译成全串匹配的正则：* 匹配任意字符；结尾的「 *」是规则里唯一的通配时，也匹配不带参数的命令本身（Claude Code 文档）；旧写法「前缀:*」等于「前缀 *」。
func bashPattern(content string) (*regexp.Regexp, error) {
	content = collapse(content) // 拆出来的命令词之间都是单个空格，规则也照此归一
	if p, ok := strings.CutSuffix(content, ":*"); ok {
		content = p + " *"
	}
	tail := ""
	if p, ok := strings.CutSuffix(content, " *"); ok && !strings.Contains(p, "*") {
		content, tail = p, `(?: .*)?`
	}
	pieces := strings.Split(content, "*")
	for i, p := range pieces {
		pieces[i] = regexp.QuoteMeta(p)
	}
	return regexp.Compile(`(?s)^` + strings.Join(pieces, `.*`) + tail + `$`)
}

// bashDenies：任一管道或任一简单命令命中就算，整条命令也比一次；解析失败时照 claude 按引号切段再比。exact 是规则里没有 *。
func bashDenies(re *regexp.Regexp, exact bool, cmd string) bool {
	whole := strings.TrimSpace(cmd)
	if !exact {
		whole = collapse(cmd)
	}
	if re.MatchString(whole) {
		return true
	}
	p := splitCommand(cmd)
	calls := p.calls
	if !p.ok {
		calls = lenientCalls(cmd)
	}
	if slices.ContainsFunc(p.pipelines, re.MatchString) {
		return true
	}
	return slices.ContainsFunc(calls, func(c callInfo) bool { return re.MatchString(ruleForm(cmd, c, exact, true)) })
}

// ruleForm 是一个简单命令拿去比规则的写法，照实测 claude 2.1.312：命令名去掉引号和外壳（deny 还换成文件名），
// 后面的部分按原文不去引号，通配规则合并空白、精确规则只去掉两头的空白。
func ruleForm(src string, c callInfo, exact, deny bool) string {
	k := len(c.words) - len(unwrap(c.words))
	if k >= len(c.words) {
		return ""
	}
	name := c.words[k]
	if deny {
		name = path.Base(name)
	}
	form := name + src[c.end[k]:c.end[len(c.end)-1]]
	if exact {
		return strings.TrimSpace(form)
	}
	return collapse(form)
}

// lenientCalls 在命令解析不了时照 claude 的做法切段：引号里的分隔符不算，没闭合的引号一直延到结尾。
func lenientCalls(cmd string) []callInfo {
	var calls []callInfo
	var cur callInfo
	var word strings.Builder
	start, inWord, quote := 0, false, byte(0)
	begin := func(i int) {
		if !inWord {
			inWord, start = true, i
		}
	}
	endWord := func(i int) {
		if !inWord {
			return
		}
		if raw := cmd[start:i]; len(cur.words) == 0 && assignName.MatchString(raw) {
			cur.assigns = append(cur.assigns, raw[:strings.IndexByte(raw, '=')])
		} else {
			cur.words, cur.start, cur.end = append(cur.words, word.String()), append(cur.start, start), append(cur.end, i)
		}
		word.Reset()
		inWord = false
	}
	endCall := func() {
		if len(cur.words) > 0 {
			calls = append(calls, cur)
		}
		cur = callInfo{}
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word.WriteByte(c)
			}
		case c == '\'' || c == '"':
			begin(i)
			quote = c
		case c == '\\' && i+1 < len(cmd):
			begin(i)
			i++
			word.WriteByte(cmd[i])
		case c == ' ' || c == '\t':
			endWord(i)
		case c == ';' || c == '\n' || c == '|' || (c == '&' && (i == 0 || (cmd[i-1] != '>' && cmd[i-1] != '<'))):
			endWord(i)
			endCall()
			if i+1 < len(cmd) && (cmd[i+1] == '&' || cmd[i+1] == '|') {
				i++ // &&、||、|&
			}
		default:
			begin(i)
			word.WriteByte(c)
		}
	}
	endWord(len(cmd))
	endCall()
	return calls
}

var assignName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// stripWrappers 是 deny 用的规整：剥掉外壳后，命令名写成路径的换成文件名（实测 claude 2.1.312 的 deny 规则也拦 /usr/bin/rm）。
func stripWrappers(words []string) []string {
	words = slices.Clone(unwrap(words))
	if len(words) > 0 {
		words[0] = path.Base(words[0])
	}
	return words
}

// unwrap 照 Claude Code 剥掉只改变运行方式的外壳（timeout 30 rm 当 rm 看），命令本身照原样，allow 规则只用这一步。
func unwrap(words []string) []string {
	for len(words) > 0 {
		next := 1
		switch path.Base(words[0]) {
		case "timeout":
			next = skipOptions(words, "-s", "-k", "--signal", "--kill-after") + 1 // 选项后面还有一个时长
		case "nice":
			next = skipOptions(words, "-n", "--adjustment")
		case "stdbuf":
			next = skipOptions(words, "-i", "-o", "-e", "--input", "--output", "--error")
		case "time", "nohup", "builtin", "noglob":
			next = skipOptions(words)
		case "command":
			if len(words) > 1 && (words[1] == "-v" || words[1] == "-V") {
				return words // 查命令在哪，不运行它
			}
			next = skipOptions(words)
		case "xargs":
			if len(words) > 1 && strings.HasPrefix(words[1], "-") {
				return words // 带选项的 xargs 照 Claude Code 不剥
			}
		default:
			return words
		}
		words = words[min(next, len(words)):]
	}
	return words
}

// skipOptions 返回外壳后面第一个不是选项的位置；withArg 里的选项另带一个参数。
func skipOptions(words []string, withArg ...string) int {
	i := 1
	for i < len(words) && strings.HasPrefix(words[i], "-") {
		if slices.Contains(withArg, words[i]) {
			i++
		}
		i++
	}
	return i
}

// bashAllows：每个简单命令剥掉外壳后都命中才算，否则 ls && rm -rf x 能借 Bash(ls *) 混过去；开头赋值了 safeEnv 以外的变量不算，解析失败也不算。
func bashAllows(re *regexp.Regexp, exact bool, cmd string) bool {
	p := splitCommand(cmd)
	if !p.ok || len(p.calls) == 0 {
		return false
	}
	return !slices.ContainsFunc(p.calls, func(c callInfo) bool {
		return slices.ContainsFunc(c.assigns, func(v string) bool { return !safeEnv[v] }) || !re.MatchString(ruleForm(cmd, c, exact, false))
	})
}

// safeEnv 是 allow 规则能越过的开头赋值，照实测 claude 2.1.312 的名单；不在名单里的变量要问人（FOO、PATH、NODE_OPTIONS 都问）。
var safeEnv = map[string]bool{
	"NODE_ENV": true, "CI": true, "TZ": true, "LANG": true, "LANGUAGE": true, "LC_ALL": true, "LC_CTYPE": true,
	"TERM": true, "COLORTERM": true, "NO_COLOR": true, "FORCE_COLOR": true, "RUST_LOG": true, "RUST_BACKTRACE": true,
	"GOOS": true, "GOARCH": true, "CGO_ENABLED": true, "PYTHONUNBUFFERED": true, "PYTHONDONTWRITEBYTECODE": true,
}
