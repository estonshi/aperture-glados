package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"

	"github.com/estonshi/aperture-glados/internal/tools/compat"
)

// labelTitled 标记会话已经起过标题，恢复会话后不再起。
const labelTitled = "titled"

// Title 给会话起标题：用 haiku 档（没配就用主模型），只看第一句用户消息和第一条回复；起过的回空串。
func (a *Agent) Title(ctx context.Context, sess *kernel.Session) (string, error) {
	if sess.Info().Labels[labelTitled] != "" {
		return "", nil
	}
	var user, reply string
	for _, m := range sess.Messages() {
		switch {
		case user == "" && m.Role == message.RoleUser && m.Origin.Kind == message.OriginHuman:
			user = textOf(m.Content)
		case user != "" && m.Role == message.RoleAssistant:
			reply = textOf(m.Content)
		}
		if reply != "" {
			break
		}
	}
	if user == "" {
		return "", nil
	}
	ref := a.miniRef(sess)
	prompt := fmt.Sprintf(titlePrompt, clipRunes(user, 1000), clipRunes(reply, 1000))
	out, err := complete(ctx, sess, ref, &provider.Request{Messages: []message.Message{humanText(prompt)}}, "title")
	if err != nil {
		return "", err
	}
	title, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	title = clipRunes(strings.Trim(strings.TrimSpace(title), `"'“”「」。.`), 80)
	if title == "" {
		return "", nil
	}
	return title, sess.SetLabels(ctx, map[string]string{labelTitle: title, labelTitled: "1"})
}

// Suggest 问用户接下来最可能发什么：用会话当前的模型，不带工具、不思考，对话整理成文字给它；模型没把握时回空串（2026-10-30 定）。
func (a *Agent) Suggest(ctx context.Context, sess *kernel.Session) (string, error) {
	prompt := "<conversation>\n" + transcript(sess.Messages(), 8000) + "\n</conversation>\n\n" + suggestionPrompt
	req := &provider.Request{Messages: []message.Message{humanText(prompt)}, Params: ModelParams("off")}
	req.Params.MaxOutputTokens = 200
	out, err := complete(ctx, sess, sess.Model(), req, "suggestion")
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if line = strings.TrimSpace(line); line == "-" {
		return "", nil
	}
	return clipRunes(line, 200), nil
}

// miniRef 是 Mini 档的模型，没配就用会话当前的模型；参数由调用方自己给。
func (a *Agent) miniRef(sess *kernel.Session) provider.ModelRef {
	if m, ok := a.cfg.Model.Tiers["haiku"]; ok {
		return provider.ModelRef{Provider: a.prov, Model: m}
	}
	ref := sess.Model()
	ref.Params = provider.Params{}
	return ref
}

// transcript 把对话整理成文字：人和模型说的话，模型的工具调用压成一行，工具结果不带；超长时只留最后 max 个字。
// 原样转发消息不行：带工具调用块的请求，Anthropic 要求同时带工具定义。
func transcript(msgs []message.Message, max int) string {
	var lines []string
	for _, m := range msgs {
		switch {
		case m.Role == message.RoleUser && m.Origin.Kind == message.OriginHuman:
			if t := textOf(m.Content); t != "" {
				lines = append(lines, "User: "+t)
			}
		case m.Role == message.RoleAssistant:
			for _, b := range m.Content {
				switch b := b.(type) {
				case *message.TextBlock:
					if strings.TrimSpace(b.Text) != "" {
						lines = append(lines, "Assistant: "+b.Text)
					}
				case *message.ToolCallBlock:
					lines = append(lines, "Assistant used "+callSummary(b))
				}
			}
		}
	}
	out := strings.Join(lines, "\n")
	if r := []rune(out); len(r) > max {
		out = string(r[len(r)-max:])
	}
	return out
}

// callSummary 是一次工具调用的一行：工具名和最能说明它的那个参数。
func callSummary(b *message.ToolCallBlock) string {
	name := compat.ModelName(b.Name)
	var in map[string]any
	_ = json.Unmarshal(compat.ModelInput(b.Name, b.Input), &in)
	for _, k := range []string{"file_path", "command", "pattern", "url", "query", "description", "path"} {
		if s, ok := in[k].(string); ok && s != "" {
			return name + "(" + clipRunes(strings.Join(strings.Fields(s), " "), 120) + ")"
		}
	}
	return name
}

// complete 发一次不进主循环的模型调用，取回复的文字，并把这次调用记进会话账本。
func complete(ctx context.Context, sess *kernel.Session, ref provider.ModelRef, req *provider.Request, bucket string) (string, error) {
	req.Model = ref.Model
	if req.Params.MaxOutputTokens == 0 {
		req.Params.MaxOutputTokens = 4000
	}
	call := kernel.ModelCall{API: string(ref.Provider.API()), Endpoint: ref.Provider.Endpoint(), Model: ref.Model, StartedAt: time.Now(), Outcome: "failed"}
	defer func() { sess.RecordCalls(bucket, "", []kernel.ModelCall{call}) }()
	var final *message.Message
	for ev, err := range ref.Provider.Stream(ctx, req) {
		if err != nil {
			return "", err
		}
		switch ev.Kind {
		case provider.SEStart:
			call.ResponseID, call.RequestID = ev.ResponseID, ev.RequestID
		case provider.SEEnd:
			final = ev.Message
			if ev.Usage != nil {
				call.Usage = *ev.Usage
			}
		}
	}
	if final == nil {
		return "", errors.New("the model returned no message")
	}
	call.Outcome = "committed"
	return textOf(final.Content), nil
}

func humanText(s string) message.Message {
	return message.Message{Role: message.RoleUser, Origin: message.Origin{Kind: message.OriginHuman}, Content: message.Content{&message.TextBlock{Text: s}}}
}

func textOf(c message.Content) string {
	var parts []string
	for _, b := range c {
		if t, ok := b.(*message.TextBlock); ok && strings.TrimSpace(t.Text) != "" {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
