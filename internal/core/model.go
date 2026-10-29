// Package core 把配置装配成 *kernel.Agent，config 到 potatOS 选项的转换都在这里（dev-docs/04-core.md）。
package core

import (
	_ "embed"
	"encoding/json"
	"fmt"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/anthropic"
	"github.com/estonshi/aperture-potatos/provider/openaichat"
	"github.com/estonshi/aperture-potatos/provider/openairesponses"

	"github.com/estonshi/aperture-glados/internal/config"
)

func NewProvider(m config.ModelConfig) (provider.Provider, error) {
	switch m.API {
	case config.APIAnthropic:
		return anthropic.New(anthropic.Config{APIKey: m.APIKey, BaseURL: m.BaseURL}), nil
	case config.APIOpenAIChat:
		return openaichat.New(openaichat.Config{APIKey: m.APIKey, BaseURL: m.BaseURL}), nil
	case config.APIOpenAIResponses:
		return openairesponses.New(openairesponses.Config{APIKey: m.APIKey, BaseURL: m.BaseURL}), nil
	}
	return nil, fmt.Errorf("unknown api %q", m.API)
}

// models.json 里声明的值优先，没声明的字段由 provider 查 Models API 补；ThinkingPrefixBound 这类查不到，只能靠声明。
//
//go:embed models.json
var modelsJSON []byte

type modelDecl struct {
	API          provider.API          `json:"api"`
	Model        string                `json:"model"` // 整串 glob，带前后 * 是为了认网关加了前缀的名字
	Capabilities provider.Capabilities `json:"capabilities"`
}

// capabilityOptions 按文件顺序声明，内核让后面的条目先填，所以具体型号写在通配条目后面。
func capabilityOptions() ([]kernel.Option, error) {
	var decls []modelDecl
	if err := json.Unmarshal(modelsJSON, &decls); err != nil {
		return nil, fmt.Errorf("models.json: %w", err)
	}
	opts := make([]kernel.Option, 0, len(decls))
	for _, d := range decls {
		if d.API == "" || d.Model == "" {
			return nil, fmt.Errorf("models.json: entry without api or model: %+v", d)
		}
		opts = append(opts, kernel.WithCapabilities(d.API, d.Model, d.Capabilities))
	}
	return opts, nil
}

// ModelParams 把 App 写法的思考强度换成 potatOS 的推理参数；off 是关掉推理，空串和 default 是模型默认。
func ModelParams(effort string) provider.Params {
	switch effort {
	case "", "default":
		return provider.Params{}
	case "off":
		return provider.Params{Reasoning: provider.ReasoningParams{Mode: provider.ReasoningOff}}
	}
	return provider.Params{Reasoning: provider.ReasoningParams{Effort: effort}}
}
