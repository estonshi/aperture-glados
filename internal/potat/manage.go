package potat

import (
	"context"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/core"
)

// glados plugin / agents / skills 管理命令用的，只读写配置，不建 agent（dev-docs/07-cli.md §7.4）。

type PluginListing = core.PluginListing

type AgentListing = core.AgentListing

type SkillListing = core.SkillListing

func ListPlugins(cfg *config.Config) ([]PluginListing, []string) { return core.ListPlugins(cfg) }

// SetPluginEnabled 改插件开关，返回写的 settings 文件。
func SetPluginEnabled(cfg *config.Config, id, scope string, on bool) (string, error) {
	return core.SetPluginEnabled(cfg, id, scope, on)
}

func ListAgents(cfg *config.Config) ([]AgentListing, []string) { return core.ListAgents(cfg) }

func ListSkills(ctx context.Context, cfg *config.Config) ([]SkillListing, []string) {
	return core.ListSkills(ctx, cfg)
}

func CreateAgent(cfg *config.Config, scope, name, description string, tools []string, model, prompt string) (string, error) {
	return core.CreateAgent(cfg, scope, name, description, tools, model, prompt)
}

func CreateSkill(cfg *config.Config, scope, name, description, body string) (string, error) {
	return core.CreateSkill(cfg, scope, name, description, body)
}

// RemoveExtension 删 glados 用户级或项目级的子 agent（kind 为 agents）或技能（skills），返回删掉的路径。
func RemoveExtension(cfg *config.Config, kind, scope, name string) (string, error) {
	return core.RemoveExtension(cfg, kind, scope, name)
}
