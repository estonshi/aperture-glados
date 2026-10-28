// Package config 是纯数据，宿主层也要读，所以不 import potatOS；转成 potatOS 选项在 internal/core 里做。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	APIAnthropic       = "anthropic.messages"
	APIOpenAIChat      = "openai.chat"
	APIOpenAIResponses = "openai.responses"

	DefaultModel = "claude-opus-5-5"

	// oneMillionSuffix 是 Claude Code 的写法，模型名带它表示用 1M 窗口，发请求前要去掉。
	oneMillionSuffix = "[1m]"
)

type Config struct {
	Workdir      string
	ConfigDir    string
	Model        ModelConfig
	SystemPrompt string // 宿主给的替换提示词；空表示用 glados 自己的（dev-docs/04-core.md §4.3）
	EnableBash   bool   // 独立 CLI 默认关，没有沙箱和审批前 Bash 能碰到整台机器（dev-docs/05-tools.md §5.3）
}

type ModelConfig struct {
	API           string
	Name          string
	BaseURL       string
	APIKey        string
	ContextWindow int // 0 表示用模型自己的窗口
}

// SessionsDir 不叫 sessions：App 把配置目录当 Claude Code 的配置目录用，Claude Code 自己会用 sessions/。
func (c *Config) SessionsDir() string { return filepath.Join(c.ConfigDir, "store") }

// Flags 是命令行给的值，空串表示没给。
type Flags struct {
	Workdir   string
	ConfigDir string
	API       string
	Model     string
	BaseURL   string

	EnableBash bool
}

// Load 按 flag > 环境变量 > 默认值合并配置。
func Load(f Flags, getenv func(string) string) (*Config, error) {
	cfg := &Config{
		Workdir:    f.Workdir,
		ConfigDir:  first(f.ConfigDir, getenv("GLADOS_CONFIG_DIR")),
		Model:      ModelConfig{API: first(f.API, APIAnthropic)},
		EnableBash: f.EnableBash,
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
	if cfg.ConfigDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		cfg.ConfigDir = filepath.Join(home, ".config", "glados")
	}

	switch cfg.Model.API {
	case APIAnthropic:
		cfg.Model.Name = first(f.Model, getenv("ANTHROPIC_MODEL"), DefaultModel)
		cfg.Model.BaseURL = first(f.BaseURL, getenv("ANTHROPIC_BASE_URL"))
		cfg.Model.APIKey = getenv("ANTHROPIC_API_KEY")
	case APIOpenAIChat, APIOpenAIResponses:
		cfg.Model.Name = first(f.Model, getenv("OPENAI_MODEL"))
		cfg.Model.BaseURL = first(f.BaseURL, getenv("OPENAI_BASE_URL"))
		cfg.Model.APIKey = getenv("OPENAI_API_KEY")
	default:
		return nil, fmt.Errorf("unknown api %q (want %s, %s or %s)", cfg.Model.API, APIAnthropic, APIOpenAIChat, APIOpenAIResponses)
	}
	if cfg.Model.Name == "" {
		return nil, fmt.Errorf("no model set for api %s", cfg.Model.API)
	}
	if name, ok := strings.CutSuffix(cfg.Model.Name, oneMillionSuffix); ok {
		cfg.Model.Name, cfg.Model.ContextWindow = name, 1_000_000
	}
	return cfg, nil
}

func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
