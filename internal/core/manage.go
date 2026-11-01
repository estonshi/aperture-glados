package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
)

// glados plugin / agents / skills 这几个管理命令用的：只读配置算列表，不建 agent、不连 MCP（dev-docs/07-cli.md §7.4）。

// PluginListing 是 glados plugin list 的一行；Source 是 installed（安装清单里的）或 dir（--plugin-dir 给的，总是开）。
type PluginListing struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Scope   string `json:"scope,omitempty"`
	Enabled bool   `json:"enabled"`
	Source  string `json:"source"`
	Path    string `json:"path"`
}

// ListPlugins 列出候选插件和它们在当前项目里开没开，判法和装配时一样。
func ListPlugins(cfg *config.Config) ([]PluginListing, []string) {
	refs, warnings := cfg.PluginRefs()
	enabled := pluginSwitches(cfg)
	var out []PluginListing
	seen := map[string]bool{}
	for _, ref := range refs {
		root := filepath.Clean(ref.Root)
		if seen[root] {
			continue
		}
		seen[root] = true
		m, err := readManifest(root)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("plugin %s: %v", root, err))
			continue
		}
		name := m.Name
		if name == "" {
			name, _, _ = strings.Cut(ref.ID, "@")
		}
		l := PluginListing{ID: cmp.Or(ref.ID, name), Name: cmp.Or(name, filepath.Base(root)), Version: m.Version, Scope: ref.Scope, Path: root, Source: "installed", Enabled: true}
		if ref.ID == "" {
			l.Source = "dir"
		} else {
			l.Enabled = pluginOn(enabled, ref.ID, m)
		}
		out = append(out, l)
	}
	return out, warnings
}

// SettingsFile 是 glados plugin enable / disable 写的那份 settings：user 在配置目录，project 在 cwd 的 .glados，local 在仓库根，和读的时候一样。
func SettingsFile(cfg *config.Config, scope string) (string, error) {
	switch scope {
	case "user":
		return filepath.Join(cfg.ConfigDir, "settings.json"), nil
	case "project":
		return filepath.Join(cfg.Workdir, ".glados", "settings.json"), nil
	case "local":
		return cfg.LocalSettingsPath(), nil
	}
	return "", fmt.Errorf("unknown scope %q (want user, project or local)", scope)
}

// SetPluginEnabled 改一个装好的插件的开关；scope 为空时写在它安装的范围，返回写的文件。
func SetPluginEnabled(cfg *config.Config, id, scope string, on bool) (string, error) {
	refs, _ := cfg.PluginRefs()
	var ref *config.PluginRef
	for i := range refs {
		if refs[i].ID == id {
			ref = &refs[i]
			break
		}
	}
	if ref == nil {
		return "", fmt.Errorf("plugin %s is not installed", id)
	}
	path, err := SettingsFile(cfg, cmp.Or(scope, ref.Scope, "user"))
	if err != nil {
		return "", err
	}
	return path, perm.SetEnabledPlugin(path, id, on)
}

// AgentListing 是 glados agents list 的一行。
type AgentListing struct {
	Name        string `json:"name"`
	Source      string `json:"source"`
	Model       string `json:"model,omitempty"`
	Description string `json:"description"`
	Path        string `json:"path,omitempty"`
}

// ListAgents 按实际生效的定义列子 agent，和 session/info 的 agents 同一个算法。
func ListAgents(cfg *config.Config) ([]AgentListing, []string) {
	plugins := loadPlugins(cfg)
	custom, warnings := customAgents(cfg, plugins.agents)
	opts, _, _ := subagentOptions(cfg, nil, custom) // provider 只在调用子 agent 时才用；没配的档的告警这里不报，档位常由宿主开会话时才给
	first := map[string]customAgent{}
	for _, a := range custom {
		if _, dup := first[a.def.Name]; !dup {
			first[a.def.Name] = a
		}
	}
	out := make([]AgentListing, 0, len(opts.Defs))
	for _, d := range opts.Defs {
		l := AgentListing{Name: d.Name, Source: "builtIn", Description: d.Description}
		if a, ok := first[d.Name]; ok {
			l.Source, l.Model, l.Path = a.scope, a.model, a.path
		}
		out = append(out, l)
	}
	return out, append(plugins.warnings, warnings...)
}

// SkillListing 是 glados skills list 的一行。
type SkillListing struct {
	Name        string `json:"name"`
	Source      string `json:"source"`
	Description string `json:"description"`
	Path        string `json:"path,omitempty"`
}

// ListSkills 列出生效的技能和命令，同名的只留排前面的，和 session/info 的 skills 同一个算法。
func ListSkills(ctx context.Context, cfg *config.Config) ([]SkillListing, []string) {
	plugins := loadPlugins(cfg)
	sd, warnings := skillDirs(cfg)
	sd = append(sd, plugins.skills...)
	var out []SkillListing
	taken := map[string]bool{}
	for _, d := range sd {
		list, err := d.src.List(ctx)
		if err != nil {
			continue
		}
		for _, fm := range list {
			if taken[fm.Name] {
				continue
			}
			taken[fm.Name] = true
			out = append(out, SkillListing{Name: fm.Name, Source: d.Scope, Description: fm.Description, Path: fm.Location})
		}
	}
	return out, append(plugins.warnings, warnings...)
}

// ExtensionDir 是 glados agents / skills create、remove 用的目录：project 在 cwd 的 .glados 下，user 在配置目录下。
func ExtensionDir(cfg *config.Config, kind, scope string) (string, error) {
	switch scope {
	case "project":
		return filepath.Join(cfg.Workdir, ".glados", kind), nil
	case "user":
		return filepath.Join(cfg.ConfigDir, kind), nil
	}
	return "", fmt.Errorf("unknown scope %q (want project or user)", scope)
}

// CreateAgent 写一份子 agent 定义，已有同名文件就报错；返回写的路径。
func CreateAgent(cfg *config.Config, scope, name, description string, tools []string, model, prompt string) (string, error) {
	if !agentName.MatchString(name) {
		return "", fmt.Errorf("%q is not a usable subagent name (letters, digits, - and _)", name)
	}
	if strings.TrimSpace(description) == "" {
		return "", errors.New("a subagent needs a description (-d): what it does and when to use it")
	}
	dir, err := ExtensionDir(cfg, "agents", scope)
	if err != nil {
		return "", err
	}
	var fm strings.Builder
	fmt.Fprintf(&fm, "---\nname: %s\ndescription: %s\n", name, oneLine(description))
	if len(tools) > 0 {
		fmt.Fprintf(&fm, "tools: %s\n", strings.Join(tools, ", "))
	}
	if model != "" {
		fmt.Fprintf(&fm, "model: %s\n", model)
	}
	fm.WriteString("---\n")
	return createFile(filepath.Join(dir, name+".md"), fm.String()+prompt)
}

// CreateSkill 写一个技能目录和其中的 SKILL.md，已有同名技能就报错；返回 SKILL.md 的路径。
func CreateSkill(cfg *config.Config, scope, name, description, body string) (string, error) {
	if !skillNameRe.MatchString(name) {
		return "", fmt.Errorf("%q is not a usable skill name (lowercase letters, digits and single hyphens)", name)
	}
	if strings.TrimSpace(description) == "" {
		return "", errors.New("a skill needs a description (-d): what it does and when to use it")
	}
	dir, err := ExtensionDir(cfg, "skills", scope)
	if err != nil {
		return "", err
	}
	return createFile(filepath.Join(dir, name, "SKILL.md"), fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n%s", name, oneLine(description), body))
}

// RemoveExtension 删 glados 用户级或项目级的子 agent 文件、技能目录；scope 为空时在两处找，两处都有就要指明。
func RemoveExtension(cfg *config.Config, kind, scope, name string) (string, error) {
	scopes := []string{"project", "user"}
	if scope != "" {
		scopes = []string{scope}
	}
	var found []string
	for _, s := range scopes {
		dir, err := ExtensionDir(cfg, kind, s)
		if err != nil {
			return "", err
		}
		p := filepath.Join(dir, name+".md")
		if kind == "skills" {
			p = filepath.Join(dir, name)
			if _, err := os.Stat(filepath.Join(p, "SKILL.md")); err != nil {
				continue
			}
		} else if _, err := os.Stat(p); err != nil {
			continue
		}
		found = append(found, p)
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no %s named %s in glados's %s directories; built-in, plugin and Claude ones are not removed here", strings.TrimSuffix(kind, "s"), name, strings.Join(scopes, " or "))
	case 1:
		return found[0], os.RemoveAll(found[0])
	}
	return "", fmt.Errorf("%s exists in both %s; pick one with -s project or -s user", name, strings.Join(found, " and "))
}

// skillNameRe 和 potatOS 技能扩展认的名字一样。
var skillNameRe = regexp.MustCompile(`^[a-z0-9](?:-?[a-z0-9])*$`)

// oneLine 把说明压成一行；带 YAML 特殊写法的加引号，不然 frontmatter 读不回来。
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if strings.ContainsAny(s[:1], "-?:,[]{}#&*!|>'\"%@`") || strings.Contains(s, ": ") || strings.Contains(s, " #") {
		b, _ := json.Marshal(s)
		return string(b)
	}
	return s
}

// createFile 只新建不覆盖。
func createFile(path, content string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("%s already exists", path)
	}
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		return "", err
	}
	return path, f.Close()
}
