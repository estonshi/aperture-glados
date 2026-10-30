package core

import (
	"fmt"

	"github.com/estonshi/aperture-potatos/ext/subagent"
	"github.com/estonshi/aperture-potatos/provider"

	"github.com/estonshi/aperture-glados/internal/config"
)

// 子 agent 的描述和指令都是系统提示词，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。

const (
	exploreInstructions = "Find what you were asked for by searching and reading; never change files. Report what you found with file paths and line numbers, as briefly as you can."
	planInstructions    = "Research the code and return a step-by-step implementation plan that names the files to change; never change files. Keep the plan short."
)

// builtinAgents 是 Claude Code 自带的三种；App 传来的自定义子 agent 在 M5 接进来（dev-docs/05-tools.md §5.5）。
func builtinAgents() []subagent.Def {
	readOnly := []string{"Read", "Glob", "Grep", "WebFetch", "WebSearch"}
	return []subagent.Def{
		{Name: "general-purpose", Description: "General-purpose agent for research and multi-step tasks; has the same tools as you.", Instructions: instructions},
		{Name: "Explore", Description: "Read-only agent for finding files and code and answering questions about the codebase.", Instructions: exploreInstructions, Tools: readOnly},
		{Name: "Plan", Description: "Read-only agent that researches the code and returns an implementation plan.", Instructions: planInstructions, Tools: readOnly},
	}
}

// tierNames 是模型看到的档名：glados 是通用 agent，不让模型看到 haiku 这类 Claude 的别名（2026-10-30 定）；配置的键照旧。
var tierNames = map[string]string{"haiku": "mini", "sonnet": "standard", "opus": "grand", "fable": "titan"}

// tierUses 是分档说明里每档适合什么活，和 App 的 TIER_USE 一个意思。
var tierUses = map[string]string{
	"haiku":  "fast and cheap, for simple work such as finding and reading files",
	"sonnet": "everyday work",
	"opus":   "hard problems and long chains of reasoning",
	"fable":  "the strongest and most expensive, only for the hardest problems",
}

// subagentOptions 只在配置了档时才让模型选 model，只列配了的档；p 是已经包过 compat 的 provider。
func subagentOptions(cfg *config.Config, p provider.Provider) subagent.Options {
	o := subagent.Options{Defs: builtinAgents(), Efforts: []string{"low", "medium", "high", "xhigh", "max"}}
	if len(cfg.Model.Tiers) == 0 {
		return o
	}
	byName := map[string]string{}
	for _, t := range config.Tiers {
		if m, ok := cfg.Model.Tiers[t]; ok {
			o.Models = append(o.Models, tierNames[t])
			byName[tierNames[t]] = m
		}
	}
	o.Models = append(o.Models, "inherit")
	o.ResolveModel = func(name string) (*provider.ModelRef, error) {
		m, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("model tier %q is not configured", name)
		}
		return &provider.ModelRef{Provider: p, Model: m}, nil
	}
	return o
}
