// Package potat 是宿主层接触 potatOS 的唯一入口，导出的签名里不出现 potatOS 类型（dev-docs/02-architecture.md §2）。
package potat

// Outcome 是一轮怎么结束的，取值与 kernel.Outcome 逐字相同，drift 测试守着。
type Outcome string

const (
	OutcomeCompleted   Outcome = "completed"
	OutcomeMaxSteps    Outcome = "max_steps"
	OutcomeMaxTokens   Outcome = "max_tokens"
	OutcomeRefused     Outcome = "refused"
	OutcomeHookStopped Outcome = "hook_stopped"
	OutcomeInterrupted Outcome = "interrupted"
	OutcomeError       Outcome = "error"
	OutcomeCanceled    Outcome = "canceled"
	OutcomeDropped     Outcome = "dropped"
	OutcomeCommand     Outcome = "command"
)

// Usage 是一次模型调用或累计的 token 数；InputTokens 含缓存命中的部分。
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
}

// ContextInfo 是模型调用后的窗口占用；WindowTokens 是会话的有效窗口。
type ContextInfo struct {
	UsedTokens      int64 `json:"used_tokens"`
	WindowTokens    int64 `json:"window_tokens"`
	ThresholdTokens int64 `json:"threshold_tokens"`
}

type ErrorInfo struct {
	Class   string `json:"class"`
	Status  int    `json:"status,omitempty"`
	Message string `json:"message"`
}

// Hop 是一层嵌套；事件的 Path 为空表示主对话，子 agent 和后台任务的事件带 Path。
type Hop struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	SessionID string `json:"session_id"`
	CallID    string `json:"call_id,omitempty"`
}
