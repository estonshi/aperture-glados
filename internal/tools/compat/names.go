// Package compat 把 potatOS 里和 Claude Code 对不上的工具名、字段名在边界上改过来；内核里一律用 potatOS 的名字，
// 模型、App、hook、规则串一律见 Claude Code 的名字（dev-docs/05-tools.md §5.1）。
package compat

import (
	"bytes"
	"encoding/json"
)

type rename struct {
	kernel, model string
	fields        map[string]string // 内核字段 → Claude Code 字段
}

var renames = []rename{
	{kernel: "subagent", model: "Agent", fields: map[string]string{"agent_type": "subagent_type"}},
	{kernel: "skill", model: "Skill", fields: map[string]string{"name": "skill"}},
}

// commonFields 对所有工具都改：内核给声明了 Background 的工具加的开关叫 background。
var commonFields = map[string]string{"background": "run_in_background"}

// aliases 是 Claude Code 的旧名，只在解析规则串和 hook matcher 时会碰到（dev-docs/05-tools.md §5.5）。
var aliases = map[string]string{"Task": "subagent"}

func byKernel(name string) *rename {
	for i := range renames {
		if renames[i].kernel == name {
			return &renames[i]
		}
	}
	return nil
}

func byModel(name string) *rename {
	for i := range renames {
		if renames[i].model == name {
			return &renames[i]
		}
	}
	return nil
}

// ModelName 是内核工具名在模型、App、hook 那边的名字。
func ModelName(kernelName string) string {
	if r := byKernel(kernelName); r != nil {
		return r.model
	}
	return kernelName
}

// KernelName 是 Claude Code 的工具名（含旧名 Task）在内核里的名字。
func KernelName(modelName string) string {
	if r := byModel(modelName); r != nil {
		return r.kernel
	}
	if k, ok := aliases[modelName]; ok {
		return k
	}
	return modelName
}

// ModelInput 把内核形状的调用参数改成 Claude Code 的字段名。
func ModelInput(kernelName string, in json.RawMessage) json.RawMessage {
	return renameKeys(in, fieldMap(byKernel(kernelName), false))
}

// KernelInput 把 Claude Code 形状的调用参数改回内核的字段名；modelName 是模型那边的工具名。
func KernelInput(modelName string, in json.RawMessage) json.RawMessage {
	return renameKeys(in, fieldMap(byModel(modelName), true))
}

func fieldMap(r *rename, toKernel bool) map[string]string {
	m := map[string]string{}
	add := func(from, to string) {
		if toKernel {
			from, to = to, from
		}
		m[from] = to
	}
	for k, v := range commonFields {
		add(k, v)
	}
	if r != nil {
		for k, v := range r.fields {
			add(k, v)
		}
	}
	return m
}

// modelSchema 改 properties 的键和 required 里的名字，其余字节不动，提示词缓存才稳定。
func modelSchema(kernelName string, schema json.RawMessage) json.RawMessage {
	m := fieldMap(byKernel(kernelName), false)
	keys, vals, ok := entries(schema)
	if !ok {
		return schema
	}
	changed := false
	for i, k := range keys {
		switch k {
		case "properties":
			if v := renameKeys(vals[i], m); !bytes.Equal(v, vals[i]) {
				vals[i], changed = v, true
			}
		case "required":
			var req []string
			if json.Unmarshal(vals[i], &req) != nil {
				continue
			}
			hit := false
			for j, r := range req {
				if to, ok := m[r]; ok {
					req[j], hit = to, true
				}
			}
			if hit {
				vals[i], _ = json.Marshal(req)
				changed = true
			}
		}
	}
	if !changed {
		return schema
	}
	return build(keys, vals)
}

// renameKeys 按顺序改一个 JSON 对象顶层的键；没有要改的键时原样返回。
func renameKeys(obj json.RawMessage, m map[string]string) json.RawMessage {
	if len(m) == 0 {
		return obj
	}
	keys, vals, ok := entries(obj)
	if !ok {
		return obj
	}
	changed := false
	for i, k := range keys {
		if to, ok := m[k]; ok {
			keys[i], changed = to, true
		}
	}
	if !changed {
		return obj
	}
	return build(keys, vals)
}

// entries 按出现顺序拆开一个 JSON 对象。
func entries(obj json.RawMessage) ([]string, []json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(obj))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, nil, false
	}
	var keys []string
	var vals []json.RawMessage
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, nil, false
		}
		k, ok := t.(string)
		if !ok {
			return nil, nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, false
		}
		keys, vals = append(keys, k), append(vals, v)
	}
	return keys, vals, true
}

func build(keys []string, vals []json.RawMessage) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		name, _ := json.Marshal(k)
		b.Write(name)
		b.WriteByte(':')
		b.Write(vals[i])
	}
	b.WriteByte('}')
	return b.Bytes()
}
