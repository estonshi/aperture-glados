package perm

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"

	"github.com/estonshi/aperture-potatos/kernel"
	"mvdan.cc/sh/v3/syntax"
)

// fileCmds 照抄 claude 2.1.312 认的 Bash 文件命令和它们查的规则：sed、cp 这类算写，只查 Edit 规则，不查 Read。
var fileCmds = map[string]string{
	"cd": "Read", "ls": "Read", "find": "Read", "cat": "Read", "head": "Read", "tail": "Read", "sort": "Read", "uniq": "Read",
	"wc": "Read", "cut": "Read", "paste": "Read", "column": "Read", "tr": "Read", "file": "Read", "stat": "Read", "diff": "Read",
	"awk": "Read", "gawk": "Read", "mawk": "Read", "nawk": "Read", "strings": "Read", "hexdump": "Read", "od": "Read",
	"base64": "Read", "nl": "Read", "tac": "Read", "man": "Read", "rev": "Read", "fold": "Read", "expand": "Read",
	"unexpand": "Read", "fmt": "Read", "comm": "Read", "cmp": "Read", "pr": "Read", "numfmt": "Read", "tsort": "Read",
	"grep": "Read", "egrep": "Read", "fgrep": "Read", "rg": "Read", "git": "Read", "jq": "Read",
	"sha256sum": "Read", "sha1sum": "Read", "md5sum": "Read",
	"mkdir": "Edit", "touch": "Edit", "rm": "Edit", "rmdir": "Edit", "mv": "Edit", "cp": "Edit", "sed": "Edit", "tee": "Edit",
}

// bashFileRule 让带路径的 Read / Edit 规则也管 Bash 命令点名的文件；不带路径的规则 claude 也不往 Bash 上套，所以调用方不传。
func bashFileRule(id, kind, pattern string, action kernel.RuleAction, base Base) kernel.ApprovalRule {
	deny := action == kernel.RuleDeny
	match := pathMatch(pattern, "file_path", base.Cwd, deny)
	return kernel.ApprovalRule{ID: id + "#Bash", Tool: "Bash", Action: action, Match: func(v kernel.ToolCallView) bool {
		cmd, ok := field(v, "command")
		if !ok {
			return deny
		}
		paths, ok := bashFiles(cmd, kind, base.Home)
		if !ok {
			return deny
		}
		return slices.ContainsFunc(paths, func(p string) bool {
			in, _ := json.Marshal(map[string]string{"file_path": p})
			return match(kernel.ToolCallView{Name: v.Name, Input: in})
		})
	}}
}

// bashFiles 找出命令里要按 kind 规则查的文件；不复用 writeTargets 是因为这里的路径要展开 $HOME、命令要剥外壳。
func bashFiles(cmd, kind, home string) (paths []string, ok bool) {
	f, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return nil, false
	}
	syntax.Walk(f, func(n syntax.Node) bool {
		switch v := n.(type) {
		case *syntax.Redirect:
			var k string
			switch v.Op {
			case syntax.RdrIn:
				k = "Read"
			case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.RdrClob:
				k = "Edit"
			case syntax.RdrInOut:
				k = kind
			}
			if v.Word != nil && k == kind {
				paths = append(paths, pathWord(cmd, v.Word, home))
			}
		case *syntax.CallExpr:
			words := make([]string, len(v.Args))
			for i, w := range v.Args {
				words[i] = pathWord(cmd, w, home)
			}
			if words = stripWrappers(words); len(words) > 0 && fileCmds[words[0]] == kind {
				paths = append(paths, fileArgs(words[0], words[1:])...)
			}
		}
		return true
	})
	// /dev/null 这类设备背后没有文件，claude 也不查，否则 //** 这种规则会拦下 2>/dev/null。
	return slices.DeleteFunc(paths, func(p string) bool { return p == "" || strings.HasPrefix(p, "/dev/") }), true
}

// pathWord 取一个词作为路径的值：$HOME 和开头的 ~ 换成家目录，别的展开静态定不了，交给 wordText 保留原文。
func pathWord(src string, w *syntax.Word, home string) string {
	var b strings.Builder
	isHome := func(p *syntax.ParamExp) bool {
		s := source(src, p)
		return home != "" && (s == "$HOME" || s == "${HOME}")
	}
	for _, part := range w.Parts {
		switch v := part.(type) {
		case *syntax.Lit:
			b.WriteString(unescape(v.Value))
		case *syntax.SglQuoted:
			b.WriteString(v.Value)
		case *syntax.ParamExp:
			if !isHome(v) {
				return wordText(src, w)
			}
			b.WriteString(home)
		case *syntax.DblQuoted:
			for _, q := range v.Parts {
				switch q := q.(type) {
				case *syntax.Lit:
					b.WriteString(q.Value)
				case *syntax.ParamExp:
					if !isHome(q) {
						return wordText(src, w)
					}
					b.WriteString(home)
				default:
					return wordText(src, w)
				}
			}
		default:
			return wordText(src, w)
		}
	}
	s := b.String()
	if home != "" && (s == "~" || strings.HasPrefix(s, "~/")) {
		s = home + s[1:]
	}
	return s
}

// fileArgs 照 claude 从参数里取路径；拿不准的参数也算进去，对 deny 只会多拦。
func fileArgs(name string, args []string) []string {
	switch name {
	case "find":
		return findArgs(args)
	case "git":
		return gitArgs(args)
	}
	if o, ok := scriptOpts[name]; ok {
		return scriptArgs(args, o)
	}
	return operands(args)
}

// operands 是第一个非选项参数（或 -- 之后）起的所有参数，和 claude 一样不区分后面的选项。
func operands(args []string) []string {
	for i, a := range args {
		if a == "--" {
			return args[i+1:]
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			return args[i:]
		}
	}
	return nil
}

// scriptOpt 是模式或脚本可以改由选项给的命令：text 选项带模式本身，file 选项带脚本文件，给过任一个第一个参数就是文件。
type scriptOpt struct{ text, file []string }

var (
	grepOpts   = scriptOpt{[]string{"-e", "--regexp"}, []string{"-f", "--file"}}
	awkOpts    = scriptOpt{[]string{"-e", "--source"}, []string{"-f", "--file", "-E", "--exec"}}
	scriptOpts = map[string]scriptOpt{
		"grep": grepOpts, "egrep": grepOpts, "fgrep": grepOpts, "rg": grepOpts,
		"awk": awkOpts, "gawk": awkOpts, "mawk": awkOpts, "nawk": awkOpts,
		"sed": {[]string{"-e", "--expression"}, []string{"-f", "--file"}},
		"jq":  {nil, []string{"-f", "--from-file"}},
	}
)

// scriptArgs 跳过写在第一个参数的模式，否则 grep .env README.md 会被 Read(.env) 误拦；-f 带的脚本文件也是读。
func scriptArgs(args []string, o scriptOpt) []string {
	var out []string
	given := false
	rest := func(r []string) []string {
		if !given && len(r) > 0 {
			r = r[1:]
		}
		return append(out, r...)
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return rest(args[i+1:])
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			return rest(args[i:])
		}
		for _, opt := range slices.Concat(o.text, o.file) {
			var val string
			switch long := strings.HasPrefix(opt, "--"); {
			case a == opt && i+1 < len(args):
				val = args[i+1]
				i++
			case long && strings.HasPrefix(a, opt+"="):
				val = a[len(opt)+1:]
			case !long && a != opt && strings.HasPrefix(a, opt):
				val = a[len(opt):]
			default:
				continue
			}
			given = true
			if slices.Contains(o.file, opt) {
				out = append(out, val)
			}
			break
		}
	}
	return out
}

// findPathOpts 是 find 里参数也被 claude 当路径查的判断。
var findPathOpts = []string{"-newer", "-anewer", "-cnewer", "-mnewer", "-samefile", "-path", "-wholename", "-ilname", "-lname", "-ipath", "-iwholename"}

// findArgs 只取表达式前的起点和 findPathOpts 的参数，find . -name .env 这种按名字找的不算点名读 .env。
func findArgs(args []string) []string {
	var out []string
	expr := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--":
			return append(out, args[i+1:]...)
		case a == "-H" || a == "-L" || a == "-P":
		case strings.HasPrefix(a, "-"):
			expr = true
			if slices.Contains(findPathOpts, a) && i+1 < len(args) {
				out = append(out, args[i+1])
				i++
			}
		case !expr:
			out = append(out, a)
		}
	}
	return out
}

// gitValued 是 git 子命令前要另带一个值的全局选项。
var gitValued = []string{"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env", "--attr-source", "--shallow-file"}

// gitArgs 照 claude 只查 git grep 和 git diff 点名的文件，git add .env 这类不读内容的不拦。
func gitArgs(args []string) []string {
	dir := ""
	cd := func(d string) {
		if filepath.IsAbs(d) {
			dir = d
		} else {
			dir = filepath.Join(dir, d)
		}
	}
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		if d, ok := strings.CutPrefix(args[i], "--work-tree="); ok {
			cd(d)
		} else if slices.Contains(gitValued, args[i]) && i+1 < len(args) {
			if args[i] == "-C" || args[i] == "--work-tree" {
				cd(args[i+1])
			}
			i++
		}
	}
	if i == len(args) {
		return nil
	}
	var out []string
	switch args[i] {
	case "grep":
		out = scriptArgs(args[i+1:], grepOpts)
	case "diff":
		dashes := false
		for _, a := range args[i+1:] {
			if !dashes && a == "--" {
				dashes = true
			} else if dashes || a == "-" || !strings.HasPrefix(a, "-") {
				out = append(out, a)
			}
		}
	}
	for j, p := range out {
		if !filepath.IsAbs(p) {
			out[j] = filepath.Join(dir, p) // -C 之后的相对路径相对那个目录
		}
	}
	return out
}
