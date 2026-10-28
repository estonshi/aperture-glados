package compat

import (
	"context"
	"iter"

	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
)

// Wrap 在 provider 边界改名：发给模型前改成 Claude Code 的名字，模型回来后改回内核的。
// TokenCounter、CapabilityResolver 靠类型断言发现，包装后要按原 provider 有没有来原样转发（dev-docs/05-tools.md §5.1）。
func Wrap(p provider.Provider) provider.Provider {
	base := wrapped{p}
	_, counts := p.(provider.TokenCounter)
	_, resolves := p.(provider.CapabilityResolver)
	switch {
	case counts && resolves:
		return counterResolver{base}
	case counts:
		return counter{base}
	case resolves:
		return resolver{base}
	}
	return base
}

type wrapped struct{ inner provider.Provider }

func (w wrapped) API() provider.API { return w.inner.API() }
func (w wrapped) Endpoint() string  { return w.inner.Endpoint() }

func (w wrapped) Stream(ctx context.Context, req *provider.Request) iter.Seq2[provider.StreamEvent, error] {
	return func(yield func(provider.StreamEvent, error) bool) {
		for ev, err := range w.inner.Stream(ctx, toModel(req)) {
			if !yield(toKernel(ev), err) {
				return
			}
		}
	}
}

type counter struct{ wrapped }

func (c counter) CountTokens(ctx context.Context, req *provider.Request) (int64, error) {
	return c.inner.(provider.TokenCounter).CountTokens(ctx, toModel(req))
}

type resolver struct{ wrapped }

func (r resolver) ResolveCapabilities(ctx context.Context, m provider.ModelInfo) (provider.Capabilities, error) {
	return r.inner.(provider.CapabilityResolver).ResolveCapabilities(ctx, m)
}

type counterResolver struct{ wrapped }

func (c counterResolver) CountTokens(ctx context.Context, req *provider.Request) (int64, error) {
	return counter(c).CountTokens(ctx, req)
}

func (c counterResolver) ResolveCapabilities(ctx context.Context, m provider.ModelInfo) (provider.Capabilities, error) {
	return resolver(c).ResolveCapabilities(ctx, m)
}

// toModel 只复制要改的部分，内核手里的历史不能被改动。
func toModel(req *provider.Request) *provider.Request {
	r := *req
	r.Tools = make([]message.ToolDef, len(req.Tools))
	for i, t := range req.Tools {
		t.InputSchema = modelSchema(t.Name, t.InputSchema)
		t.Name = ModelName(t.Name)
		r.Tools[i] = t
	}
	r.Messages = make([]message.Message, len(req.Messages))
	for i, m := range req.Messages {
		m.Content = content(m.Content, true)
		r.Messages[i] = m
	}
	return &r
}

func toKernel(ev provider.StreamEvent) provider.StreamEvent {
	if ev.ToolName != "" {
		ev.ToolName = KernelName(ev.ToolName)
	}
	if ev.Block != nil {
		ev.Block = content(message.Content{ev.Block}, false)[0]
	}
	if ev.Message != nil {
		m := *ev.Message
		m.Content = content(m.Content, false)
		ev.Message = &m
	}
	return ev
}

func content(c message.Content, toModel bool) message.Content {
	var out message.Content
	for i, b := range c {
		nb := block(b, toModel)
		if nb == b {
			continue
		}
		if out == nil {
			out = make(message.Content, len(c))
			copy(out, c)
		}
		out[i] = nb
	}
	if out == nil {
		return c
	}
	return out
}

func block(b message.Block, toModel bool) message.Block {
	switch v := b.(type) {
	case *message.ToolCallBlock:
		cp := *v
		if toModel {
			cp.Name, cp.Input = ModelName(v.Name), ModelInput(v.Name, v.Input)
		} else {
			cp.Name, cp.Input = KernelName(v.Name), KernelInput(v.Name, v.Input)
		}
		if cp.Name == v.Name && string(cp.Input) == string(v.Input) {
			return b
		}
		return &cp
	case *message.ToolResultBlock:
		name := KernelName(v.Name)
		if toModel {
			name = ModelName(v.Name)
		}
		if name == v.Name {
			return b
		}
		cp := *v
		cp.Name = name
		return &cp
	}
	return b
}
