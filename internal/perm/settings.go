package perm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/estonshi/aperture-potatos/kernel"
)

// SettingsFile 是一份要读的 settings.json，按优先级从高到低传进来（dev-docs/reminders.md 第 17 条）。
type SettingsFile struct {
	Path    string
	Anchor  string // 规则里 / 开头的路径相对它
	Project bool   // 项目级：照 CC 不认 bypassPermissions 默认模式
	Gated   bool   // 项目没被信任：放行规则和额外目录照 CC 不生效
}

// HookSource 是一份 settings.json 里的 hooks。
type HookSource struct {
	Path  string
	Hooks map[string][]json.RawMessage
}

// Layered 是各份 settings.json 合起来的结果：规则、hooks、额外目录取并集，env 和默认模式高优先级的赢。
type Layered struct {
	Rules       []PolicyRule
	Hooks       []HookSource
	Env         map[string]string
	DefaultMode string
	Dirs        []string
	Untrusted   []string // 有放行规则或额外目录、却因为没信任而没生效的文件
}

// LoadSettings 读各份 settings.json，不存在的跳过；读不懂的照 CC 跳过并警告。cwd、home 给额外目录展开相对路径和 ~。
func LoadSettings(files []SettingsFile, cwd, home string) (*Layered, []string) {
	l := &Layered{Env: map[string]string{}}
	var warnings []string
	for _, f := range files {
		raw, err := os.ReadFile(f.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		s, err := parseSettings(f.Path, raw)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("ignoring %s: %v", f.Path, err))
			continue
		}
		p := s.Permissions
		for _, set := range []struct {
			action kernel.RuleAction
			rules  []string
		}{{kernel.RuleDeny, p.Deny}, {kernel.RuleAsk, p.Ask}, {kernel.RuleAllow, p.Allow}} {
			if set.action == kernel.RuleAllow && f.Gated {
				continue
			}
			for _, r := range set.rules {
				l.Rules = append(l.Rules, PolicyRule{set.action, r, f.Anchor})
			}
		}
		if f.Gated && (len(p.Allow) > 0 || len(p.AdditionalDirectories) > 0) {
			l.Untrusted = append(l.Untrusted, f.Path)
		}
		if !f.Gated {
			for _, d := range p.AdditionalDirectories {
				l.Dirs = append(l.Dirs, expandDir(d, cwd, home))
			}
		}
		if len(s.Hooks) > 0 {
			l.Hooks = append(l.Hooks, HookSource{f.Path, s.Hooks})
		}
		for k, v := range s.Env {
			if _, ok := l.Env[k]; !ok {
				l.Env[k] = v
			}
		}
		switch m := p.DefaultMode; {
		case m == "" || l.DefaultMode != "":
		case f.Project && m == string(Bypass):
			warnings = append(warnings, fmt.Sprintf("%s: defaultMode %s only counts in user or managed settings", f.Path, m))
		default:
			l.DefaultMode = m
		}
	}
	return l, warnings
}

func expandDir(d, cwd, home string) string {
	switch {
	case d == "~":
		return home
	case strings.HasPrefix(d, "~/"):
		return filepath.Join(home, d[2:])
	case filepath.IsAbs(d):
		return filepath.Clean(d)
	}
	return filepath.Join(cwd, d)
}

// AddAllow 把「以后都允许」的规则串并进项目本地 settings.json 的 permissions.allow，文件里别的字段原样保留。
func AddAllow(path string, rules []string) error {
	fileMu.Lock()
	defer fileMu.Unlock()
	doc := map[string]any{}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case len(bytes.TrimSpace(raw)) > 0:
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err // 读不懂就不写，免得把用户的文件覆盖掉
		}
	}
	perms, _ := doc["permissions"].(map[string]any)
	if perms == nil {
		perms = map[string]any{}
	}
	allow, _ := perms["allow"].([]any)
	for _, r := range rules {
		if !slices.Contains(allow, any(r)) {
			allow = append(allow, r)
		}
	}
	perms["allow"], doc["permissions"] = allow, perms
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
