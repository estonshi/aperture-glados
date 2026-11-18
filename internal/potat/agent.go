package potat

import (
	"context"
	"iter"
	"slices"
	"strings"
	"sync"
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

// MCPApprover 是能在启动时问人的前端（REPL）：项目里的 MCP server 照 CC 用之前问一次，回 yes / all / no；-p 和 serve 不问。
type MCPApprover interface {
	ApproveMCP(name, source string) (string, error)
}

// New 的 asker 为 nil 时没人能批，要审批的调用一律拒绝，和 Claude Code 的 -p 一样。
func New(cfg *config.Config, asker Asker) (*Agent, error) { return newAgent(cfg, asker) }

// newAgent 的 extra 只给测试换模型用。
func newAgent(cfg *config.Config, asker Asker, extra ...kernel.Option) (*Agent, error) {
	if ap, ok := asker.(MCPApprover); ok {
		for _, s := range core.PendingProjectMCP(cfg) {
			choice, err := ap.ApproveMCP(s.Name, s.Source)
			if err != nil {
				return nil, err
			}
			if err := core.RecordProjectMCP(cfg, s.Name, choice); err != nil {
				return nil, err
			}
			if choice == "all" {
				break
			}
		}
	}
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

// ErrUnknownAgent 是指定的主 agent 名字找不到定义。
var ErrUnknownAgent = core.ErrUnknownAgent

// Resume 重开存过的会话，「始终允许」的规则跟着恢复。
func (a *Agent) Resume(ctx context.Context, id string) (*Session, error) {
	s, err := a.ag.Resume(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Session{s: s}, nil
}

// ResumeFork 把存过的会话复制成一个新会话接着用，原会话不动（--fork-session）。
// at 非空时只复制到这条输入之前（input id）。
func (a *Agent) ResumeFork(ctx context.Context, id, at string) (*Session, error) {
	s, err := a.ag.ResumeFork(ctx, id, at)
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
	return summaries(found), nil
}

// StoredSessions 不装配 agent 就读出会话列表：--continue / --resume 要在选主 agent 之前知道恢复哪个会话。
func StoredSessions(cfg *config.Config) ([]SessionSummary, error) {
	found, err := core.StoredSessions(cfg)
	if err != nil {
		return nil, err
	}
	return summaries(found), nil
}

func summaries(found []core.SessionSummary) []SessionSummary {
	out := make([]SessionSummary, len(found))
	for i, s := range found {
		out[i] = SessionSummary(s)
	}
	return out
}

// MainAgent 是这个会话用的主 agent 名字，空是默认的。
func (a *Agent) MainAgent() string { return a.ag.MainAgent() }

// ModelName 是主 agent 实际用的模型名；模型被主 agent 换过时和配置里的不一样。
func (a *Agent) ModelName() string { return a.ag.ModelName() }

// ModelEffort 是主 agent 实际用的思考强度。
func (a *Agent) ModelEffort() string { return a.ag.ModelEffort() }

func (a *Agent) Close(ctx context.Context) error { return a.ag.Close(ctx) }

// OnForever 接收「以后都允许」的规则串，App 存进自己的 allowRules；不设时写进配置目录的 settings.json。会话开始前调用。
func (a *Agent) OnForever(fn func(rules []string)) {
	a.ag.OnForever(func(_ string, rules []string) { fn(rules) })
}

// Announcements 是公司托管设置里的公告，前端在会话开始时展示。
func (a *Agent) Announcements() []string { return a.ag.Announcements() }

// SkillInfo 是会话信息面板里的一个 skill。
type SkillInfo = core.SkillInfo

// Skills 列出这次能用的 skill。
func (a *Agent) Skills(ctx context.Context) []SkillInfo { return a.ag.Skills(ctx) }

// PluginInfo 是会话信息面板里的一个插件。
type PluginInfo = core.PluginInfo

// Plugins 列出这次启用的插件。
func (a *Agent) Plugins() []PluginInfo { return a.ag.Plugins() }

// AgentInfo 是会话信息面板里的一个子 agent。
type AgentInfo = core.AgentInfo

// Agents 列出这次能用的子 agent。
func (a *Agent) Agents() []AgentInfo { return a.ag.Agents() }

type Session struct {
	s    *kernel.Session
	cmds sync.Map // 斜杠命令的 id → 回执，Prompted 用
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
	if strings.HasPrefix(in.Text, "/") {
		s.cmds.Store(r.InputID(), r)
	}
	return r.InputID(), nil
}

// Prompted 是这条命令跑完带出了一轮（skill 这类带提示词的命令）；命令完成的事件先于那一轮发出，前端据此先不结束。
func (s *Session) Prompted(commandID string) bool {
	v, ok := s.cmds.LoadAndDelete(commandID)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second) // 回执紧跟着命令完成的事件就有结果
	defer cancel()
	res, err := v.(*kernel.Receipt).Wait(ctx)
	return err == nil && res.Command != nil && res.Command.Prompt != nil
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
		if s.isCommand(text) {
			s.runCommand(ctx, text, yield)
			return
		}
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

// isCommand 照内核的认法：/ 后面到空白为止是注册过的命令名或别名；认不出的 /xxx 内核当普通的一句话。
func (s *Session) isCommand(text string) bool {
	rest, ok := strings.CutPrefix(text, "/")
	if !ok {
		return false
	}
	name, _, _ := strings.Cut(strings.Join(strings.Fields(rest), " "), " ")
	for _, c := range s.s.Commands() {
		if c.Name == name || slices.Contains(c.Aliases, name) {
			return true
		}
	}
	return false
}

// runCommand 照 CC 把 -p 的斜杠命令当一轮跑完：只出结果的命令补一个 command 结局，带提示词的命令（skill 这类）接着跑它带出的那一轮。
func (s *Session) runCommand(ctx context.Context, text string, yield func(Event, error) bool) {
	ch := make(chan event.Event, 64)
	sub, err := s.s.Subscribe(ch, kernel.WithMaxDepth(0)) // 先订阅再发，命令完成后紧跟的那条输入不会漏
	if err != nil {
		yield(Event{}, err)
		return
	}
	defer sub.Unsubscribe()
	r, err := s.s.Send(kernel.Text(text))
	if err != nil {
		yield(Event{}, err)
		return
	}
	var promptID, turnID string
	prompted, settled := false, false
	defer func() {
		switch {
		case settled:
		case turnID != "":
			s.s.InterruptTurn(turnID, "run canceled")
		case promptID != "":
			_ = s.s.Withdraw(promptID)
		}
	}()
	for {
		var ev event.Event
		select {
		case ev = <-ch:
		case <-sub.Done():
			yield(Event{}, sub.Err())
			return
		case <-ctx.Done():
			yield(Event{}, context.Cause(ctx))
			return
		}
		switch d := ev.Data.(type) {
		case *event.CommandCompleted:
			if d.CommandID != r.InputID() {
				continue
			}
			if !yield(fromEvent(ev), nil) {
				return
			}
			res, err := r.Wait(ctx)
			if prompted = err == nil && res.Command != nil && res.Command.Prompt != nil; !prompted {
				settled = true
				yield(Event{Data: &TurnCompleted{Outcome: OutcomeCommand}}, nil)
				return
			}
			continue
		case *event.InputAccepted:
			if prompted && promptID == "" && d.Origin.Kind == message.OriginCommand {
				promptID = d.InputID
			}
			continue
		case *event.TurnStarted:
			if promptID != "" && turnID == "" && slices.Contains(d.InputIDs, promptID) {
				turnID = d.TurnID
			}
		}
		if turnID == "" || ev.TurnID != turnID {
			continue
		}
		if !yield(fromEvent(ev), nil) {
			return
		}
		if d, ok := ev.Data.(*event.TurnCompleted); ok && d.TurnID == turnID {
			settled = true
			return
		}
	}
}

// ErrUnknownInput 是回滚或分叉的截点不在当前 epoch（压缩之前的退不回去）；ErrCapability 是模型做不到的配置，比如窗口不大于输出上限。
var (
	ErrUnknownInput = kernel.ErrUnknownInput
	ErrCapability   = kernel.ErrCapability
	ErrNotMovable   = kernel.ErrNotMovable
	ErrTaskNotFound = kernel.ErrTaskNotFound
)

// OnModeChange 在权限模式变了时回调（包括批准计划后自动离开 plan），会话开始前调用。
func (a *Agent) OnModeChange(fn func(mode string)) {
	a.ag.OnModeChange(func(_, mode string) { fn(mode) })
}

func (a *Agent) SetMode(sess *Session, mode string) error { return a.ag.SetMode(sess.s, mode) }

func (a *Agent) Mode(sess *Session) string { return a.ag.Mode(sess.s) }

// SwitchModel 换模型和思考强度，从下一轮生效。
func (a *Agent) SwitchModel(ctx context.Context, sess *Session, model, effort string) error {
	return a.ag.SwitchModel(ctx, sess.s, model, effort)
}

// RevertReport 是退文件动到的文件和增删行数。
type RevertReport struct {
	Files      []string
	Insertions int
	Deletions  int
}

// RevertFiles 把文件退回到 groups 里第一条消息之前，groups 是消息 uuid，按先后排。
func (a *Agent) RevertFiles(sess *Session, groups []string, dryRun bool) (RevertReport, error) {
	r, err := a.ag.RevertFiles(sess.ID(), groups, dryRun)
	return RevertReport{Files: r.Files, Insertions: r.Insertions, Deletions: r.Deletions}, err
}

// CodeChanges 是这个进程里 Edit、Write 累计增加和删除的行数（/usage）。
func (a *Agent) CodeChanges() (added, removed int) { return a.ag.CodeChanges() }

// SideAsk 是一次旁路提问；Model、Effort、BaseURL 有一个不空就另开一个旁路问完扔掉。
type SideAsk struct {
	Question string
	Fresh    bool
	Model    string
	Effort   string
	BaseURL  string
	APIKey   string
	API      string
	OnEvent  func(Event) // 不空时交出旁路自己的事件
	Images   []Image
}

// SideQuestion 带着主会话的上下文问一句，回答不进主对话。
func (a *Agent) SideQuestion(ctx context.Context, sess *Session, q SideAsk) (string, error) {
	ask := core.SideAsk{Question: q.Question, Fresh: q.Fresh, Model: q.Model, Effort: q.Effort, BaseURL: q.BaseURL, APIKey: q.APIKey, API: q.API}
	for _, img := range q.Images {
		ask.Images = append(ask.Images, &message.ImageBlock{MediaType: img.MediaType, Data: img.Data})
	}
	if q.OnEvent != nil {
		ask.OnEvent = func(ev event.Event) { q.OnEvent(fromEvent(ev)) }
	}
	return a.ag.SideQuestion(ctx, sess.s, ask)
}

// ContextReport 是当前上下文的占用和按来源的拆分。
type ContextReport struct {
	Model     string
	Window    int64
	Threshold int64
	Used      int64
	Parts     []ContextPart
}

type ContextPart struct {
	Kind   string
	Name   string
	Tokens int64
}

func (s *Session) Context() ContextReport {
	r := s.s.Context()
	out := ContextReport{Model: r.Model.Model, Window: r.Window, Threshold: r.Threshold, Used: r.Used}
	for _, p := range r.Parts {
		out.Parts = append(out.Parts, ContextPart{Kind: p.Kind, Name: p.Name, Tokens: p.Tokens})
	}
	return out
}

// SetContextWindow 改会话的窗口，这一轮的下一次模型调用起生效；0 跟回模型的窗口。
func (s *Session) SetContextWindow(n int) error { return s.s.SetContextWindow(n) }

// Rewind 退到这条输入之前（input id），只能在当前 epoch 内。
func (s *Session) Rewind(ctx context.Context, inputID string) error {
	_, err := s.s.Rewind(ctx, inputID)
	return err
}

// BackgroundCall 把前台正在跑的工具调用转到后台。
func (s *Session) BackgroundCall(ctx context.Context, callID string) error {
	_, err := s.s.BackgroundCall(ctx, callID)
	return err
}

// TaskInfo 是一个后台任务现在的样子；Foreground 是还有前台调用在等它（可转后台的工具每次调用都是这样的任务）。
type TaskInfo struct {
	ID         string
	Kind       string
	Title      string
	CallID     string
	Status     string
	Foreground bool
}

// Tasks 读最近发布的任务状态，不等会话，事件回调里也能调。
func (s *Session) Tasks() []TaskInfo {
	var out []TaskInfo
	for _, t := range s.s.Tasks().List() {
		out = append(out, TaskInfo{ID: t.ID, Kind: t.Kind, Title: t.Title, CallID: t.CallID, Status: string(t.Status), Foreground: t.Foreground})
	}
	return out
}

func (s *Session) StopTask(ctx context.Context, id string) error {
	return s.s.Tasks().Stop(ctx, id, "stopped by the user")
}

// TaskOutput 是后台任务目前的输出：还在跑的给进度文字，跑完的给结果。
func (s *Session) TaskOutput(ctx context.Context, id string) (string, error) {
	info, err := s.s.Tasks().Inspect(ctx, id)
	if err != nil {
		return "", err
	}
	if r := info.Result; r != nil {
		var b strings.Builder
		for _, blk := range fromContent(r.Content) {
			b.WriteString(blk.Text)
		}
		if b.Len() > 0 {
			return b.String(), nil
		}
		return r.Summary, nil
	}
	if info.Error != "" {
		return info.Error, nil
	}
	return info.Progress.Text, nil
}

// Title 给会话起标题（只起一次）；起过或没东西可起时回空串。
func (a *Agent) Title(ctx context.Context, sess *Session) (string, error) {
	return a.ag.Title(ctx, sess.s)
}

// Suggest 预测用户的下一句；模型没把握时回空串。
func (a *Agent) Suggest(ctx context.Context, sess *Session) (string, error) {
	return a.ag.Suggest(ctx, sess.s)
}

// MCPStatus 是一个 MCP server 的状态。
type MCPStatus = core.MCPStatus

// MCP 是这个会话看到的各 MCP server 的状态。
func (a *Agent) MCP(sess *Session) []MCPStatus { return a.ag.MCP(sess.s) }

// MCPRefusal 是重连、启停被拒的原因（没有这个 server、被策略挡掉、已停用、要先登录）。
type MCPRefusal = core.MCPRefusal

// ReconnectMCP 让一个 MCP server 重连，不等结果。
func (a *Agent) ReconnectMCP(name string) error { return a.ag.ReconnectMCP(name) }

// SetMCPEnabled 启用或停用一个 MCP server，按项目记下。
func (a *Agent) SetMCPEnabled(name string, on bool) error { return a.ag.SetMCPEnabled(name, on) }

// MCPLogin 走浏览器给一个 MCP server 登录，token 存进配置目录。
func MCPLogin(ctx context.Context, cfg *config.Config, s config.MCPServer) error {
	return core.MCPLogin(ctx, cfg, s)
}

// MCPLogout 删掉这个 server 的登录凭据；没登录过回 false。
func MCPLogout(cfg *config.Config, name string) (bool, error) { return core.MCPLogout(cfg, name) }

// FindMCP 按名字找配置里的 MCP server。
func FindMCP(cfg *config.Config, name string) (config.MCPServer, bool) {
	return core.FindMCP(cfg, name)
}

// MCPList 照 claude mcp list 把各 server 连一遍看状态：和会话一样装配，连完就关。
// 不套主 agent：只看配置和连接状态，settings 里的 agent 写错也不该让它失败。
func MCPList(ctx context.Context, cfg *config.Config) ([]MCPStatus, error) {
	cfg.NoHooks, cfg.NoMainAgent = true, true
	ag, err := core.Build(cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ag.Close(context.WithoutCancel(ctx)) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sess.Close(context.WithoutCancel(ctx)) }()
	return ag.MCP(sess), nil
}
