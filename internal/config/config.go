// Package config 是纯数据，宿主层也要读，所以不 import potatOS；转成 potatOS 选项在 internal/core 里做。
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/estonshi/aperture-glados/internal/imaging"
)

const (
	APIAnthropic       = "anthropic.messages"
	APIOpenAIChat      = "openai.chat"
	APIOpenAIResponses = "openai.responses"

	// oneMillionSuffix 是 Claude Code 的写法，模型名带它表示用 1M 窗口，发请求前要去掉。
	oneMillionSuffix = "[1m]"
)

type Config struct {
	Workdir      string
	ConfigDir    string
	Model        ModelConfig
	SystemPrompt string // 宿主给的替换提示词；空表示用 glados 自己的（dev-docs/04-core.md §4.3）
	SessionID    string // --session-id：第一个新建的会话用这个 id
	Agent        string // 指定的主 agent（--agent / session/open 的 agent）；空表示按 settings 或会话标签
	EnableBash   bool   // 独立 CLI 默认关，没有沙箱前 Bash 能碰到整台机器（dev-docs/05-tools.md §5.3）

	// ResumeSessionID 是要恢复（或分叉）的会话：没显式指定主 agent 时按它的 agent 标签 Derive（dev-docs/17-main-agent.md）。
	ResumeSessionID string

	// NoMainAgent 让只看配置的装配（glados mcp list）不套主 agent：它不需要 agent 的提示词和工具，也不该因为 settings 里的 agent 写错就失败。
	NoMainAgent bool

	ExtraDirs      []string // --add-dir：文件工具也能碰的额外目录，绝对路径
	ClaudeCompat   bool     // --claude-code-policy：除了公司策略，也完整读 Claude Code 的配置（dev-docs/reminders.md 第 17 条）
	Home           string
	ClaudeDir      string      // CC 的用户配置目录：CLAUDE_CONFIG_DIR，没设就是 ~/.claude
	claudeDirSet   bool        // 设了 CLAUDE_CONFIG_DIR 时 CC 的 .claude.json 在它里面
	RepoRoot       string      // cwd 所在的 git 仓库根，不在仓库里为空
	Trusted        bool        // 项目根信任过：项目 settings 的放行规则和额外目录才生效（照 CC）
	MCPDynamic     []MCPServer // --mcp-config 和 App 给的 MCP server，排在所有配置文件前面
	MCPStrict      bool        // --strict-mcp-config：只用 MCPDynamic
	PluginDirs     []string    // --plugin-dir 和 App 的 pluginPaths：不看 enabledPlugins，同名时压过装好的
	Subagents      []SubagentSpec
	PolicyPaths    []string // 公司托管设置的位置；只由 Load 按平台和 --claude-code-policy 填（§6.7），测试置空
	ManagedClaude  string   // 公司托管给 Claude Code 的目录（CLAUDE.md、skills、managed-mcp.json），只在兼容时读；Load 按平台填，测试置空
	PermissionMode string   // default / acceptEdits / plan / bypassPermissions / rules，由 perm 校验
	AllowRules     []string // Claude Code 规则串：App 的 allowRules、CLI 的 --allowedTools
	DenyRules      []string // CLI 的 --disallowedTools
	NoHooks        bool     // glados mcp list 只连 server 看状态，照 CC 不跑任何 hook

	// Images 是 settings.json 的 images：进入模型的图片像素上限和超限动作，core 读完设置后填；零值表示不限制。
	Images imaging.Policy
}

type ModelConfig struct {
	API           string
	Name          string
	BaseURL       string
	APIKey        string
	ContextWindow int               // 0 表示用模型自己的窗口
	Effort        string            // 思考强度，App 的写法：off / low / medium / high / xhigh / max；空表示用模型的默认
	Tiers         map[string]string // Agent 工具 model 参数的档名 → 模型名；只列配置了的档
}

// Tiers 是内部的四个档名，App 的 aliasModels 按它传；环境变量用模型看到的档名 GLADOS_MODEL_<档>，见 tierEnv。
var Tiers = []string{"haiku", "sonnet", "opus", "fable"}

var tierEnv = map[string]string{"haiku": "GLADOS_MODEL_MINI", "sonnet": "GLADOS_MODEL_STANDARD", "opus": "GLADOS_MODEL_GRAND", "fable": "GLADOS_MODEL_TITAN"}

// SessionsDir 不叫 sessions：App 把配置目录当 Claude Code 的配置目录用，Claude Code 自己会用 sessions/。
func (c *Config) SessionsDir() string { return filepath.Join(c.ConfigDir, "store") }

// Flags 是命令行给的值，空串表示没给。
type Flags struct {
	Workdir   string
	ConfigDir string
	API       string
	Model     string
	BaseURL   string

	SessionID       string
	Agent           string // --agent：整个会话用这个 agent 的提示词、工具限制和模型
	ResumeSessionID string // --resume 带 id 时是要恢复的会话；--continue / 不带 id 的在 CLI 里补

	EnableBash       bool
	ClaudeCodePolicy bool // 也读 Claude Code 的托管设置（权限、env、hook 全部）和它的全部配置，默认只读 glados 自己的

	AddDirs         []string
	MCPConfigs      []string // --mcp-config：每一项是文件路径或 JSON
	StrictMCP       bool
	PluginDirs      []string
	PermissionMode  string
	AllowedTools    []string // 每一项都是逗号或空白分隔的规则串，括号里的空格不算分隔
	DisallowedTools []string
}

// Load 按 flag > 环境变量 > 默认值合并配置。
func Load(f Flags, getenv func(string) string) (*Config, error) {
	cfg := &Config{
		Workdir:         f.Workdir,
		ConfigDir:       first(f.ConfigDir, getenv("GLADOS_CONFIG_DIR")),
		SessionID:       f.SessionID,
		Agent:           f.Agent,
		ResumeSessionID: f.ResumeSessionID,
		Model:           ModelConfig{API: first(f.API, APIAnthropic)},
		EnableBash:      f.EnableBash,

		PermissionMode: f.PermissionMode, // 空串表示没指定，用托管设置的 defaultMode，再没有才是 default
		AllowRules:     SplitRules(f.AllowedTools...),
		DenyRules:      SplitRules(f.DisallowedTools...),
	}
	if cfg.Workdir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		cfg.Workdir = wd
	}
	abs, err := filepath.Abs(cfg.Workdir)
	if err != nil {
		return nil, err
	}
	cfg.Workdir = abs
	for _, d := range f.AddDirs {
		a, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		cfg.ExtraDirs = append(cfg.ExtraDirs, a)
	}
	for _, d := range f.PluginDirs {
		a, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		cfg.PluginDirs = append(cfg.PluginDirs, a)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if cfg.ConfigDir == "" {
		cfg.ConfigDir = filepath.Join(home, ".config", "glados")
	}
	cfg.PolicyPaths = PolicyPaths(runtime.GOOS, home, f.ClaudeCodePolicy)
	cfg.ManagedClaude = managedClaudeDir(runtime.GOOS)
	cfg.ClaudeCompat, cfg.Home = f.ClaudeCodePolicy, home
	cfg.ClaudeDir = getenv("CLAUDE_CONFIG_DIR")
	if cfg.claudeDirSet = cfg.ClaudeDir != ""; !cfg.claudeDirSet {
		cfg.ClaudeDir = filepath.Join(home, ".claude")
	}
	cfg.RepoRoot = repoRoot(cfg.Workdir)
	cfg.Trusted = cfg.trustedExact(cfg.ProjectRoot())
	cfg.MCPStrict = f.StrictMCP
	for _, c := range f.MCPConfigs {
		raw, src := []byte(c), "--mcp-config"
		if t := strings.TrimSpace(c); !strings.HasPrefix(t, "{") {
			if raw, err = os.ReadFile(c); err != nil {
				return nil, fmt.Errorf("--mcp-config: %w", err)
			}
			src = c
		}
		list, warnings := ParseMCPConfig(raw, "dynamic", src)
		if len(warnings) > 0 {
			return nil, fmt.Errorf("--mcp-config: %s", strings.Join(warnings, "; "))
		}
		cfg.MCPDynamic = append(cfg.MCPDynamic, list...)
	}

	// 模型只认 GLADOS_ 这一套变量，协议由 --api 定，不看 ANTHROPIC_* / OPENAI_*（2026-11-01 定）。
	cfg.Model.Name = first(f.Model, getenv("GLADOS_MODEL"))
	cfg.Model.BaseURL = first(f.BaseURL, getenv("GLADOS_BASE_URL"))
	cfg.Model.APIKey = getenv("GLADOS_API_KEY")
	switch cfg.Model.API {
	case APIAnthropic, APIOpenAIChat, APIOpenAIResponses:
	default:
		return nil, fmt.Errorf("unknown api %q (want %s, %s or %s)", cfg.Model.API, APIAnthropic, APIOpenAIChat, APIOpenAIResponses)
	}
	if name, ok := strings.CutSuffix(cfg.Model.Name, oneMillionSuffix); ok {
		cfg.Model.Name, cfg.Model.ContextWindow = name, 1_000_000
	}
	for _, tier := range Tiers {
		if m := getenv(tierEnv[tier]); m != "" {
			if cfg.Model.Tiers == nil {
				cfg.Model.Tiers = map[string]string{}
			}
			cfg.Model.Tiers[tier] = strings.TrimSuffix(m, oneMillionSuffix)
		}
	}
	return cfg, nil
}

// CheckModel 在要和模型对话前调用：协议只是接口格式，地址和模型都没有默认值；mcp 子命令不连模型，不查（2026-11-01 定）。
func (c *Config) CheckModel() error {
	switch {
	case c.Model.BaseURL == "":
		return errors.New("no base URL: set GLADOS_BASE_URL or --base-url")
	case c.Model.Name == "":
		return errors.New("no model: set GLADOS_MODEL or --model")
	}
	return nil
}

// PolicyPaths 是各平台托管设置的位置，格式相同（dev-docs/06-permissions.md §6.7）；Claude Code 的只在 claudeCode 为真时读。
// 规则和开关取并集、取严；defaultMode、env 这类只取一个值的，前面的优先，所以 glados 自己的排在前面。
// 远程托管设置只能读 Claude Code 留下的缓存。
func PolicyPaths(goos, home string, claudeCode bool) []string {
	var own, claude []string
	switch goos {
	case "darwin":
		own = []string{"/Library/Managed Preferences/" + PolicyDomain + ".plist", "/Library/Application Support/GLaDOS/managed-settings.json"}
		claude = []string{"/Library/Managed Preferences/com.anthropic.claudecode.plist", "/Library/Application Support/ClaudeCode/managed-settings.json"}
	case "linux":
		own, claude = []string{"/etc/glados/managed-settings.json"}, []string{"/etc/claude-code/managed-settings.json"}
	case "windows":
		own, claude = []string{`C:\Program Files\GLaDOS\managed-settings.json`}, []string{`C:\Program Files\ClaudeCode\managed-settings.json`}
	}
	if !claudeCode {
		return own
	}
	return append(append(own, claude...), filepath.Join(home, ".claude", "remote-settings.json"))
}

// PolicyDomain 是 glados 自己的 MDM 配置描述文件域名，macOS 上托管设置在 /Library/Managed Preferences/<域名>.plist。
const PolicyDomain = "com.aperture.glados"

// SplitRules 拆 --allowedTools 这类列表：逗号和空白是分隔，括号里的不算，Bash(npm test:*) 才不会被拆开。
func SplitRules(lists ...string) []string {
	var out []string
	for _, s := range lists {
		out = append(out, splitRules(s)...)
	}
	return out
}

func splitRules(s string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, t)
		}
		cur.Reset()
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			cur.WriteByte(c)
			i++
			cur.WriteByte(s[i])
			continue
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case depth == 0 && (c == ',' || c == ' ' || c == '\t' || c == '\n'):
			flush()
			continue
		}
		cur.WriteByte(c)
	}
	flush()
	return out
}

func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
