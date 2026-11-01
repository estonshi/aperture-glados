package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/estonshi/aperture-potatos/ext/skills"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
)

// PluginInfo 是会话信息面板里的一个插件。
type PluginInfo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// pluginSet 是这次启用的插件带来的东西（dev-docs/reminders.md 第 19 条）。
type pluginSet struct {
	info     []PluginInfo
	skills   []skillDir
	agents   []customAgent
	hooks    []perm.HookSource
	mcp      []config.MCPServer
	bin      []string
	warnings []string
}

type pluginManifest struct {
	Name           string          `json:"name"`
	Version        string          `json:"version"`
	DefaultEnabled *bool           `json:"defaultEnabled"`
	Commands       json.RawMessage `json:"commands"`
	Skills         json.RawMessage `json:"skills"`
	Agents         json.RawMessage `json:"agents"`
	Hooks          json.RawMessage `json:"hooks"`
	MCPServers     json.RawMessage `json:"mcpServers"`
	UserConfig     json.RawMessage `json:"userConfig"`
}

// pluginSwitches 是各处 enabledPlugins 合起来的开关：托管的压过各份 settings，settings 里高优先级的赢。
func pluginSwitches(cfg *config.Config) map[string]bool {
	enabled := map[string]bool{}
	if policy, err := perm.LoadPolicy(cfg.PolicyPaths); err == nil && policy.EnabledPlugins != nil {
		enabled = policy.EnabledPlugins
	}
	layered, _ := perm.LoadSettings(settingsFiles(cfg), cfg.Workdir, cfg.Home)
	for id, on := range layered.EnabledPlugins {
		if _, ok := enabled[id]; !ok {
			enabled[id] = on
		}
	}
	return enabled
}

// pluginOn 是装好的插件开没开：没写开关的照 CC 看清单的 defaultEnabled。
func pluginOn(enabled map[string]bool, id string, m pluginManifest) bool {
	if on, ok := enabled[id]; ok {
		return on
	}
	return m.DefaultEnabled == nil || *m.DefaultEnabled
}

// pluginName 照 CC：不能有空格、@、:、路径分隔符。
var pluginName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// loadPlugins 找出启用的插件并读出各部分：装好的看托管策略和各份 settings 的 enabledPlugins（没写的照 CC 看清单的 defaultEnabled），--plugin-dir 和 App 给的总是开。
func loadPlugins(cfg *config.Config) pluginSet {
	var set pluginSet
	refs, w := cfg.PluginRefs()
	set.warnings = append(set.warnings, w...)
	if len(refs) == 0 {
		return set
	}
	enabled := pluginSwitches(cfg)
	seenRoot, seenName := map[string]bool{}, map[string]bool{}
	for _, ref := range refs {
		root := filepath.Clean(ref.Root)
		if seenRoot[root] {
			continue
		}
		seenRoot[root] = true
		m, err := readManifest(root)
		if err != nil {
			set.warnings = append(set.warnings, fmt.Sprintf("plugin %s: %v", root, err))
			continue
		}
		if ref.ID != "" && !pluginOn(enabled, ref.ID, m) {
			continue
		}
		name := m.Name
		if name == "" {
			name, _, _ = strings.Cut(ref.ID, "@")
		}
		name = cmp.Or(name, filepath.Base(root))
		if !pluginName.MatchString(name) {
			set.warnings = append(set.warnings, fmt.Sprintf("plugin %s: %q is not a usable plugin name", root, name))
			continue
		}
		if seenName[name] {
			continue
		}
		seenName[name] = true
		p := &pluginLoader{cfg: cfg, root: root, name: name, id: cmp.Or(ref.ID, name), m: m}
		p.load(&set)
		set.warnings = append(set.warnings, p.warnings...)
	}
	return set
}

func readManifest(root string) (pluginManifest, error) {
	var m pluginManifest
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return m, fmt.Errorf("not a directory")
	}
	raw, err := os.ReadFile(filepath.Join(root, ".claude-plugin", "plugin.json"))
	if err != nil {
		return m, nil // 照 CC 清单可以没有，按默认目录加载
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("plugin.json: %v", err)
	}
	return m, nil
}

type pluginLoader struct {
	cfg            *config.Config
	root, name, id string
	m              pluginManifest
	warnings       []string
}

func (p *pluginLoader) warn(format string, args ...any) {
	p.warnings = append(p.warnings, fmt.Sprintf("plugin %s: ", p.name)+fmt.Sprintf(format, args...))
}

func (p *pluginLoader) load(set *pluginSet) {
	if len(p.m.UserConfig) > 0 && string(p.m.UserConfig) != "null" {
		p.warn("userConfig is not supported; ${user_config.*} expands to empty")
	}
	prefix := strings.ToLower(p.name) + ":" // 插件的命令、skill 要注册成 /插件:名字，命令名只能小写
	src, w := newCommandSource(p.commands(prefix), p.subst)
	p.warnings = append(p.warnings, w...)
	for _, dir := range p.skillDirs() {
		set.skills = append(set.skills, skillDir{config.SkillDir{Path: dir, Scope: "plugin"}, pluginSkills{skills.FS(followLinks{os.DirFS(dir)}), prefix, p.subst}})
	}
	if len(src.list) > 0 {
		set.skills = append(set.skills, skillDir{config.SkillDir{Path: p.root, Scope: "plugin", Commands: true}, src})
	}
	set.agents = append(set.agents, p.agents()...)
	set.hooks = append(set.hooks, p.hooks()...)
	set.mcp = append(set.mcp, p.mcpServers()...)
	if isDir(filepath.Join(p.root, "bin")) {
		set.bin = append(set.bin, filepath.Join(p.root, "bin"))
	}
	set.info = append(set.info, PluginInfo{Name: p.name, Path: p.root})
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// pluginVar 是插件文件里认的变量；userConfig 没有界面填，${user_config.*} 换成空。
var pluginVar = regexp.MustCompile(`\$\{(CLAUDE_PLUGIN_ROOT|CLAUDE_PLUGIN_DATA|CLAUDE_PROJECT_DIR|user_config\.[A-Za-z0-9_]+)\}`)

func (p *pluginLoader) dataDir() string { return p.cfg.PluginDataDir(p.id) }

// subst 照 CC 把插件变量换成路径；数据目录在第一次被引用时建。
func (p *pluginLoader) subst(s string) string {
	return pluginVar.ReplaceAllStringFunc(s, func(m string) string {
		switch key := m[2 : len(m)-1]; key {
		case "CLAUDE_PLUGIN_ROOT":
			return p.root
		case "CLAUDE_PLUGIN_DATA":
			_ = os.MkdirAll(p.dataDir(), 0o700)
			return p.dataDir()
		case "CLAUDE_PROJECT_DIR":
			return p.cfg.Workdir
		}
		return ""
	})
}

// substJSON 在 JSON 原文里换变量，换进去的路径按 JSON 字符串转义。
func (p *pluginLoader) substJSON(raw []byte) []byte {
	return pluginVar.ReplaceAllFunc(raw, func(m []byte) []byte {
		b, _ := json.Marshal(p.subst(string(m)))
		return b[1 : len(b)-1]
	})
}

// env 是插件的 hook 和 stdio MCP 进程要带的变量。
func (p *pluginLoader) env() []string {
	_ = os.MkdirAll(p.dataDir(), 0o700)
	return []string{"CLAUDE_PLUGIN_ROOT=" + p.root, "CLAUDE_PLUGIN_DATA=" + p.dataDir()}
}

// path 解析清单里的路径：相对插件根，照 CC 跑出插件目录的不认。
func (p *pluginLoader) path(rel string) (string, bool) {
	abs := filepath.Join(p.root, rel)
	if r, err := filepath.Rel(p.root, abs); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		p.warn("path %s escapes the plugin directory", rel)
		return "", false
	}
	if _, err := os.Stat(abs); err != nil {
		p.warn("path %s not found", rel)
		return "", false
	}
	return abs, true
}

// manifestItems 把清单里「一个、或一组」的值拆开：字符串是路径，对象是内联的配置。
func manifestItems(raw json.RawMessage) (paths []string, objects []json.RawMessage) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		items = []json.RawMessage{raw}
	}
	for _, it := range items {
		var s string
		if json.Unmarshal(it, &s) == nil {
			paths = append(paths, s)
		} else if t := bytes.TrimSpace(it); len(t) > 0 && t[0] == '{' {
			objects = append(objects, it)
		}
	}
	return paths, objects
}

// commands 照 CC：清单写了 commands 就不扫默认的 commands/；对象写法的键就是命令名。
func (p *pluginLoader) commands(prefix string) []commandEntry {
	if len(p.m.Commands) == 0 {
		return scanCommands(filepath.Join(p.root, "commands"), prefix)
	}
	var byName map[string]struct {
		Source       string   `json:"source"`
		Content      string   `json:"content"`
		Description  string   `json:"description"`
		ArgumentHint string   `json:"argumentHint"`
		AllowedTools []string `json:"allowedTools"`
	}
	if json.Unmarshal(p.m.Commands, &byName) == nil && byName != nil {
		names := make([]string, 0, len(byName))
		for n := range byName {
			names = append(names, n)
		}
		sort.Strings(names)
		var out []commandEntry
		for _, n := range names {
			c := byName[n]
			e := commandEntry{name: prefix + n, content: c.Content, over: map[string]any{}}
			if c.Source != "" {
				abs, ok := p.path(c.Source)
				if !ok {
					continue
				}
				e.path = abs
			}
			if c.Description != "" {
				e.over["description"] = c.Description
			}
			if c.ArgumentHint != "" {
				e.over["argument-hint"] = c.ArgumentHint
			}
			if len(c.AllowedTools) > 0 {
				e.over["allowed-tools"] = strings.Join(c.AllowedTools, ",")
			}
			out = append(out, e)
		}
		return out
	}
	paths, _ := manifestItems(p.m.Commands)
	var out []commandEntry
	for _, rel := range paths {
		abs, ok := p.path(rel)
		if !ok {
			continue
		}
		if isDir(abs) {
			out = append(out, scanCommands(abs, prefix)...)
		} else {
			out = append(out, commandEntry{name: prefix + strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)), path: abs})
		}
	}
	return out
}

// skillDirs 照 CC：默认的 skills/ 加上清单里列的；两样都没有、根目录有 SKILL.md 时整个插件是一个 skill。
func (p *pluginLoader) skillDirs() []string {
	var dirs []string
	if d := filepath.Join(p.root, "skills"); isDir(d) {
		dirs = append(dirs, d)
	}
	paths, _ := manifestItems(p.m.Skills)
	for _, rel := range paths {
		if abs, ok := p.path(rel); ok && isDir(abs) && abs != filepath.Join(p.root, "skills") {
			dirs = append(dirs, abs)
		}
	}
	if len(dirs) == 0 && len(paths) == 0 {
		if _, err := os.Stat(filepath.Join(p.root, "SKILL.md")); err == nil {
			dirs = append(dirs, p.root)
		}
	}
	return dirs
}

// agents 照 CC：清单写了 agents 就只用列出的文件，否则递归扫 agents/，子目录进名字。
func (p *pluginLoader) agents() []customAgent {
	if len(p.m.Agents) == 0 {
		list, w := scanAgents(filepath.Join(p.root, "agents"), p.name+":", "plugin", p.subst)
		p.warnings = append(p.warnings, w...)
		return list
	}
	paths, _ := manifestItems(p.m.Agents)
	var out []customAgent
	for _, rel := range paths {
		abs, ok := p.path(rel)
		if !ok {
			continue
		}
		a, err := parseAgentFile(abs, p.name+":", "plugin", p.subst)
		if err != nil {
			p.warnings = append(p.warnings, err.Error())
			continue
		}
		out = append(out, a)
	}
	return out
}

// hooks 是 hooks/hooks.json（外面包一层 "hooks"）加清单里的；清单里内联的就是事件表本身。
func (p *pluginLoader) hooks() []perm.HookSource {
	var out []perm.HookSource
	def := filepath.Join(p.root, "hooks", "hooks.json")
	add := func(src string, raw []byte, wrapped bool) {
		var hooks map[string][]json.RawMessage
		raw = p.substJSON(raw)
		if wrapped {
			var doc struct {
				Hooks map[string][]json.RawMessage `json:"hooks"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				p.warn("%s: %v", src, err)
				return
			}
			hooks = doc.Hooks
		} else if err := json.Unmarshal(raw, &hooks); err != nil {
			p.warn("hooks in plugin.json: %v", err)
			return
		}
		if len(hooks) > 0 {
			out = append(out, perm.HookSource{Path: src, Hooks: hooks, Env: p.env()})
		}
	}
	if raw, err := os.ReadFile(def); err == nil {
		add(def, raw, true)
	}
	paths, objects := manifestItems(p.m.Hooks)
	for _, rel := range paths {
		if abs, ok := p.path(rel); ok && abs != def {
			if raw, err := os.ReadFile(abs); err == nil {
				add(abs, raw, true)
			}
		}
	}
	for _, o := range objects {
		add(filepath.Join(p.root, ".claude-plugin", "plugin.json"), o, false)
	}
	return out
}

// mcpServers 是 .mcp.json 加清单里的，后写的同名盖前面；名字照 CC 是 plugin:插件:名字。
func (p *pluginLoader) mcpServers() []config.MCPServer {
	servers := map[string]json.RawMessage{}
	put := func(m map[string]json.RawMessage) {
		for k, v := range m {
			servers[k] = v
		}
	}
	readFile := func(path string) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			p.warn("%s: %v", path, err)
			return
		}
		if inner, ok := doc["mcpServers"]; ok { // .mcp.json 有包一层 mcpServers 的，也有直接是表的
			doc = nil
			_ = json.Unmarshal(inner, &doc)
		}
		put(doc)
	}
	readFile(filepath.Join(p.root, ".mcp.json"))
	paths, objects := manifestItems(p.m.MCPServers)
	for _, rel := range paths {
		if strings.HasSuffix(rel, ".mcpb") || strings.HasSuffix(rel, ".dxt") || strings.HasPrefix(rel, "https://") {
			p.warn("MCP bundles are not supported, skipping %s", rel)
			continue
		}
		if abs, ok := p.path(rel); ok {
			readFile(abs)
		}
	}
	for _, o := range objects {
		var m map[string]json.RawMessage
		if json.Unmarshal(o, &m) == nil {
			put(m)
		}
	}
	if len(servers) == 0 {
		return nil
	}
	named := map[string]json.RawMessage{}
	for k, v := range servers {
		named["plugin:"+p.name+":"+k] = v
	}
	doc, _ := json.Marshal(map[string]any{"mcpServers": named})
	list, w := config.ParseMCPConfig(p.substJSON(doc), "plugin", filepath.Join(p.root, ".mcp.json"))
	p.warnings = append(p.warnings, w...)
	for i := range list {
		if list[i].Type != "stdio" {
			continue
		}
		if list[i].Env == nil {
			list[i].Env = map[string]string{}
		}
		for _, kv := range p.env() {
			k, v, _ := strings.Cut(kv, "=")
			if _, set := list[i].Env[k]; !set {
				list[i].Env[k] = v
			}
		}
	}
	return list
}

// pluginSkills 给插件的 skill 名字前加「插件:」，正文里的插件变量换成路径。
type pluginSkills struct {
	src    skills.Source
	prefix string
	subst  func(string) string
}

func (s pluginSkills) List(ctx context.Context) ([]skills.Frontmatter, error) {
	list, err := s.src.List(ctx)
	out := make([]skills.Frontmatter, 0, len(list))
	for _, fm := range list {
		fm.Name = s.prefix + fm.Name
		out = append(out, fm)
	}
	return out, err
}

func (s pluginSkills) Load(ctx context.Context, name string) (*skills.Skill, error) {
	inner, ok := strings.CutPrefix(name, s.prefix)
	if !ok {
		return nil, skills.ErrNotFound
	}
	sk, err := s.src.Load(ctx, inner)
	if err != nil {
		return nil, err
	}
	sk.Name, sk.Body = name, s.subst(sk.Body)
	return sk, nil
}

func (s pluginSkills) Open(ctx context.Context, name, rel string) (io.ReadCloser, error) {
	inner, ok := strings.CutPrefix(name, s.prefix)
	if !ok {
		return nil, skills.ErrNotFound
	}
	return s.src.Open(ctx, inner, rel)
}
