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

	"github.com/estonshi/aperture-glados/internal/imaging"
)

// SettingsFile 是一份要读的 settings.json，按优先级从高到低传进来（dev-docs/reminders.md 第 17 条）。
type SettingsFile struct {
	Path    string
	Anchor  string // 规则里 / 开头的路径相对它
	Project bool   // 项目级：照 CC 不认 bypassPermissions 默认模式
	Gated   bool   // 项目没被信任：放行规则和额外目录照 CC 不生效
	Claude  bool   // Claude Code 的配置：images 只认 glados 自己的，它的同名键不管
}

// HookSource 是一份 settings.json 或一个插件里的 hooks。
type HookSource struct {
	Path  string
	Hooks map[string][]json.RawMessage
	Env   []string // 插件的 hook 进程要多带的变量，比如 CLAUDE_PLUGIN_ROOT
}

// Layered 是各份 settings.json 合起来的结果：规则、hooks、额外目录取并集，env 和默认模式高优先级的赢。
type Layered struct {
	Rules       []PolicyRule
	Hooks       []HookSource
	Env         map[string]string
	DefaultMode string
	Agent       string // 整个会话用的主 agent 名字，高优先级的层赢
	Dirs        []string
	Untrusted   []string // 有放行规则或额外目录、却因为没信任而没生效的文件

	MCP         MCPLists // 各层的 MCP 白名单、黑名单合在一起
	MCPEnabled  []string // 项目里放行了的 MCP server
	MCPDisabled []string
	MCPAll      bool // enableAllProjectMcpServers

	EnabledPlugins map[string]bool // 各层的 enabledPlugins，高优先级的赢

	DisableSkillShell bool // 任何一层写了 disableSkillShellExecution

	Images imaging.Policy // images：整条采用高优先级的层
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
			l.Hooks = append(l.Hooks, HookSource{Path: f.Path, Hooks: s.Hooks})
		}
		l.MCP.add(s)
		l.MCPDisabled = append(l.MCPDisabled, s.DisabledMcpjsonServers...)
		if !f.Gated { // 克隆来的仓库不能自己放行自己的 server（照 CC），禁用照算
			l.MCPEnabled = append(l.MCPEnabled, s.EnabledMcpjsonServers...)
			l.MCPAll = l.MCPAll || s.EnableAllProjectMcpServers
		}
		for k, v := range s.Env {
			if _, ok := l.Env[k]; !ok {
				l.Env[k] = v
			}
		}
		l.EnabledPlugins = addEnabled(l.EnabledPlugins, s.EnabledPlugins)
		l.DisableSkillShell = l.DisableSkillShell || s.DisableSkillShellExecution
		if !f.Claude { // 整条采用：maxSide 和 onExceed 不跨层拼；Claude Code 的配置不认这一项
			img, err := parseImagePolicy(s.Images)
			switch {
			case err != nil:
				warnings = append(warnings, fmt.Sprintf("ignoring images in %s: %v", f.Path, err))
			case !l.Images.Enabled():
				l.Images = img
			}
		}
		if l.Agent == "" {
			l.Agent = s.Agent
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

// parseImagePolicy 严格解析 images：托管策略和 glados 自己的设置写成别的类型、或者值不合理就报出来，
// 不像 Claude Code 的配置那样当没写。调用方决定是忽略这一项（各份 settings）还是拒绝启动（托管策略）。
func parseImagePolicy(raw json.RawMessage) (imaging.Policy, error) {
	var p imaging.Policy
	if len(raw) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return imaging.Policy{}, err
	}
	if err := p.Validate(); err != nil {
		return imaging.Policy{}, err
	}
	return p, nil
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
	return editSettings(path, func(doc map[string]any) {
		perms, _ := doc["permissions"].(map[string]any)
		if perms == nil {
			perms = map[string]any{}
		}
		perms["allow"], doc["permissions"] = appendNew(perms["allow"], rules), perms
	})
}

// SetEnabledPlugin 写这份 settings 的 enabledPlugins：glados plugin enable / disable 用。
func SetEnabledPlugin(path, id string, on bool) error {
	return editSettings(path, func(doc map[string]any) {
		m, _ := doc["enabledPlugins"].(map[string]any)
		if m == nil {
			m = map[string]any{}
		}
		m[id], doc["enabledPlugins"] = on, m
	})
}

// RemoveEnabledPlugin 卸载插件时把它从开关表里拿掉；文件不存在就不建。
func RemoveEnabledPlugin(path, id string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return editSettings(path, func(doc map[string]any) {
		if m, _ := doc["enabledPlugins"].(map[string]any); m != nil {
			delete(m, id)
		}
	})
}

// ApproveProjectMCP 照 CC 记下对项目里 MCP server 的选择：yes 记进 enabledMcpjsonServers，all 是 enableAllProjectMcpServers，no 记进 disabledMcpjsonServers。
func ApproveProjectMCP(path, name, choice string) error {
	return editSettings(path, func(doc map[string]any) {
		switch choice {
		case "all":
			doc["enableAllProjectMcpServers"] = true
		case "yes":
			doc["enabledMcpjsonServers"] = appendNew(doc["enabledMcpjsonServers"], []string{name})
		default:
			doc["disabledMcpjsonServers"] = appendNew(doc["disabledMcpjsonServers"], []string{name})
		}
	})
}

func appendNew(list any, add []string) []any {
	out, _ := list.([]any)
	for _, v := range add {
		if !slices.Contains(out, any(v)) {
			out = append(out, v)
		}
	}
	return out
}

// editSettings 读改写一份 settings.json，别的字段原样保留；读不懂就不写，免得把用户的文件覆盖掉。
func editSettings(path string, fn func(doc map[string]any)) error {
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
			return err
		}
	}
	fn(doc)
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
