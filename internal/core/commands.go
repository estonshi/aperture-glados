package core

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/estonshi/aperture-potatos/ext/skills"
)

// commandEntry 是一个命令：文件，或插件 plugin.json 里内联的正文；over 是 plugin.json 对象写法里给的字段。
type commandEntry struct {
	name    string
	path    string
	content string
	over    map[string]any
}

// commandSource 把 commands/ 下的 .md（CC 的老格式）当 skill 用：文件名就是名字，子目录用 : 连起来（dev-docs/reminders.md 第 19 条）。
type commandSource struct {
	list  []skills.Frontmatter
	byKey map[string]skills.Skill
}

// commandName 照内核的命令名规则：CC 的名字大小写都行，这里转小写。
var commandName = regexp.MustCompile(`^[a-z0-9][a-z0-9_:-]{0,63}$`)

// newCommandSource 读出所有命令；名字不合规、没有正文的跳过并警告，同名的留第一个。subst 换插件的变量，不是插件为 nil。
func newCommandSource(entries []commandEntry, subst func(string) string) (*commandSource, []string) {
	s := &commandSource{byKey: map[string]skills.Skill{}}
	var warnings []string
	for _, e := range entries {
		if lower := strings.ToLower(e.name); lower != e.name {
			warnings = append(warnings, fmt.Sprintf("command %s is available as /%s: command names are lowercase", e.name, lower))
		}
		sk, err := e.load(subst)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		if _, dup := s.byKey[sk.Name]; dup {
			continue
		}
		s.byKey[sk.Name] = sk
		s.list = append(s.list, sk.Frontmatter)
	}
	return s, warnings
}

func (e commandEntry) load(subst func(string) string) (skills.Skill, error) {
	where := e.path
	doc := e.content
	if e.path != "" {
		b, err := os.ReadFile(e.path)
		if err != nil {
			return skills.Skill{}, err
		}
		doc = string(b)
	} else {
		where = "plugin.json command " + e.name
	}
	fm, body, err := splitFrontmatter(doc)
	if err != nil {
		return skills.Skill{}, fmt.Errorf("%s: frontmatter: %v", where, err)
	}
	for k, v := range e.over {
		fm[k] = v
	}
	name := strings.ToLower(e.name)
	if !commandName.MatchString(name) {
		return skills.Skill{}, fmt.Errorf("%s: %q is not a usable command name", where, e.name)
	}
	if subst != nil {
		body = subst(body)
	}
	if body == "" {
		return skills.Skill{}, fmt.Errorf("%s: the command is empty", where)
	}
	desc := fmString(fm, "description")
	if desc == "" {
		desc = firstLine(body) // 照 CC：没写描述就用正文第一行
	}
	f := skills.Frontmatter{Name: name, Description: desc, UserInvocable: fmBool(fm, "user-invocable", true),
		ModelInvocable: !fmBool(fm, "disable-model-invocation", false), Location: e.path, Extra: map[string]any{}}
	if f.Location == "" {
		f.Location = where
	}
	if tools, ok := fmList(fm, "allowed-tools"); ok {
		f.AllowedTools = tools
	} else if tools, ok := fmList(fm, "allowedTools"); ok {
		f.AllowedTools = tools
	}
	if hint := cmpString(fmString(fm, "argument-hint"), fmString(fm, "argumentHint")); hint != "" {
		f.Extra["argument-hint"] = hint
	}
	return skills.Skill{Frontmatter: f, Body: body}, nil
}

func cmpString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstLine(body string) string {
	for _, l := range strings.Split(body, "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "#")); l != "" {
			return l
		}
	}
	return ""
}

func (s *commandSource) List(context.Context) ([]skills.Frontmatter, error) { return s.list, nil }

func (s *commandSource) Load(_ context.Context, name string) (*skills.Skill, error) {
	sk, ok := s.byKey[name]
	if !ok {
		return nil, skills.ErrNotFound
	}
	return &sk, nil
}

// Open 照 CC：命令只是一个文件，没有资源。
func (s *commandSource) Open(context.Context, string, string) (io.ReadCloser, error) {
	return nil, skills.ErrNotFound
}

// scanCommands 递归找 dir 下的 .md：子目录照 CC 进名字，用 : 连起来；prefix 是插件名加 :。
func scanCommands(dir, prefix string) []commandEntry {
	var out []commandEntry
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != dir && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(path), ".md") {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil
		}
		name := strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))
		out = append(out, commandEntry{name: prefix + strings.ReplaceAll(name, "/", ":"), path: path})
		return nil
	})
	return out
}
