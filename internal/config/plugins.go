package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// SubagentSpec 是 App 设置里的一个自定义子 agent，字段照 App 的 SubagentSpec。
type SubagentSpec struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Prompt      string   `json:"prompt"`
	Model       string   `json:"model,omitempty"` // 空是跟主 agent，档名是定死那档，auto 由模型挑
	Effort      string   `json:"effort,omitempty"`
	Tools       []string `json:"tools,omitempty"`
	Background  bool     `json:"background,omitempty"`
	Enabled     bool     `json:"enabled"`
}

// PluginRef 是一个候选插件目录；ID 是安装清单里的「名字@市场」，--plugin-dir 和 App 给的没有 ID、不看 enabledPlugins。
type PluginRef struct {
	Root  string
	ID    string
	Scope string // 安装清单里取中的那一条的范围：user / project / local；--plugin-dir 的为空
}

// PluginRefs 是候选插件，同名时排前面的赢：--plugin-dir 和 App 给的，glados 的安装清单，兼容时 Claude 的安装清单（dev-docs/reminders.md 第 19 条）。
func (c *Config) PluginRefs() ([]PluginRef, []string) {
	var out []PluginRef
	var warnings []string
	for _, d := range c.PluginDirs {
		out = append(out, PluginRef{Root: d})
	}
	for _, k := range c.DirKinds() {
		refs, w, err := c.installedPlugins(filepath.Join(k.User, "plugins"))
		if err != nil {
			warnings = append(warnings, err.Error())
		}
		warnings = append(warnings, w...)
		out = append(out, refs...)
	}
	return out, warnings
}

// installedPlugins 读 CC 的 installed_plugins.json（v2）：用户级的都算，project / local 级的只算装给这个项目的，同一个插件取最具体的那一条。
// installPath 只认 plugins/cache 里的目录：清单是外部数据，指到别处就等于让它给会话装 hook 和 MCP。
func (c *Config) installedPlugins(dir string) ([]PluginRef, []string, error) {
	path := filepath.Join(dir, "installed_plugins.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil
	}
	var doc struct {
		Plugins map[string][]struct {
			Scope       string `json:"scope"`
			InstallPath string `json:"installPath"`
			ProjectPath string `json:"projectPath"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("%s: %v", path, err)
	}
	rank := map[string]int{"local": 3, "project": 2, "user": 1, "": 1}
	ids := make([]string, 0, len(doc.Plugins))
	for id := range doc.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []PluginRef
	var warnings []string
	cache := filepath.Join(dir, "cache")
	for _, id := range ids {
		best, root, scope := 0, "", ""
		for _, r := range doc.Plugins[id] {
			if r.InstallPath == "" || rank[r.Scope] <= best {
				continue
			}
			if r.Scope == "project" || r.Scope == "local" {
				if p := filepath.Clean(r.ProjectPath); p != c.ProjectRoot() && p != c.Workdir {
					continue
				}
			}
			best, root, scope = rank[r.Scope], r.InstallPath, cmp.Or(r.Scope, "user")
		}
		if root == "" {
			continue
		}
		if !filepath.IsAbs(root) {
			root = filepath.Join(dir, root)
		}
		if !inDir(cache, root) {
			warnings = append(warnings, fmt.Sprintf("%s: plugin %s points outside the plugin cache", path, id))
			continue
		}
		out = append(out, PluginRef{Root: root, ID: id, Scope: scope})
	}
	return out, warnings, nil
}

// inDir 报 p 是不是在 dir 里面（按路径算，不跟符号链接）。
func inDir(dir, p string) bool {
	r, err := filepath.Rel(dir, p)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}

var pluginIDBad = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// PluginDataDir 是插件的 ${CLAUDE_PLUGIN_DATA}：照 CC 按插件 id 分目录，但放在 glados 的配置目录里，不往 ~/.claude 写。
func (c *Config) PluginDataDir(id string) string {
	return filepath.Join(c.ConfigDir, "plugins", "data", pluginIDBad.ReplaceAllString(id, "-"))
}

// AgentDirs 是子 agent 定义的目录，同名时排前面的赢：每一套里项目级（cwd 往上到仓库根、再是 --add-dir）压用户级，glados 的一套在 Claude 的前面。
func (c *Config) AgentDirs() []SkillDir {
	var out []SkillDir
	for _, d := range c.DirKinds() {
		for _, dir := range append(c.ProjectDirs(), c.ExtraDirs...) {
			out = append(out, SkillDir{filepath.Join(dir, d.Project, "agents"), "projectSettings", false})
		}
		out = append(out, SkillDir{filepath.Join(d.User, "agents"), "userSettings", false})
	}
	return out
}
