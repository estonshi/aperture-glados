package perm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/estonshi/aperture-potatos/kernel"
	"howett.net/plist"

	"github.com/estonshi/aperture-glados/internal/imaging"
	"github.com/estonshi/aperture-glados/internal/tools/compat"
)

// Policy 是公司托管设置里 glados 要执行的部分。它压过 App 和用户的配置，换成 glados 也绕不开（dev-docs/06-permissions.md §6.7）。
type Policy struct {
	Sources          []string
	Rules            []PolicyRule
	DisableBypass    bool
	DefaultMode      string
	ManagedRulesOnly bool                         // allowManagedPermissionRulesOnly：不认用户的 allow 规则和「始终允许」
	ManagedHooksOnly bool                         // allowManagedHooksOnly：只跑托管的 hook（第 5 批）
	Env              map[string]string            // 并入进程环境，代理被清空也要照做
	Hooks            map[string][]json.RawMessage // Claude Code 格式的 hook 组，桥接在第 5 批
	Announcements    []string

	MCP        MCPLists                   // allowedMcpServers / deniedMcpServers
	MCPOnly    bool                       // allowManagedMcpServersOnly：只认托管的白名单
	ManagedMCP map[string]json.RawMessage // managedMcpServers：公司给每个人的远程 server

	EnabledPlugins map[string]bool // 托管的 enabledPlugins，压过各份 settings

	DisableSkillShell bool // disableSkillShellExecution：skill 正文里的 !`命令` 不跑

	Images imaging.Policy // images：进入模型的图片上限和超限动作
}

// PolicyRule 带着规则所在文件的目录，/ 开头的路径相对它。
type PolicyRule struct {
	Action kernel.RuleAction
	Rule   string
	Dir    string
}

type settings struct {
	Permissions struct {
		Deny                         []string `json:"deny"`
		Allow                        []string `json:"allow"`
		Ask                          []string `json:"ask"`
		DefaultMode                  string   `json:"defaultMode"`
		AdditionalDirectories        []string `json:"additionalDirectories"`
		DisableBypassPermissionsMode string   `json:"disableBypassPermissionsMode"`
	} `json:"permissions"`
	Agent                           string                       `json:"agent"`                        // 整个会话用的主 agent 名字（dev-docs/17-main-agent.md）
	DisableBypassPermissionsMode    string                       `json:"disableBypassPermissionsMode"` // 老位置，两处都认
	AllowManagedPermissionRulesOnly bool                         `json:"allowManagedPermissionRulesOnly"`
	AllowManagedHooksOnly           bool                         `json:"allowManagedHooksOnly"`
	Env                             map[string]string            `json:"env"`
	Hooks                           map[string][]json.RawMessage `json:"hooks"`
	CompanyAnnouncements            []string                     `json:"companyAnnouncements"`

	AllowedMcpServers          *[]MCPRule                 `json:"allowedMcpServers"` // 没设和设成空表不一样：空表是一个都不许
	DeniedMcpServers           []MCPRule                  `json:"deniedMcpServers"`
	AllowManagedMcpServersOnly bool                       `json:"allowManagedMcpServersOnly"`
	ManagedMcpServers          map[string]json.RawMessage `json:"managedMcpServers"`
	EnableAllProjectMcpServers bool                       `json:"enableAllProjectMcpServers"`
	EnabledMcpjsonServers      []string                   `json:"enabledMcpjsonServers"`
	DisabledMcpjsonServers     []string                   `json:"disabledMcpjsonServers"`

	EnabledPlugins map[string]bool `json:"enabledPlugins"` // 插件 id（名字@市场）→ 开关

	DisableSkillShellExecution bool `json:"disableSkillShellExecution"`

	Images json.RawMessage `json:"images"` // 进入模型的图片上限和超限动作；严格解析，见 parseImagePolicy
}

// LoadPolicy 依次读这些文件，不存在的跳过；存在却读不懂就报错，调用方不能当没有策略继续跑（fail closed）。
// 多份都在时：规则和 hook 取并集，开关取严的一边，defaultMode 和 env 先读到的优先。
func LoadPolicy(paths []string) (*Policy, error) {
	p := &Policy{Env: map[string]string{}, Hooks: map[string][]json.RawMessage{}}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("managed settings %s: %w", path, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		s, err := parseSettings(path, raw)
		if err != nil {
			return nil, fmt.Errorf("managed settings %s: %w", path, err)
		}
		if err := p.merge(path, s); err != nil {
			return nil, fmt.Errorf("managed settings %s: %w", path, err)
		}
	}
	return p, nil
}

func parseSettings(path string, raw []byte) (settings, error) {
	var s settings
	if strings.HasSuffix(path, ".plist") {
		var m map[string]any
		if _, err := plist.Unmarshal(raw, &m); err != nil {
			return s, err
		}
		b, err := json.Marshal(m)
		if err != nil {
			return s, err
		}
		raw = b
	}
	return s, json.Unmarshal(raw, &s)
}

func (p *Policy) merge(path string, s settings) error {
	p.Sources = append(p.Sources, path)
	dir := filepath.Dir(path)
	for _, set := range []struct {
		action kernel.RuleAction
		rules  []string
	}{{kernel.RuleDeny, s.Permissions.Deny}, {kernel.RuleAllow, s.Permissions.Allow}, {kernel.RuleAsk, s.Permissions.Ask}} {
		for _, r := range set.rules {
			p.Rules = append(p.Rules, PolicyRule{set.action, r, dir})
		}
	}
	if s.Permissions.DisableBypassPermissionsMode == "disable" || s.DisableBypassPermissionsMode == "disable" {
		p.DisableBypass = true
	}
	if p.DefaultMode == "" {
		p.DefaultMode = s.Permissions.DefaultMode
	}
	p.ManagedRulesOnly = p.ManagedRulesOnly || s.AllowManagedPermissionRulesOnly
	p.ManagedHooksOnly = p.ManagedHooksOnly || s.AllowManagedHooksOnly
	for k, v := range s.Env {
		if _, ok := p.Env[k]; !ok {
			p.Env[k] = v
		}
	}
	for ev, groups := range s.Hooks {
		p.Hooks[ev] = append(p.Hooks[ev], groups...)
	}
	p.Announcements = append(p.Announcements, s.CompanyAnnouncements...)
	p.MCP.add(s)
	p.MCPOnly = p.MCPOnly || s.AllowManagedMcpServersOnly
	for name, raw := range s.ManagedMcpServers {
		if p.ManagedMCP == nil {
			p.ManagedMCP = map[string]json.RawMessage{}
		}
		if _, ok := p.ManagedMCP[name]; !ok {
			p.ManagedMCP[name] = raw
		}
	}
	p.EnabledPlugins = addEnabled(p.EnabledPlugins, s.EnabledPlugins)
	p.DisableSkillShell = p.DisableSkillShell || s.DisableSkillShellExecution
	img, err := parseImagePolicy(s.Images) // 托管策略读不懂就不启动，不能当它没写
	if err != nil {
		return err
	}
	if !p.Images.Enabled() { // 整条采用，先读到的优先
		p.Images = img
	}
	return nil
}

// addEnabled 把一份 enabledPlugins 并进来，已经有的不覆盖：先读到的优先级高。
func addEnabled(into, add map[string]bool) map[string]bool {
	for id, on := range add {
		if into == nil {
			into = map[string]bool{}
		}
		if _, ok := into[id]; !ok {
			into[id] = on
		}
	}
	return into
}

// policyReason 是托管规则拒绝时给模型看的理由，改之前先跟用户讨论（dev-docs/reminders.md 第 1 条）。
const policyReason = "Your organization's policy does not allow this."

// ApprovalRules 把托管规则串转成 agent:managed: 规则。deny 读不懂时整个工具都拒绝并报出来，宁可多拦；allow / ask 读不懂就跳过。
func (p *Policy) ApprovalRules(base Base) (rules []kernel.ApprovalRule, warnings []string) {
	for i, r := range p.Rules {
		b := base
		b.SettingsDir = r.Dir
		id := fmt.Sprintf("agent:managed:%s:%d", r.Action, i)
		parsed, err := ParseRule(id, r.Rule, r.Action, b)
		if err != nil {
			warnings = append(warnings, err.Error())
			if r.Action != kernel.RuleDeny {
				continue
			}
			name, _, _ := strings.Cut(strings.TrimSpace(r.Rule), "(")
			if name == "" {
				continue
			}
			parsed = []kernel.ApprovalRule{{ID: id, Tool: compat.KernelName(name), Action: kernel.RuleDeny}}
		}
		for j := range parsed {
			if r.Action == kernel.RuleDeny {
				parsed[j].Reason = policyReason
			}
		}
		rules = append(rules, parsed...)
	}
	return rules, warnings
}

// ReadBlocked 用 Read 的 deny 规则判断一个文件能不能读，Grep / Glob 遍历目录时据此跳过（规则只看得到它们的 path 参数）。
func ReadBlocked(rules []kernel.ApprovalRule) func(abs string) bool {
	var deny []kernel.ApprovalRule
	for _, r := range rules {
		if r.Action == kernel.RuleDeny && r.Tool == "Read" {
			deny = append(deny, r)
		}
	}
	if len(deny) == 0 {
		return nil
	}
	return func(abs string) bool {
		in, _ := json.Marshal(map[string]string{"file_path": abs})
		v := kernel.ToolCallView{Name: "Read", Input: in}
		for _, r := range deny {
			if r.Match == nil || r.Match(v) {
				return true
			}
		}
		return false
	}
}
