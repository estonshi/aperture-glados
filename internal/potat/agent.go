package potat

import (
	"context"
	"iter"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/core"
	"github.com/estonshi/aperture-glados/internal/tools/fs"
)

// Agent 包着 core.Agent，宿主层通过它建会话，看不到 potatOS 类型。
type Agent struct {
	ag *core.Agent
}

// New 的 asker 为 nil 时没人能批，要审批的调用一律拒绝，和 Claude Code 的 -p 一样。
func New(cfg *config.Config, asker Asker) (*Agent, error) { return newAgent(cfg, asker) }

// newAgent 的 extra 只给测试换模型用。
func newAgent(cfg *config.Config, asker Asker, extra ...kernel.Option) (*Agent, error) {
	ag, err := core.Build(cfg, extra...)
	if err != nil {
		return nil, err
	}
	if asker != nil {
		ag.SetAsk(askFunc(asker))
	}
	return &Agent{ag: ag}, nil
}

func (a *Agent) NewSession(ctx context.Context) (*Session, error) {
	s, err := a.ag.NewSession(ctx)
	if err != nil {
		return nil, err
	}
	return &Session{s: s}, nil
}

// ErrSessionNotFound 是 Resume 的 id 没存过。
var ErrSessionNotFound = kernel.ErrSessionNotFound

// Resume 重开存过的会话，「始终允许」的规则跟着恢复。
func (a *Agent) Resume(ctx context.Context, id string) (*Session, error) {
	s, err := a.ag.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Session{s: s}, nil
}

// ResumeFork 把存过的会话复制成一个新会话接着用，原会话不动（--fork-session）。
func (a *Agent) ResumeFork(ctx context.Context, id string) (*Session, error) {
	s, err := a.ag.ResumeFork(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Session{s: s}, nil
}

// SessionSummary 是 --resume 列表里的一行。
type SessionSummary struct {
	ID      string
	Title   string
	Updated time.Time
}

// Sessions 列出在当前工作目录说过话的会话，最近用过的在前。
func (a *Agent) Sessions(ctx context.Context) ([]SessionSummary, error) {
	found, err := a.ag.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SessionSummary, len(found))
	for i, s := range found {
		out[i] = SessionSummary(s)
	}
	return out, nil
}

func (a *Agent) Close(ctx context.Context) error { return a.ag.Close(ctx) }

// OnForever 接收「以后都允许」的规则串，App 存进自己的 allowRules；不设时写进配置目录的 settings.json。会话开始前调用。
func (a *Agent) OnForever(fn func(rules []string)) {
	a.ag.OnForever(func(_ string, rules []string) { fn(rules) })
}

// Announcements 是公司托管设置里的公告，前端在会话开始时展示。
func (a *Agent) Announcements() []string { return a.ag.Announcements() }

type Session struct {
	s *kernel.Session
}

func (s *Session) ID() string { return s.s.Info().SessionID }

// Send 把一句话交给会话：空闲时开一轮，正在跑时在下一次调模型前送进去；/命令 由内核认。
func (s *Session) Send(text string) error {
	_, err := s.s.Send(kernel.Text(text))
	return err
}

// Input 是协议 B 的一条消息：MessageID 是 App 给的 uuid，文件快照按它分组；Interrupt 是打断正在跑的一轮先跑它。
type Input struct {
	Text      string
	MessageID string
	Images    []Image
	Interrupt bool
}

type Image struct {
	MediaType string
	Data      []byte
}

// SendInput 和 Send 一样交给会话，返回内核分配的 input id。
func (s *Session) SendInput(in Input) (string, error) {
	ki := kernel.Text(in.Text)
	for _, img := range in.Images {
		ki.Parts = append(ki.Parts, &message.ImageBlock{MediaType: img.MediaType, Data: img.Data})
	}
	var opts []kernel.SendOption
	if in.MessageID != "" {
		opts = append(opts, kernel.WithMetadata(map[string]string{fs.MessageUUIDKey: in.MessageID}))
	}
	if in.Interrupt {
		opts = append(opts, kernel.WithMode(kernel.ModeInterrupt))
	}
	r, err := s.s.Send(ki, opts...)
	if err != nil {
		return "", err
	}
	return r.InputID(), nil
}

// Interrupt 停掉正在跑的一轮，排队的输入留着；没在跑时返回 false。
func (s *Session) Interrupt() bool { return s.s.Interrupt("interrupted by the user") }

// Subscribe 立刻订阅，之后 Send 的事件一个不漏；fn 在专门的 goroutine 里按顺序调用，children 为真时也要子 agent 和后台任务的事件。
func (s *Session) Subscribe(fn func(Event), children bool) (stop func(), err error) {
	var opts []kernel.SubscribeOption
	if !children {
		opts = append(opts, kernel.WithMaxDepth(0))
	}
	sub, err := s.s.SubscribeFunc(func(_ context.Context, ev event.Event) error {
		fn(fromEvent(ev))
		return nil
	}, opts...)
	if err != nil {
		return nil, err
	}
	return sub.Unsubscribe, nil
}

// CommandInfo 是一个斜杠命令，给前端列出来。
type CommandInfo struct {
	Name        string
	Description string
	ArgHint     string
}

func (s *Session) Commands() []CommandInfo {
	var out []CommandInfo
	for _, c := range s.s.Commands() {
		out = append(out, CommandInfo{Name: c.Name, Description: c.Description, ArgHint: c.ArgHint})
	}
	return out
}

// HistoryMessage 是恢复会话时给人回看的一条消息，只有人说的话、模型的回复和工具结果。
type HistoryMessage struct {
	Role    string // user | assistant | tool
	Content []Block
}

// History 是当前上下文里人、模型和工具的消息，系统行、提醒、命令展开的输入都不算。
func (s *Session) History() []HistoryMessage {
	var out []HistoryMessage
	for _, m := range s.s.Messages() {
		switch {
		case m.Role == message.RoleAssistant, m.Role == message.RoleTool:
		case m.Role == message.RoleUser && m.Origin.Kind == message.OriginHuman:
		default:
			continue
		}
		if blocks := fromContent(m.Content); len(blocks) > 0 {
			out = append(out, HistoryMessage{Role: string(m.Role), Content: blocks})
		}
	}
	return out
}

func (s *Session) Close(ctx context.Context) error { return s.s.Close(ctx) }

// RunCancelable 给 -p 用：提前结束迭代或 ctx 取消会停掉这一轮；REPL 和 stdio 不用它（dev-docs/07-cli.md §7.1）。
func (s *Session) RunCancelable(ctx context.Context, text string) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		for ev, err := range s.s.RunCancelable(ctx, kernel.Text(text)) {
			if err != nil {
				yield(Event{}, err)
				return
			}
			if !yield(fromEvent(ev), nil) {
				return
			}
		}
	}
}
