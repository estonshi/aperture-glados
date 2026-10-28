// Package web 是 WebFetch / WebSearch：都是我们自己的客户端工具，照常过规则和审批，模型调用由 handler 直接发（dev-docs/05-tools.md §5.6）。
package web

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
)

const sideMaxOutput = 16000 // 思考也算在里面，给小了会只剩思考没有回答

var errHostedUnsupported = errors.New("hosted tool unsupported")

// complete 发一次不进主循环的模型调用，收最后一条消息，并把这次调用记进会话账本。
func complete(ctx context.Context, tc *kernel.ToolContext, ref provider.ModelRef, req *provider.Request) (*message.Message, error) {
	req.Model = ref.Model
	if req.Params.MaxOutputTokens == 0 {
		req.Params.MaxOutputTokens = sideMaxOutput
	}
	call := kernel.ModelCall{API: string(ref.Provider.API()), Endpoint: ref.Provider.Endpoint(), Model: ref.Model, StartedAt: time.Now(), Outcome: "failed"}
	defer func() { tc.Session().RecordCalls("web", "", []kernel.ModelCall{call}) }()

	var final *message.Message
	for ev, err := range ref.Provider.Stream(ctx, req) {
		if err != nil {
			return nil, err
		}
		switch ev.Kind {
		case provider.SEStart:
			call.ResponseID, call.RequestID = ev.ResponseID, ev.RequestID
		case provider.SENotice:
			if ev.Notice != nil && ev.Notice.Kind == "hosted_tool_unsupported" {
				return nil, errHostedUnsupported
			}
		case provider.SEEnd:
			final = ev.Message
			if ev.Usage != nil {
				call.Usage = *ev.Usage
			}
		}
	}
	if final == nil {
		return nil, errors.New("the model returned no message")
	}
	call.Outcome = "committed"
	return final, nil
}

func text(m *message.Message) string {
	var parts []string
	for _, b := range m.Content {
		if t, ok := b.(*message.TextBlock); ok && strings.TrimSpace(t.Text) != "" {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func userText(s string) []message.Message {
	return []message.Message{{Role: message.RoleUser, Origin: message.Origin{Kind: message.OriginHuman}, Content: message.Content{&message.TextBlock{Text: s}}}}
}
