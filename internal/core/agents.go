package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/estonshi/aperture-potatos/ext/subagent"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/tools/compat"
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

// efforts 是 Agent 工具 effort 的可选值，也是定义里 effort 认的值。
var efforts = []string{"low", "medium", "high", "xhigh", "max"}

// subagentOptions 只在配置了档时才让模型选 model，只列配了的档；p 是已经包过 compat 的 provider。custom 是自定义的子 agent，同名时排前面的赢、也盖掉内置的。
func subagentOptions(cfg *config.Config, p provider.Provider, custom []customAgent) (subagent.Options, []kernel.Option, []string) {
	o := subagent.Options{Efforts: efforts}
	byName := map[string]string{}
	for _, t := range config.Tiers {
		if m, ok := cfg.Model.Tiers[t]; ok {
			o.Models = append(o.Models, tierNames[t])
			byName[tierNames[t]] = m
		}
	}
	if len(o.Models) > 0 {
		o.Models = append(o.Models, "inherit")
	}
	// 档名以外的只会是自定义子 agent 定义里写的完整模型 id，由 subagent_start hook 选进来，模型自己选不到
	o.ResolveModel = func(name string) (*provider.ModelRef, error) {
		if m, ok := byName[name]; ok {
			return &provider.ModelRef{Provider: p, Model: m}, nil
		}
		return &provider.ModelRef{Provider: p, Model: name}, nil
	}
	var warnings []string
	rules := map[string]customAgent{}
	for _, a := range custom {
		if _, dup := rules[a.def.Name]; dup {
			continue
		}
		a, w := a.resolve(cfg)
		warnings = append(warnings, w...)
		rules[a.def.Name] = a
		o.Defs = append(o.Defs, a.def)
	}
	for _, d := range builtinAgents() {
		if _, taken := rules[d.Name]; !taken {
			o.Defs = append(o.Defs, d)
		}
	}
	return o, agentHooks(rules), warnings
}

// customAgent 是自定义的子 agent：文件里的、插件里的、App 设置里的（dev-docs/reminders.md 第 19 条）。
type customAgent struct {
	def         subagent.Def
	model       string // 定义里写的：档名、inherit 或完整模型 id；空是没写
	fixed       bool   // App 定死的档：调用时传的 model 不算
	effort      string
	effortFixed bool // App 的定义写了 effort 就用它
	background  bool
	scope       string // 照 skill 的说法：userSettings / projectSettings / plugin，App 设置里的是 host
	path        string
}

// AgentInfo 是会话信息面板里的一个子 agent；内置的 source 是 builtIn。
type AgentInfo struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Path   string `json:"path,omitempty"`
}

// agentInfos 按实际生效的定义列子 agent：同名的取排前面的那个，没被盖掉的内置的排在最后。
func agentInfos(defs []subagent.Def, custom []customAgent) []AgentInfo {
	first := map[string]customAgent{}
	for _, a := range custom {
		if _, dup := first[a.def.Name]; !dup {
			first[a.def.Name] = a
		}
	}
	out := make([]AgentInfo, 0, len(defs))
	for _, d := range defs {
		if a, ok := first[d.Name]; ok {
			out = append(out, AgentInfo{Name: d.Name, Source: a.scope, Path: a.path})
		} else {
			out = append(out, AgentInfo{Name: d.Name, Source: "builtIn"})
		}
	}
	return out
}

// resolve 把定义里的档名换成模型看到的档名：没配的档照 App 的说法用主模型。
func (a customAgent) resolve(cfg *config.Config) (customAgent, []string) {
	var warnings []string
	switch m := a.model; {
	case m == "" || m == "inherit":
	case slices.Contains(config.Tiers, m) || slices.Contains(tierList(), m):
		tier := m
		for k, v := range tierNames {
			if v == m {
				tier = k
			}
		}
		if _, ok := cfg.Model.Tiers[tier]; ok {
			a.model = tierNames[tier]
		} else {
			warnings = append(warnings, fmt.Sprintf("subagent %s: model tier %s is not configured, using the main model", a.def.Name, m))
			a.model = "inherit"
		}
	}
	if a.effort != "" && !slices.Contains(efforts, a.effort) {
		warnings = append(warnings, fmt.Sprintf("subagent %s: unknown effort %q", a.def.Name, a.effort))
		a.effort = ""
	}
	return a, warnings
}

func tierList() []string {
	var out []string
	for _, v := range tierNames {
		out = append(out, v)
	}
	return out
}

// agentHooks 让自定义子 agent 的 model、effort、background 生效：文件里写的照 CC 是默认值，调用时传了就用调用的；App 定死的不让调用改。
func agentHooks(rules map[string]customAgent) []kernel.Option {
	var opts []kernel.Option
	pick := false
	bg := false
	for _, a := range rules {
		pick = pick || a.model != "" || a.effort != ""
		bg = bg || a.background
	}
	if pick {
		opts = append(opts, kernel.WithHook(subagent.Start, "glados_subagent_defs", func(_ context.Context, in subagent.StartInput) (subagent.StartOutput, error) {
			var out subagent.StartOutput
			a, ok := rules[in.AgentType]
			if !ok {
				return out, nil
			}
			if a.model != "" && (a.fixed || in.Model == "") {
				out.Model = a.model
			}
			if a.effort != "" && (a.effortFixed || in.Effort == "") {
				out.Effort = a.effort
			}
			return out, nil
		}))
	}
	if bg {
		// 照 CC：background 的子 agent 调用时要求等也转后台，改写输入和 PreToolUse hook 的 updatedInput 是同一条路
		opts = append(opts, kernel.WithHook(kernel.PreToolUse, "glados_subagent_background", func(_ context.Context, in kernel.PreToolUseInput) (kernel.PreToolUseOutput, error) {
			var out kernel.PreToolUseOutput
			if in.Call.Name != subagent.Name {
				return out, nil
			}
			var input map[string]json.RawMessage
			if json.Unmarshal(in.Call.Input, &input) != nil {
				return out, nil
			}
			var name string
			_ = json.Unmarshal(input["agent_type"], &name)
			if a, ok := rules[name]; ok && a.background && string(input["background"]) != "true" {
				input["background"] = json.RawMessage("true")
				out.UpdatedInput, _ = json.Marshal(input)
			}
			return out, nil
		}))
	}
	return opts
}

// ---- 主 agent（dev-docs/17-main-agent.md） ----

// mainAgent 是入口选中的主 agent：整个会话换成它的提示词、工具限制和模型。
type mainAgent struct {
	def    subagent.Def
	model  string // 定义里的档名（mini 这类，已经 resolve 过）或完整模型 id；空或 inherit 是不换
	effort string
}

// pickMainAgent 决定这次装配用哪个主 agent：显式指定的 > 恢复会话标签里的 > settings 的。都没给是空串（默认的 GLaDOS）。
// resumed 为真表示名字来自要恢复的会话：那时定义没了照 CC 用默认的继续并警告，不能当拼错的名字报错。
func pickMainAgent(cfg *config.Config, settingsAgent string) (name string, resumed bool) {
	switch {
	case cfg.NoMainAgent:
		return "", false
	case cfg.Agent != "":
		return cfg.Agent, false
	case cfg.ResumeSessionID != "":
		return sessionAgent(cfg, cfg.ResumeSessionID), true
	}
	return settingsAgent, false
}

// ErrUnknownAgent 是主 agent 的名字找不到定义。
var ErrUnknownAgent = errors.New("unknown agent")

// findMainAgent 按名字找定义：custom 已按优先级排好（同名时排前面的赢），没被盖掉的内置的在后。
func findMainAgent(custom []customAgent, name string) (mainAgent, error) {
	for _, a := range custom {
		if a.def.Name == name {
			return mainAgent{def: a.def, model: a.model, effort: a.effort}, nil
		}
	}
	for _, d := range builtinAgents() {
		if d.Name == name {
			return mainAgent{def: d}, nil
		}
	}
	var names []string
	for _, a := range custom {
		names = append(names, a.def.Name)
	}
	for _, d := range builtinAgents() {
		if !slices.ContainsFunc(custom, func(a customAgent) bool { return a.def.Name == d.Name }) {
			names = append(names, d.Name)
		}
	}
	slices.Sort(names)
	return mainAgent{}, fmt.Errorf("%w %q (available: %s)", ErrUnknownAgent, name, strings.Join(slices.Compact(names), ", "))
}

// deriveOptions 是套在默认主 agent 上的一层：提示词整段换成定义正文，工具按 Tools / DenyTools 过滤，模型和强度按定义。
// 昵称、说明、运行时约定、分档说明、环境段和说明文件照旧，hook 整套继承，审批规则和审批者无论如何都继承。
func (m mainAgent) deriveOptions(cfg *config.Config, p provider.Provider, use []kernel.Extension) kernel.DeriveOptions {
	instr := m.def.Instructions
	return kernel.DeriveOptions{
		Instructions: &instr,
		Model:        m.modelRef(cfg, p),
		ToolFilter:   func(ts kernel.ToolSpec) bool { return agentAllows(m.def, ts.Name) },
		InheritHooks: true,
		Use:          use,
	}
}

// agentAllows 是 potatOS 子 agent 的规则：Tools 为 nil 是全部，DenyTools 一律去掉；写了 Agent 才留下派的工具。
func agentAllows(def subagent.Def, tool string) bool {
	return (def.Tools == nil || slices.Contains(def.Tools, tool)) && !slices.Contains(def.DenyTools, tool)
}

// modelRef 是定义换掉的模型：档名换成配了的那个模型，完整 id 直接用，inherit 或没写是不换（nil）。
func (m mainAgent) modelRef(cfg *config.Config, p provider.Provider) *provider.ModelRef {
	if m.model == "" || m.model == "inherit" {
		if m.effort == "" {
			return nil
		}
		return &provider.ModelRef{Provider: p, Model: cfg.Model.Name, Params: ModelParams(m.effort)}
	}
	name := m.model
	if tier, ok := tierKey(name); ok {
		if configured, ok := cfg.Model.Tiers[tier]; ok {
			name = configured // resolve 已经把没配的档换成 inherit 了，这里再确认一次
		}
	}
	return &provider.ModelRef{Provider: p, Model: name, Params: ModelParams(cmp.Or(m.effort, cfg.Model.Effort))}
}

// tierKey 是模型看到的档名（mini 这类）换回配置里的键。
func tierKey(name string) (string, bool) {
	for k, v := range tierNames {
		if v == name {
			return k, true
		}
	}
	return "", false
}

// resolveCustom 把定义里的模型档名换好；告警只报一次，subagentOptions 里还会 resolve 一遍，换过的不会再警告。
func resolveCustom(cfg *config.Config, custom []customAgent) ([]customAgent, []string) {
	out := make([]customAgent, len(custom))
	var warnings []string
	for i, a := range custom {
		resolved, w := a.resolve(cfg)
		out[i] = resolved
		warnings = append(warnings, w...)
	}
	return out, warnings
}

// agentName 照 CC：自己写的子 agent 名字里不能有 :，那是留给插件分层用的。
var agentName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// pluginAgentName 是加了「插件:」和子目录之后的名字，照内核的子 agent 类型名规则。
var pluginAgentName = regexp.MustCompile(`^[A-Za-z0-9_:-]{1,64}$`)

// parseAgentFile 读一个 CC 格式的子 agent 文件；插件的照 CC 没有 name 或读不懂 frontmatter 时用文件名，prefix 是「插件:子目录:」。
func parseAgentFile(path, prefix, scope string, subst func(string) string) (customAgent, error) {
	plugin := scope == "plugin"
	raw, err := os.ReadFile(path)
	if err != nil {
		return customAgent{}, err
	}
	fm, body, err := splitFrontmatter(string(raw))
	if err != nil && !plugin {
		return customAgent{}, fmt.Errorf("%s: frontmatter: %v", path, err)
	}
	if fm == nil {
		fm = map[string]any{}
	}
	name := fmString(fm, "name")
	switch {
	case name == "" && plugin:
		name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	case name == "":
		return customAgent{}, fmt.Errorf("%s: the subagent has no name", path)
	case !plugin && !agentName.MatchString(name):
		return customAgent{}, fmt.Errorf("%s: %q is not a usable subagent name", path, name)
	}
	name = prefix + name
	if !pluginAgentName.MatchString(name) {
		return customAgent{}, fmt.Errorf("%s: %q is not a usable subagent name", path, name)
	}
	desc := fmString(fm, "description")
	if desc == "" {
		return customAgent{}, fmt.Errorf("%s: the subagent has no description", path)
	}
	if subst != nil {
		body = subst(body)
	}
	a := customAgent{def: subagent.Def{Name: name, Description: desc, Instructions: body}, scope: scope, path: path,
		model: fmString(fm, "model"), effort: fmString(fm, "effort"), background: fmBool(fm, "background", false)}
	if tools, ok := fmList(fm, "tools"); ok && len(tools) > 0 {
		a.def.Tools = kernelTools(tools)
	}
	if deny, ok := fmList(fm, "disallowedTools"); ok {
		a.def.DenyTools = kernelTools(deny)
	}
	switch n := fm["maxTurns"].(type) {
	case int:
		a.def.MaxSteps = n
	case float64:
		a.def.MaxSteps = int(n)
	}
	return a, nil
}

// kernelTools 把 CC 的工具名换成内核的；照 CC 带参数的写法（Bash(git *)）按整个工具算。
func kernelTools(list []string) []string {
	out := []string{}
	for _, t := range list {
		name, _, _ := strings.Cut(t, "(")
		if name = compat.KernelName(strings.TrimSpace(name)); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// scanAgents 递归读 dir 下的 .md；插件的子目录照 CC 进名字，自己写的不进。
func scanAgents(dir, prefix, scope string, subst func(string) string) ([]customAgent, []string) {
	plugin := scope == "plugin"
	var out []customAgent
	var warnings []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".md") {
			return nil
		}
		p := prefix
		if plugin {
			if rel, err := filepath.Rel(dir, filepath.Dir(path)); err == nil && rel != "." {
				p += strings.ReplaceAll(filepath.ToSlash(rel), "/", ":") + ":"
			}
		}
		a, err := parseAgentFile(path, p, scope, subst)
		if err != nil {
			warnings = append(warnings, err.Error())
			return nil
		}
		out = append(out, a)
		return nil
	})
	return out, warnings
}

// appAgents 是 App 设置里的子 agent：model 空是定死跟主 agent，档名是定死那档，auto 由模型挑；写了 effort 就用它。
func appAgents(specs []config.SubagentSpec) ([]customAgent, []string) {
	var out []customAgent
	var warnings []string
	for _, s := range specs {
		if !s.Enabled || strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Prompt) == "" {
			continue
		}
		if !agentName.MatchString(s.Name) {
			warnings = append(warnings, fmt.Sprintf("subagent %q: names may only use letters, digits, _ and -", s.Name))
			continue
		}
		a := customAgent{def: subagent.Def{Name: s.Name, Description: s.Description, Instructions: s.Prompt},
			effort: s.Effort, effortFixed: s.Effort != "", background: s.Background, scope: "host"}
		switch s.Model {
		case "":
			a.model, a.fixed = "inherit", true
		case "auto":
		default:
			a.model, a.fixed = s.Model, true
		}
		if len(s.Tools) > 0 {
			a.def.Tools = kernelTools(s.Tools)
		}
		out = append(out, a)
	}
	return out, warnings
}

// customAgents 按优先级排好：App 设置里的，每套配置目录里项目级、用户级的，最后是插件的（dev-docs/reminders.md 第 19 条）。
func customAgents(cfg *config.Config, plugin []customAgent) ([]customAgent, []string) {
	out, warnings := appAgents(cfg.Subagents)
	for _, d := range cfg.AgentDirs() {
		list, w := scanAgents(d.Path, "", d.Scope, nil)
		out, warnings = append(out, list...), append(warnings, w...)
	}
	return append(out, plugin...), warnings
}
