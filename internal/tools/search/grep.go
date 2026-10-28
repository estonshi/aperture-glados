package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/tools/fs"
)

const (
	grepMaxLines    = 1000     // 没给 head_limit 时的上限，防止一次结果把上下文撑爆
	grepMaxLineLen  = 500      // content 模式里单行截断
	grepMaxFileSize = 10 << 20 // 更大的文件多半是生成物或数据，跳过
)

type grepIn struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path,omitempty"`
	Glob       string `json:"glob,omitempty"`
	Type       string `json:"type,omitempty"`
	OutputMode string `json:"output_mode,omitempty"`
	IgnoreCase bool   `json:"-i,omitempty"`
	LineNums   *bool  `json:"-n,omitempty"`
	After      int    `json:"-A,omitempty"`
	Before     int    `json:"-B,omitempty"`
	Context    int    `json:"-C,omitempty"`
	HeadLimit  int    `json:"head_limit,omitempty"`
	Multiline  bool   `json:"multiline,omitempty"`
}

// Grep 的说明和入参说明是系统提示词的一部分，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。
func Grep(ws *fs.Workspace) kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "Grep",
		Description: "Searches file contents with a regular expression (RE2 syntax). Skips files ignored by .gitignore.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {"type": "string", "description": "Regular expression to search for"},
    "path": {"type": "string", "description": "File or directory to search (default: the working directory)"},
    "glob": {"type": "string", "description": "Only search files matching this glob, such as *.go or src/**/*.ts"},
    "type": {"type": "string", "description": "Only search files of this type, such as go, py, js, ts, rust, java"},
    "output_mode": {"type": "string", "enum": ["files_with_matches", "content", "count"], "description": "files_with_matches (default): matching files; content: matching lines; count: matches per file"},
    "-i": {"type": "boolean", "description": "Case-insensitive"},
    "-n": {"type": "boolean", "description": "Show line numbers in content mode (default true)"},
    "-A": {"type": "integer", "description": "Lines to show after each match in content mode"},
    "-B": {"type": "integer", "description": "Lines to show before each match in content mode"},
    "-C": {"type": "integer", "description": "Lines to show before and after each match in content mode"},
    "head_limit": {"type": "integer", "description": "Return at most this many lines or files"},
    "multiline": {"type": "boolean", "description": "Let the pattern match across lines; . also matches newlines"}
  },
  "required": ["pattern"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Parallel,
		Timeout:     60 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in grepIn) (kernel.ToolResult, error) {
		flags := ""
		if in.IgnoreCase {
			flags += "i"
		}
		if in.Multiline {
			flags += "sm"
		}
		expr := in.Pattern
		if flags != "" {
			expr = "(?" + flags + ")" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return kernel.ErrorResult("Invalid regular expression: %v", err), nil
		}
		if in.Glob != "" && !doublestar.ValidatePattern(in.Glob) {
			return kernel.ErrorResult("Invalid glob pattern: %s", in.Glob), nil
		}
		var exts []string
		if in.Type != "" {
			if exts = fileTypes[strings.ToLower(in.Type)]; exts == nil {
				return kernel.ErrorResult("Unknown file type %q. Known types: %s. Use glob instead for other files.", in.Type, knownTypes()), nil
			}
		}
		mode := in.OutputMode
		switch mode {
		case "":
			mode = "files_with_matches"
		case "files_with_matches", "content", "count":
		default:
			return kernel.ErrorResult("output_mode must be files_with_matches, content or count"), nil
		}

		start, err := resolveDir(ws, in.Path)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		fi, err := statDir(start, in.Path)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		root, err := start.Root()
		if err != nil {
			return kernel.ToolResult{}, err
		}
		defer root.Close()

		keep := func(abs string) bool {
			if ws.Hidden(abs) {
				return false // Read 规则挡住的文件，内容也不能经 Grep 漏出去
			}
			rel := relTo(start.Dir, abs) // glob 按文件所在目录（工作目录或额外目录）的相对路径比
			if in.Glob != "" && !globMatch(in.Glob, rel) {
				return false
			}
			if exts != nil && !hasExt(rel, exts) {
				return false
			}
			return true
		}
		var files []string
		if fi.IsDir() {
			err = walk(ctx, start, func(abs string) bool {
				if keep(abs) {
					files = append(files, abs)
				}
				return true
			})
			if err != nil {
				return kernel.ErrorResult("Search failed: %v", err), nil
			}
		} else {
			files = []string{start.Abs()} // 直接点名的文件不按 glob / type 过滤
		}

		before, after := in.Before, in.After
		if in.Context > 0 {
			before, after = in.Context, in.Context
		}
		g := grepper{re: re, multiline: in.Multiline, lineNums: in.LineNums == nil || *in.LineNums, before: before, after: after}
		var matched []fileResult
		for _, abs := range files {
			if ctx.Err() != nil {
				return kernel.ToolResult{}, ctx.Err()
			}
			data, mod, ok := readText(root, relTo(start.Dir, abs))
			if !ok {
				continue
			}
			if r := g.file(ws.Display(abs), data); r.count > 0 {
				r.mod = mod
				matched = append(matched, r)
			}
		}
		if len(matched) == 0 {
			return kernel.TextResult("No matches found."), nil
		}
		return kernel.TextResult(render(mode, matched, in.HeadLimit, before+after > 0)), nil
	})
}

// globMatch 照 rg --glob：不含 / 的模式只比文件名，含 / 的比相对工作目录的路径。
func globMatch(pattern, rel string) bool {
	target := filepath.ToSlash(rel)
	if !strings.Contains(pattern, "/") {
		target = filepath.Base(rel)
	}
	ok, _ := doublestar.Match(pattern, target)
	return ok
}

func hasExt(rel string, exts []string) bool {
	name := strings.ToLower(filepath.Base(rel))
	for _, e := range exts {
		if strings.HasPrefix(e, ".") && strings.HasSuffix(name, e) || name == e {
			return true
		}
	}
	return false
}

// readText 经 os.Root 打开，指向工作目录外的符号链接读不到；二进制和过大的文件跳过。
func readText(root *os.Root, rel string) ([]byte, time.Time, bool) {
	fi, err := root.Stat(rel)
	if err != nil || fi.IsDir() || fi.Size() > grepMaxFileSize {
		return nil, time.Time{}, false
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return nil, time.Time{}, false
	}
	if bytes.IndexByte(data[:min(len(data), 8<<10)], 0) >= 0 {
		return nil, time.Time{}, false
	}
	return data, fi.ModTime(), true
}

type grepper struct {
	re            *regexp.Regexp
	multiline     bool
	lineNums      bool
	before, after int
}

type fileResult struct {
	rel   string
	mod   time.Time
	count int
	lines []string // content 模式的输出行，块之间用 "--" 隔开
}

func (g grepper) file(rel string, data []byte) fileResult {
	r := fileResult{rel: rel}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	hit := make([]bool, len(lines))
	if g.multiline {
		starts := lineStarts(text)
		for _, m := range g.re.FindAllStringIndex(text, -1) {
			r.count++
			first, last := lineOf(starts, m[0]), lineOf(starts, max(m[1]-1, m[0]))
			for i := first; i <= last && i < len(hit); i++ {
				hit[i] = true
			}
		}
	} else {
		for i, l := range lines {
			if g.re.MatchString(l) {
				hit[i] = true
				r.count++
			}
		}
	}
	if r.count == 0 {
		return r
	}
	show := make([]bool, len(lines))
	for i, h := range hit {
		if h {
			for j := max(i-g.before, 0); j <= min(i+g.after, len(lines)-1); j++ {
				show[j] = true
			}
		}
	}
	prev := -2
	for i, s := range show {
		if !s {
			continue
		}
		if prev >= 0 && i != prev+1 && g.before+g.after > 0 {
			r.lines = append(r.lines, "--")
		}
		prev = i
		l := lines[i]
		if rs := []rune(l); len(rs) > grepMaxLineLen {
			l = string(rs[:grepMaxLineLen]) + "…"
		}
		sep := "-"
		if hit[i] {
			sep = ":"
		}
		if g.lineNums {
			r.lines = append(r.lines, fmt.Sprintf("%s%s%d%s%s", rel, sep, i+1, sep, l))
		} else {
			r.lines = append(r.lines, rel+sep+l)
		}
	}
	return r
}

func lineStarts(s string) []int {
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func lineOf(starts []int, off int) int {
	return sort.Search(len(starts), func(i int) bool { return starts[i] > off }) - 1
}

// render 里 files_with_matches 照 Claude Code 按修改时间新的在前，其余按路径排，结果稳定；带上下文时照 rg 用 "--" 分块。
func render(mode string, rs []fileResult, headLimit int, withContext bool) string {
	limit := grepMaxLines
	if headLimit > 0 {
		limit = headLimit
	}
	if mode == "files_with_matches" {
		sort.Slice(rs, func(i, j int) bool {
			if !rs[i].mod.Equal(rs[j].mod) {
				return rs[i].mod.After(rs[j].mod)
			}
			return rs[i].rel < rs[j].rel
		})
	} else {
		sort.Slice(rs, func(i, j int) bool { return rs[i].rel < rs[j].rel })
	}
	var out []string
	for _, r := range rs {
		switch mode {
		case "files_with_matches":
			out = append(out, r.rel)
		case "count":
			out = append(out, fmt.Sprintf("%s:%d", r.rel, r.count))
		case "content":
			if len(out) > 0 && withContext {
				out = append(out, "--")
			}
			out = append(out, r.lines...)
		}
	}
	if len(out) > limit {
		out = append(out[:limit], fmt.Sprintf("(output cut at %d lines; use head_limit, a narrower pattern or a path to see more)", limit))
	}
	return strings.Join(out, "\n") + "\n"
}

func knownTypes() string {
	names := make([]string, 0, len(fileTypes))
	for n := range fileTypes {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// fileTypes 是 rg --type 常用的那部分；扩展名带点，整名（如 Makefile）不带。
var fileTypes = map[string][]string{
	"c":          {".c", ".h"},
	"cpp":        {".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx", ".h"},
	"cs":         {".cs"},
	"css":        {".css", ".scss", ".sass", ".less"},
	"go":         {".go"},
	"html":       {".html", ".htm"},
	"java":       {".java"},
	"js":         {".js", ".jsx", ".mjs", ".cjs"},
	"json":       {".json"},
	"kotlin":     {".kt", ".kts"},
	"lua":        {".lua"},
	"make":       {"makefile", "gnumakefile", ".mk", ".mak"},
	"md":         {".md", ".markdown"},
	"php":        {".php"},
	"proto":      {".proto"},
	"py":         {".py", ".pyi"},
	"rb":         {".rb"},
	"rust":       {".rs"},
	"scala":      {".scala"},
	"sh":         {".sh", ".bash", ".zsh"},
	"sql":        {".sql"},
	"swift":      {".swift"},
	"toml":       {".toml"},
	"ts":         {".ts", ".tsx", ".mts", ".cts"},
	"vue":        {".vue"},
	"xml":        {".xml"},
	"yaml":       {".yaml", ".yml"},
	"dockerfile": {"dockerfile"},
}
