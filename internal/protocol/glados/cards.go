package glados

import (
	"encoding/json"
	"strings"
)

type part struct {
	Kind   string `json:"kind"`
	Tokens int64  `json:"tokens"`
}

// partGroups 把内核的上下文来源归成 Claude Code /context 那几类，App 现在显示的就是这些名字。
var partGroups = []struct {
	name  string
	kinds []string
}{
	{"System prompt", []string{"system"}},
	{"System tools", []string{"tool"}},
	{"Summary", []string{"summary", "epoch_head", "pin"}},
	{"Reminders", []string{"reminder"}},
	{"Messages", []string{"user", "assistant", "reasoning", "tool_call", "tool_result"}},
	{"Main session", []string{"parent"}},
}

// categories 是 App 的 ContextCategory：各类占用，加上剩余空间和自动压缩预留。
func categories(parts []part, used, window, threshold int64) []map[string]any {
	sums := map[string]int64{}
	for _, p := range parts {
		name := p.Kind
		for _, g := range partGroups {
			for _, k := range g.kinds {
				if k == p.Kind {
					name = g.name
				}
			}
		}
		sums[name] += p.Tokens
	}
	out := []map[string]any{}
	add := func(name string, tokens int64, kind string) {
		if tokens > 0 {
			out = append(out, map[string]any{"name": name, "tokens": tokens, "kind": kind})
		}
	}
	for _, g := range partGroups {
		add(g.name, sums[g.name], "used")
		delete(sums, g.name)
	}
	for name, n := range sums {
		add(name, n, "used") // 内核以后加的来源先原样列出
	}
	if threshold > 0 {
		add("Free space", max(threshold-used, 0), "free")
		add("Autocompact buffer", window-threshold, "buffer")
	} else {
		add("Free space", max(window-used, 0), "free")
	}
	return out
}

// commandCard 把 /context、/usage 的结构化结果画成 App 的卡片，App 不用再解析文字（§15.3）；别的命令返回 nil。
func commandCard(name string, data json.RawMessage) map[string]any {
	switch name {
	case "context":
		var r struct {
			Model struct {
				Model string `json:"model"`
			} `json:"model"`
			Window    int64  `json:"window_tokens"`
			Threshold int64  `json:"threshold_tokens"`
			Used      int64  `json:"used_tokens"`
			Parts     []part `json:"parts"`
		}
		if json.Unmarshal(data, &r) != nil {
			return nil
		}
		return map[string]any{"kind": "context", "model": r.Model.Model, "used": r.Used, "max": r.Window, "categories": categories(r.Parts, r.Used, r.Window, r.Threshold)}
	case "usage":
		var r struct {
			Usage struct {
				ByModel map[string]struct {
					Input      int64 `json:"input_tokens"`
					CacheRead  int64 `json:"cache_read_tokens"`
					CacheWrite int64 `json:"cache_write_tokens"`
					Output     int64 `json:"output_tokens"`
				} `json:"by_model"`
			} `json:"usage"`
		}
		if json.Unmarshal(data, &r) != nil {
			return nil
		}
		models := []map[string]any{}
		for key, u := range r.Usage.ByModel {
			_, model, _ := strings.Cut(key, "/") // 键是「api/模型」
			models = append(models, map[string]any{"model": model, "input": max(u.Input-u.CacheRead-u.CacheWrite, 0), "output": u.Output, "cacheRead": u.CacheRead, "cacheWrite": u.CacheWrite})
		}
		// 花费、耗时、增删行数 glados 还拿不到，填 0（2026-10-29 定）。
		return map[string]any{"kind": "usage", "costUSD": 0, "apiMs": 0, "totalMs": 0, "added": 0, "removed": 0, "models": models, "limits": nil, "limitsNote": "GLaDOS 还查不到额度和花费"}
	}
	return nil
}
