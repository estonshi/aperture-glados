package potat

import (
	"encoding/json"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/ext/mcp"
	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/tools/compat"
)

// Event 是展平后的 potatOS 事件；Data 是本包的某个载荷类型，还没映射的类型 Data 为 nil，原样转发用 Native。
type Event struct {
	Type      string
	Seq       uint64
	Time      time.Time
	SessionID string
	TurnID    string
	Step      int
	Path      []Hop
	Data      any

	native event.Event
}

// Native 返回 potatOS 原生事件的 JSON，给协议 B 的 rawEvents 通道用（dev-docs/08-protocol.md §8.3）。
func (e Event) Native() ([]byte, error) { return json.Marshal(e.native) }

type SessionStarted struct {
	SpecVersion string   `json:"spec_version"`
	Model       string   `json:"model"`
	Tools       []string `json:"tools,omitempty"`
	Commands    []string `json:"commands,omitempty"`
}

type InputAccepted struct {
	InputID  string `json:"input_id"`
	Mode     string `json:"mode"`
	Text     string `json:"text"`
	QueueLen int    `json:"queue_len"`
}

// InputDropped 是输入没进对话就被丢掉，比如被 UserPromptSubmit hook 拦下。
type InputDropped struct {
	InputID string `json:"input_id"`
	Reason  string `json:"reason"`
}

// InputInjected 是轮中插话被送进模型；协议 B 靠它发 message_read。
type InputInjected struct {
	InputIDs []string `json:"input_ids,omitempty"`
}

type TurnStarted struct {
	Trigger  string   `json:"trigger"`
	InputIDs []string `json:"input_ids,omitempty"`
}

type TurnCompleted struct {
	Outcome    Outcome    `json:"outcome"`
	StopReason string     `json:"stop_reason,omitempty"`
	Steps      int        `json:"steps"`
	Usage      Usage      `json:"usage"`
	Error      *ErrorInfo `json:"error,omitempty"`
	DurationMs int64      `json:"duration_ms"`
}

type MessageStarted struct {
	MessageID string `json:"message_id"`
	Role      string `json:"role"`
}

type MessageDelta struct {
	MessageID  string `json:"message_id"`
	BlockIndex int    `json:"block_index"`
	Channel    string `json:"channel"`
	Text       string `json:"text"`
}

// MessageCompleted 带完整内容，前端收到后用它覆盖按增量拼出来的部分。
type MessageCompleted struct {
	MessageID  string  `json:"message_id"`
	Role       string  `json:"role"`
	Content    []Block `json:"content,omitempty"`
	StopReason string  `json:"stop_reason,omitempty"`
	Partial    bool    `json:"partial"`
	Copy       bool    `json:"copy,omitempty"` // 回滚、压缩开新 epoch 时把留下的行复制一遍，内容以前已经给过前端
}

// StepCompleted 是一次模型调用结束，DurationMs 是这次调用的耗时。
type StepCompleted struct {
	MessageID  string `json:"message_id"`
	DurationMs int64  `json:"duration_ms"`
}

// MessageDiscarded 表示已渲染的增量要清掉（重试或拒答）。
type MessageDiscarded struct {
	MessageID string `json:"message_id"`
	Reason    string `json:"reason"`
}

type ReasoningDelta struct {
	MessageID  string `json:"message_id"`
	BlockIndex int    `json:"block_index"`
	Text       string `json:"text"`
}

type ReasoningCompleted struct {
	MessageID  string `json:"message_id"`
	BlockIndex int    `json:"block_index"`
	Text       string `json:"text"`
}

type ToolCallCompleted struct {
	MessageID  string          `json:"message_id"`
	CallID     string          `json:"call_id"`
	Name       string          `json:"name"`
	Input      json.RawMessage `json:"input,omitempty"`
	InputError string          `json:"input_error,omitempty"`
}

type ToolStarted struct {
	CallID  string          `json:"call_id"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input,omitempty"`
	Movable bool            `json:"movable,omitempty"`
}

type ToolCompleted struct {
	CallID     string          `json:"call_id"`
	Name       string          `json:"name"`
	Outcome    string          `json:"outcome"`
	IsError    bool            `json:"is_error"`
	Content    []Block         `json:"content,omitempty"`
	Structured json.RawMessage `json:"structured,omitempty"`
	DurationMs int64           `json:"duration_ms"`
}

type ApprovalRequested struct {
	ApprovalID string          `json:"approval_id"`
	CallID     string          `json:"call_id"`
	Name       string          `json:"name"`
	Input      json.RawMessage `json:"input,omitempty"`
}

type ApprovalResolved struct {
	ApprovalID string `json:"approval_id"`
	CallID     string `json:"call_id"`
	Verdict    string `json:"verdict"`
	Reason     string `json:"reason"`
	By         string `json:"by"`
}

type UsageUpdated struct {
	Step    Usage       `json:"step"`
	Total   Usage       `json:"total"`
	Context ContextInfo `json:"context"`
}

// CommandCompleted 是斜杠命令跑完，Text 给人看，Data 是命令自己的结构化结果（/context、/usage 的报告）。
type CommandCompleted struct {
	CommandID string          `json:"command_id"`
	Name      string          `json:"name"`
	Text      string          `json:"text"`
	Data      json.RawMessage `json:"data,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// MCPServerChanged 是一个 MCP server 的连接状态变了：connecting / ready / failed / disabled / closed。
type MCPServerChanged struct {
	Server string `json:"server"`
	State  string `json:"state"`
	Tools  int    `json:"tools"`
}

// Notice 是内核给人看的提示；Source 以 hook: 开头的是 hook 的 systemMessage。
type Notice struct {
	Source string `json:"source"`
	Text   string `json:"text"`
}

// ModelRetry 是调模型失败、等一会重试。
type ModelRetry struct {
	Attempt    int    `json:"attempt"`
	ErrorClass string `json:"error_class"`
	Status     int    `json:"status,omitempty"`
	DelayMs    int64  `json:"delay_ms"`
}

type CompactionStarted struct {
	Trigger string `json:"trigger"` // manual | auto | overflow | switch
}

type Compacted struct {
	Trigger    string `json:"trigger"`
	PreTokens  int64  `json:"pre_tokens"`
	PostTokens int64  `json:"post_tokens"`
}

type CompactionFailed struct {
	Trigger  string `json:"trigger"`
	Error    string `json:"error"`
	Canceled bool   `json:"canceled"`
}

// TasksSnapshot 是任务有变化；前台还是后台、起它的调用这些要用 Session.Tasks 读。
type TasksSnapshot struct{}

type TaskFinished struct {
	TaskID  string `json:"task_id"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

// ModelAnomaly 是模型输出疑似重复，只是提示，内核不因它改变行为（dev-docs/07-cli.md §7.2）。
type ModelAnomaly struct {
	MessageID  string `json:"message_id"`
	BlockIndex int    `json:"block_index"`
	Channel    string `json:"channel,omitempty"`
	Kind       string `json:"kind"`
	Offset     int    `json:"offset"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Fatal   bool   `json:"fatal"`
}

func fromEvent(ev event.Event) Event {
	out := Event{
		Type:      string(ev.Type),
		Seq:       ev.Seq,
		Time:      ev.Time,
		SessionID: ev.SessionID,
		TurnID:    ev.TurnID,
		Step:      ev.Step,
		Data:      fromPayload(ev.Data),
		native:    ev,
	}
	for _, h := range ev.Path {
		out.Path = append(out.Path, Hop{Kind: h.Kind, ID: h.ID, Name: h.Name, SessionID: h.SessionID, CallID: h.CallID})
	}
	return out
}

// fromPayload 只映射宿主层现在用到的类型，新前端要用别的类型时在这里补；工具名和参数一律换成 Claude Code 的（dev-docs/05-tools.md §5.1）。
func fromPayload(p event.Payload) any {
	switch d := p.(type) {
	case *event.SessionStarted:
		return &SessionStarted{SpecVersion: d.SpecVersion, Model: d.Model.Model, Tools: d.Tools, Commands: d.Commands}
	case *event.InputAccepted:
		return &InputAccepted{InputID: d.InputID, Mode: d.Mode, Text: d.Text, QueueLen: d.QueueLen}
	case *event.InputInjected:
		return &InputInjected{InputIDs: d.InputIDs}
	case *event.InputDropped:
		return &InputDropped{InputID: d.InputID, Reason: d.Reason}
	case *event.TurnStarted:
		return &TurnStarted{Trigger: d.Trigger, InputIDs: d.InputIDs}
	case *event.TurnCompleted:
		return &TurnCompleted{Outcome: Outcome(d.Outcome), StopReason: d.StopReason, Steps: d.Steps, Usage: fromUsage(d.Usage), Error: fromErrorInfo(d.Error), DurationMs: d.DurationMs}
	case *event.MessageStarted:
		return &MessageStarted{MessageID: d.MessageID, Role: string(d.Role)}
	case *event.MessageDelta:
		return &MessageDelta{MessageID: d.MessageID, BlockIndex: d.BlockIndex, Channel: d.Channel, Text: d.Text}
	case *event.MessageCompleted:
		m := d.Message
		return &MessageCompleted{MessageID: m.ID, Role: string(m.Role), Content: fromContent(m.Content), StopReason: m.StopReason, Partial: d.Partial, Copy: m.CopyOf != ""}
	case *event.StepCompleted:
		return &StepCompleted{MessageID: d.MessageID, DurationMs: d.DurationMs}
	case *event.MessageDiscarded:
		return &MessageDiscarded{MessageID: d.MessageID, Reason: d.Reason}
	case *event.ReasoningDelta:
		return &ReasoningDelta{MessageID: d.MessageID, BlockIndex: d.BlockIndex, Text: d.Text}
	case *event.ReasoningCompleted:
		return &ReasoningCompleted{MessageID: d.MessageID, BlockIndex: d.BlockIndex, Text: d.Text}
	case *event.ToolCallCompleted:
		return &ToolCallCompleted{MessageID: d.MessageID, CallID: d.CallID, Name: compat.ModelName(d.Name), Input: compat.ModelInput(d.Name, d.Input), InputError: d.InputError}
	case *event.ToolStarted:
		return &ToolStarted{CallID: d.CallID, Name: compat.ModelName(d.Name), Input: compat.ModelInput(d.Name, d.Input), Movable: d.Movable}
	case *event.ToolCompleted:
		return &ToolCompleted{CallID: d.CallID, Name: compat.ModelName(d.Name), Outcome: string(d.Outcome), IsError: d.IsError, Content: fromContent(d.Content), Structured: d.Structured, DurationMs: d.DurationMs}
	case *event.ApprovalRequested:
		return &ApprovalRequested{ApprovalID: d.ApprovalID, CallID: d.CallID, Name: compat.ModelName(d.Name), Input: compat.ModelInput(d.Name, d.Input)}
	case *event.ApprovalResolved:
		return &ApprovalResolved{ApprovalID: d.ApprovalID, CallID: d.CallID, Verdict: d.Verdict, Reason: d.Reason, By: d.By}
	case *event.UsageUpdated:
		c := d.Context
		return &UsageUpdated{Step: fromUsage(d.StepUsage), Total: fromUsage(d.SessionTotal), Context: ContextInfo{UsedTokens: c.UsedTokens, WindowTokens: c.WindowTokens, ThresholdTokens: c.ThresholdTokens}}
	case *event.CommandCompleted:
		return &CommandCompleted{CommandID: d.CommandID, Name: d.Name, Text: d.Text, Data: d.Data, Error: d.Error}
	case *event.Notice:
		return &Notice{Source: d.Source, Text: d.Text}
	case *event.ModelRetry:
		return &ModelRetry{Attempt: d.Attempt, ErrorClass: d.Error.Class, Status: d.Error.Status, DelayMs: d.DelayMs}
	case *event.ContextCompactionStarted:
		return &CompactionStarted{Trigger: d.Trigger}
	case *event.ContextCompacted:
		return &Compacted{Trigger: d.Trigger, PreTokens: d.PreTokens, PostTokens: d.PostTokens}
	case *event.ContextCompactionFailed:
		return &CompactionFailed{Trigger: d.Trigger, Error: d.Error, Canceled: d.Canceled}
	case *event.TasksSnapshot:
		return &TasksSnapshot{}
	case *event.TaskFinished:
		return &TaskFinished{TaskID: d.TaskID, Status: d.Status, Summary: d.Summary}
	case *event.ModelAnomaly:
		return &ModelAnomaly{MessageID: d.MessageID, BlockIndex: d.BlockIndex, Channel: d.Channel, Kind: d.Kind, Offset: d.Offset}
	case *event.Error:
		return &Error{Code: d.Code, Message: d.Message, Fatal: d.Fatal}
	case *mcp.ServerStatusEvent:
		return &MCPServerChanged{Server: d.Server, State: d.State, Tools: d.Tools}
	}
	return nil
}

func fromUsage(u message.Usage) Usage {
	return Usage{InputTokens: u.InputTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens, OutputTokens: u.OutputTokens, ReasoningTokens: u.ReasoningTokens}
}

func fromErrorInfo(e *event.ErrorInfo) *ErrorInfo {
	if e == nil {
		return nil
	}
	return &ErrorInfo{Class: e.Class, Status: e.Status, Message: e.Message}
}
