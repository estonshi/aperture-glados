package core

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/estonshi/aperture-potatos/ext/skills"

	"github.com/estonshi/aperture-glados/internal/config"
)

// skillDir 是一个存在的 skills 或 commands 目录和它的来源。
type skillDir struct {
	config.SkillDir
	src skills.Source
}

// skillDirs 只取存在的目录：不存在的目录列不出来，会让整个 skills 列表出错。
func skillDirs(cfg *config.Config) ([]skillDir, []string) {
	var out []skillDir
	var warnings []string
	for _, d := range cfg.SkillDirs() {
		if st, err := os.Stat(d.Path); err != nil || !st.IsDir() {
			continue
		}
		if !d.Commands {
			out = append(out, skillDir{d, skills.FS(followLinks{os.DirFS(d.Path)})})
			continue
		}
		src, w := newCommandSource(scanCommands(d.Path, ""), nil)
		out, warnings = append(out, skillDir{d, src}), append(warnings, w...)
	}
	return out, warnings
}

// followLinks 让目录遍历把指向目录的链接当目录：skill 目录常是链进来的，fs.WalkDir 自己不跟链接。
type followLinks struct{ fs.FS }

func (f followLinks) ReadDir(name string) ([]fs.DirEntry, error) {
	list, err := fs.ReadDir(f.FS, name)
	for i, e := range list {
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		if info, err := fs.Stat(f.FS, path.Join(name, e.Name())); err == nil {
			list[i] = fs.FileInfoToDirEntry(info)
		}
	}
	return list, err
}

// SkillInfo 是会话信息面板里的一个 skill。
type SkillInfo struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Path   string `json:"path,omitempty"`
}

// Plugins 列出这次启用的插件。
func (a *Agent) Plugins() []PluginInfo { return a.plugins }

// Agents 列出这次能用的子 agent。
func (a *Agent) Agents() []AgentInfo { return a.agents }

// Skills 列出这次能用的 skill，同名的只留排前面的那个，和 skills 扩展的取舍一致。
func (a *Agent) Skills(ctx context.Context) []SkillInfo {
	var out []SkillInfo
	taken := map[string]bool{}
	for _, d := range a.skills {
		list, err := d.src.List(ctx)
		if err != nil {
			continue
		}
		for _, fm := range list {
			if taken[fm.Name] {
				continue
			}
			taken[fm.Name] = true
			p := fm.Location
			if !filepath.IsAbs(p) {
				p = filepath.Join(d.Path, filepath.FromSlash(p))
			}
			out = append(out, SkillInfo{Name: fm.Name, Source: d.Scope, Path: p})
		}
	}
	return out
}
