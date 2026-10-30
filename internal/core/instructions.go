package core

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/estonshi/aperture-potatos/ext/memory"

	"github.com/estonshi/aperture-glados/internal/config"
)

// maxImportHops 照 CC：被引用的文件还能再引用，最多 4 层。
const maxImportHops = 4

// instructionFiles 是会话开头注入的指令文件（dev-docs/reminders.md 第 17 条）：每层只取一个，GLADOS.md > AGENTS.md > CLAUDE.md。
type instructionFiles struct{ cfg *config.Config }

type instructionLoader struct {
	cfg     *config.Config
	seen    map[string]bool
	claimed map[string]bool // 用户级的文件和 rules 目录，项目那几层不再当候选
	docs    []memory.InstructionDoc
}

// Load 照 CC 从宽到窄排：公司托管的、用户级、再从根目录往下到 cwd 每一层；rules 跟在它那一层的指令文件后面。
func (in instructionFiles) Load(context.Context, memory.Scope) ([]memory.InstructionDoc, error) {
	c := in.cfg
	l := &instructionLoader{cfg: c, seen: map[string]bool{}, claimed: map[string]bool{}}
	if p := c.ManagedClaudeMD(); p != "" {
		l.add(p, false, 0)
	}
	var user []string
	for _, k := range c.DirKinds() {
		user = append(user, filepath.Join(k.User, instructionName(k)))
	}
	l.pick(user, false)
	userRules := func(k config.DirKind) string { return filepath.Join(k.User, "rules") }
	l.rules(userRules, false)
	for _, k := range c.DirKinds() {
		l.claimed[filepath.Clean(userRules(k))] = true // 走到 home 那层时 ~/.claude 下的是用户级的，前面已经取舍过
	}
	for _, p := range user {
		l.claimed[filepath.Clean(p)] = true
	}
	for _, dir := range ancestors(c.Workdir) {
		var cands []string
		for _, name := range []string{"GLADOS.md", "AGENTS.md"} {
			cands = append(cands, filepath.Join(dir, name), filepath.Join(dir, ".glados", name))
		}
		if c.ClaudeCompat {
			cands = append(cands, filepath.Join(dir, "CLAUDE.md"), filepath.Join(dir, ".claude", "CLAUDE.md"))
		}
		cands = slices.DeleteFunc(cands, func(p string) bool { return l.claimed[p] })
		if got := l.pick(cands, true); filepath.Base(got) == "CLAUDE.md" {
			l.add(filepath.Join(dir, "CLAUDE.local.md"), true, 0) // CC 的个人补充，只跟着 CLAUDE.md 走
		}
		l.rules(func(k config.DirKind) string { return filepath.Join(dir, k.Project, "rules") }, true)
	}
	return l.docs, nil
}

func instructionName(k config.DirKind) string {
	if k.Claude {
		return "CLAUDE.md"
	}
	return "GLADOS.md"
}

// ancestors 是 cwd 和它的各层父目录，照 CC 不含根目录，从上往下排。
func ancestors(dir string) []string {
	var out []string
	for d := dir; filepath.Dir(d) != d; d = filepath.Dir(d) {
		out = append(out, d)
	}
	slices.Reverse(out)
	return out
}

// pick 读候选里第一个有内容的，回它的路径。
func (l *instructionLoader) pick(cands []string, project bool) string {
	for _, p := range cands {
		if l.add(p, project, 0) {
			return p
		}
	}
	return ""
}

// rules 读各套配置的 rules 目录下的 .md，同一相对路径 glados 的为准；带 paths 的要用到才加载，先不读。
func (l *instructionLoader) rules(dirOf func(config.DirKind) string, project bool) {
	taken := map[string]bool{}
	for _, k := range l.cfg.DirKinds() {
		root := dirOf(k)
		if project && l.claimed[filepath.Clean(root)] {
			continue
		}
		var files []string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".md") {
				files = append(files, p)
			}
			return nil
		})
		for _, p := range files {
			rel, _ := filepath.Rel(root, p)
			if taken[rel] {
				continue
			}
			taken[rel] = true
			l.add(p, project, 0)
		}
	}
}

// add 读一个文件和它 @ 引用的文件；读过的、空的、带 paths 的规则不算。项目文件引到 cwd 外面的，项目信任了才读（CC 是单独一个确认）。
func (l *instructionLoader) add(path string, project bool, hops int) bool {
	path = filepath.Clean(path)
	if l.seen[path] {
		return true
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	body, ok := stripFrontmatter(string(b))
	if !ok || strings.TrimSpace(body) == "" {
		return false
	}
	l.seen[path] = true
	l.docs = append(l.docs, memory.InstructionDoc{Source: path, Content: strings.TrimSpace(body)})
	if hops >= maxImportHops {
		return true
	}
	for _, ref := range imports(body) {
		p := l.resolve(ref, filepath.Dir(path))
		if project && !l.cfg.Trusted && !within(p, l.cfg.Workdir) {
			continue
		}
		l.add(p, project, hops+1)
	}
	return true
}

func (l *instructionLoader) resolve(ref, dir string) string {
	switch {
	case strings.HasPrefix(ref, "~/"):
		return filepath.Join(l.cfg.Home, ref[2:])
	case filepath.IsAbs(ref):
		return ref
	}
	return filepath.Join(dir, ref)
}

func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// stripFrontmatter 去掉开头的 --- 块；块里有 paths 的是按路径加载的规则，回 false。
func stripFrontmatter(s string) (string, bool) {
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return s, true
	}
	head, body, ok := strings.Cut(rest, "\n---")
	if !ok {
		return s, true
	}
	for _, line := range strings.Split(head, "\n") {
		if strings.HasPrefix(line, "paths:") {
			return "", false
		}
	}
	return strings.TrimPrefix(strings.TrimPrefix(body, "\r"), "\n"), true
}

var (
	importRef  = regexp.MustCompile(`(?:^|\s)@([^\s` + "`" + `]+)`)
	codeSpan   = regexp.MustCompile("`[^`]*`")
	fenceStart = regexp.MustCompile("^\\s*(```|~~~)")
)

// imports 照 CC 找 @路径：代码块和行内代码里的不算。
func imports(body string) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		if fenceStart.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range importRef.FindAllStringSubmatch(codeSpan.ReplaceAllString(line, ""), -1) {
			out = append(out, strings.TrimRight(m[1], ".,;:)"))
		}
	}
	return out
}
