package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/tools/compat"
	"github.com/estonshi/aperture-glados/internal/tools/fs"
)

// SwitchModel 换模型和思考强度，从下一轮生效；两样一起给，免得先后两次切换时后一次用回旧的另一样。名字带 [1m] 时窗口也换成 1M。
func (a *Agent) SwitchModel(ctx context.Context, sess *kernel.Session, model, effort string) error {
	ref := sess.Model()
	name, big := strings.CutSuffix(model, "[1m]")
	ref.Model, ref.Params = name, ModelParams(effort)
	if err := sess.SwitchModel(ctx, ref); err != nil {
		return err
	}
	if big {
		return sess.SetContextWindow(1_000_000)
	}
	return nil
}

// RevertFiles 把文件退回到 groups 里第一条消息之前；groups 是 App 的消息 uuid，按先后排（dev-docs/05-tools.md §5.7）。
func (a *Agent) RevertFiles(sessionID string, groups []string, dryRun bool) (fs.RevertReport, error) {
	return a.ws.Revert(sessionID, groups, dryRun)
}

// CodeChanges 是这个进程里 Edit、Write 累计增加和删除的行数（/usage）。
func (a *Agent) CodeChanges() (added, removed int) { return a.ws.CodeChanges() }

// SideAsk 是一次旁路提问；Model、Effort、BaseURL 有一个不空就另开一个旁路，问完扔掉，常用的那个不动。
type SideAsk struct {
	Question string
	Fresh    bool // App 新开了旁路面板，以前的旁路问答不要了
	Model    string
	Effort   string
	BaseURL  string
	APIKey   string
	API      string            // 别家档的协议，空就跟主会话一样
	OnEvent  func(event.Event) // 不空时交出旁路自己的事件，App 小窗要边跑边画工具卡
	Images   []*message.ImageBlock
}

const sideChat = "btw"

// sideTools 是旁路会话能用的工具：只读的（2026-10-29 定）。
var sideTools = []string{"Read", "Glob", "Grep", "WebFetch", "WebSearch"}

// SideQuestion 在主会话的旁路会话里问一句，带着主会话当前的上下文，回答不进主对话；ctx 取消就停下。
func (a *Agent) SideQuestion(ctx context.Context, sess *kernel.Session, q SideAsk) (string, error) {
	name := sideChat
	pick := q.Model != "" || q.Effort != "" || q.BaseURL != ""
	if pick {
		name = sideChat + "-pick"
	}
	if q.Fresh || pick {
		_ = sess.DropSideChat(ctx, name) // 没开过时报错，不用管
	}
	side, err := sess.SideChat(ctx, name, kernel.ForkTools(sideTools...))
	if err != nil {
		return "", err
	}
	if pick {
		defer func() { _ = sess.DropSideChat(context.WithoutCancel(ctx), name) }()
		ref := side.Model()
		if q.BaseURL != "" {
			p, err := NewProvider(config.ModelConfig{API: cmp.Or(q.API, a.cfg.Model.API), BaseURL: q.BaseURL, APIKey: q.APIKey})
			if err != nil {
				return "", err
			}
			ref.Provider = compat.Wrap(p)
		}
		if q.Model != "" {
			ref.Model = strings.TrimSuffix(q.Model, "[1m]")
		}
		if q.Effort != "" {
			ref.Params = ModelParams(q.Effort)
		}
		if err := side.SwitchModel(ctx, ref); err != nil {
			return "", err
		}
	}
	if q.OnEvent != nil {
		ended := make(chan struct{}, 1)
		sub, err := side.SubscribeFunc(func(_ context.Context, ev event.Event) error {
			q.OnEvent(ev)
			if ev.Type == event.TypeTurnCompleted {
				select {
				case ended <- struct{}{}:
				default:
				}
			}
			return nil
		}, kernel.WithMaxDepth(0))
		if err != nil {
			return "", err
		}
		defer func() {
			select { // 订阅在另一个 goroutine 里交事件，等它交完这一轮再退订，最后几张工具卡才不会丢
			case <-ended:
			case <-time.After(time.Second):
			}
			sub.Unsubscribe()
		}()
	}
	in := kernel.Text(sideChatNote + q.Question)
	for _, img := range q.Images {
		in.Parts = append(in.Parts, img)
	}
	rcpt, err := side.Send(in)
	if err != nil {
		return "", err
	}
	res, err := rcpt.Wait(ctx)
	if err != nil {
		side.Interrupt("the side question was canceled")
		return "", err
	}
	if res.Outcome != kernel.OutcomeCompleted {
		if res.Err != nil {
			return "", res.Err
		}
		return "", fmt.Errorf("the side question ended %s", res.Outcome)
	}
	if res.FinalText == "" {
		return "", errors.New("the model gave no answer")
	}
	return res.FinalText, nil
}
