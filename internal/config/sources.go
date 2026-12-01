package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
)

// SettingsFile 是一份 settings.json；SettingsFiles 按优先级从高到低排。
type SettingsFile struct {
	Path   string
	Scope  string // local / project / user
	Anchor string // 规则里 / 开头的路径相对它：项目级相对 cwd，用户级相对文件所在目录（照 CC）
	Claude bool   // 来自 Claude Code 的目录：images 这类只有 glados 认识的设置不从它这里读
}

// SettingsFiles 是要读的 settings.json：glados 自己的全排在 Claude 的前面，冲突时 glados 的为准（dev-docs/reminders.md 第 17 条）。
func (c *Config) SettingsFiles() []SettingsFile {
	var out []SettingsFile
	for _, d := range c.DirKinds() {
		for _, root := range c.localRoots() {
			out = append(out, SettingsFile{filepath.Join(root, d.Project, "settings.local.json"), "local", c.Workdir, d.Claude})
		}
		out = append(out,
			SettingsFile{filepath.Join(c.Workdir, d.Project, "settings.json"), "project", c.Workdir, d.Claude},
			SettingsFile{filepath.Join(d.User, "settings.json"), "user", d.User, d.Claude})
	}
	return out
}

// LocalSettingsPath 是「以后都允许」写进的文件，照 CC 放在仓库根。
func (c *Config) LocalSettingsPath() string {
	return filepath.Join(c.localRoots()[0], ".glados", "settings.local.json")
}

// SkillDir 是一个 skills 目录或 commands 目录；Scope 照 CC 的说法：policySettings / userSettings / projectSettings。
type SkillDir struct {
	Path     string
	Scope    string
	Commands bool // commands/ 下平铺的 .md，CC 的老格式
}

// SkillDirs 是 skills 和 commands 目录，同名时排前面的赢：公司托管的、用户级、项目级（cwd 往上到仓库根、再是 --add-dir），glados 的在 Claude 的前面；同一级里 skill 压过 command（照 CC）。
func (c *Config) SkillDirs() []SkillDir {
	var out []SkillDir
	if c.ClaudeCompat {
		if d := c.ManagedClaude; d != "" {
			out = append(out, SkillDir{filepath.Join(d, ".claude", "skills"), "policySettings", false})
		}
	}
	for _, d := range c.DirKinds() {
		out = append(out, SkillDir{filepath.Join(d.User, "skills"), "userSettings", false}, SkillDir{filepath.Join(d.User, "commands"), "userSettings", true})
		dirs := append(c.ProjectDirs(), c.ExtraDirs...)
		for _, dir := range dirs {
			out = append(out, SkillDir{filepath.Join(dir, d.Project, "skills"), "projectSettings", false})
		}
		for _, dir := range dirs {
			out = append(out, SkillDir{filepath.Join(dir, d.Project, "commands"), "projectSettings", true})
		}
	}
	return out
}

// ProjectDirs 是 cwd 和它往上到仓库根的各层目录，cwd 在前；不在仓库里只有 cwd。
func (c *Config) ProjectDirs() []string {
	dirs := []string{c.Workdir}
	if c.RepoRoot == "" {
		return dirs
	}
	for d := c.Workdir; d != c.RepoRoot; {
		p := filepath.Dir(d)
		if p == d {
			break
		}
		d = p
		dirs = append(dirs, d)
	}
	return dirs
}

// ProjectRoot 是项目的根：仓库根，不在仓库里就是 cwd；项目级的记忆和信任都按它记。
func (c *Config) ProjectRoot() string {
	if c.RepoRoot != "" {
		return c.RepoRoot
	}
	return c.Workdir
}

// ManagedClaudeMD 是公司托管给 Claude Code 的 CLAUDE.md，只在兼容时读。
func (c *Config) ManagedClaudeMD() string {
	d := c.ManagedClaude
	if !c.ClaudeCompat || d == "" {
		return ""
	}
	return filepath.Join(d, "CLAUDE.md")
}

func managedClaudeDir(goos string) string {
	switch goos {
	case "darwin":
		return "/Library/Application Support/ClaudeCode"
	case "linux":
		return "/etc/claude-code"
	case "windows":
		return `C:\Program Files\ClaudeCode`
	}
	return ""
}

// DirKind 是一套配置目录：项目里的目录名（.glados / .claude）和用户级目录。
type DirKind struct {
	Claude  bool
	Project string
	User    string
}

// DirKinds 是 glados 自己的一套，兼容时再加 Claude 的一套，glados 的在前。
func (c *Config) DirKinds() []DirKind {
	out := []DirKind{{Project: ".glados", User: c.ConfigDir}}
	if c.ClaudeCompat {
		out = append(out, DirKind{Claude: true, Project: ".claude", User: c.ClaudeDir})
	}
	return out
}

// localRoots 照 CC：本地 settings 放在仓库根，cwd 下另有的也读；不在仓库里、或仓库根就是 home 时用 cwd。
func (c *Config) localRoots() []string {
	if c.RepoRoot == "" || c.RepoRoot == c.Home {
		return []string{c.Workdir}
	}
	if c.RepoRoot == c.Workdir {
		return []string{c.RepoRoot}
	}
	return []string{c.RepoRoot, c.Workdir}
}

// repoRoot 往上找 .git（目录或 worktree 的文件），找不到回空串。
func repoRoot(dir string) string {
	for d := dir; ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		p := filepath.Dir(d)
		if p == d {
			return ""
		}
		d = p
	}
}

// ---- 信任 ----

func (c *Config) trustFile() string { return filepath.Join(c.ConfigDir, "trusted-projects.json") }

// Covered 是 REPL 启动时要不要问：项目根自己信任过，或者不在仓库里、某层父目录信任过（照 CC，嵌套的仓库不跟着父目录算）。
func (c *Config) Covered() bool {
	if c.Trusted {
		return true
	}
	if c.RepoRoot != "" {
		return false
	}
	for d := filepath.Dir(c.Workdir); ; d = filepath.Dir(d) {
		if c.trustedExact(d) {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

// Trust 记下项目根被信任了；cwd 是 home 时照 CC 只在本次有效，不落盘。
func (c *Config) Trust() error {
	c.Trusted = true
	if c.ProjectRoot() == c.Home {
		return nil
	}
	list := c.readTrust()
	if slices.Contains(list, c.ProjectRoot()) {
		return nil
	}
	b, err := json.MarshalIndent(append(list, c.ProjectRoot()), "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.ConfigDir, 0o700); err != nil {
		return err
	}
	tmp := c.trustFile() + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.trustFile())
}

func (c *Config) readTrust() []string {
	var list []string
	if b, err := os.ReadFile(c.trustFile()); err == nil {
		_ = json.Unmarshal(b, &list) // 读不懂就当没信任过，问一次再写好
	}
	return list
}

// trustedExact 看这个目录本身信任过没有；兼容时 CC 在 .claude.json 里记的也算。
func (c *Config) trustedExact(dir string) bool {
	return slices.Contains(c.readTrust(), dir) || c.ClaudeCompat && c.readClaudeJSON().Projects[dir].Accepted
}

// claudeJSON 是 CC 的 .claude.json：设了 CLAUDE_CONFIG_DIR 时在它里面，否则在 home 下。
func (c *Config) claudeJSON() string {
	if c.claudeDirSet {
		return filepath.Join(c.ClaudeDir, ".claude.json")
	}
	return filepath.Join(c.Home, ".claude.json")
}
