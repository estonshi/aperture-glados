// Package fakemodel 是测试用的假 Anthropic Messages 接口，按顺序回放写好的回复。
package fakemodel

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Model 按顺序回放 Replies，记下每次请求的正文。
type Model struct {
	mu       sync.Mutex
	Replies  []Reply
	Route    func(body string) (Reply, bool) // 先问它：后台并发的请求（标题、预测）按内容挑回复，不占 Replies 的顺序
	requests []string
}

// Reply 是一次回复：Tool 非空时回一个工具调用，In 是它的 JSON 参数，否则回 Text；Reject 非空时回 400 和这句错误；Thinking 非空时先回一段思考；Cut 时 Text 流完不收尾，发一个 overloaded 错误，内核会重试。
type Reply struct {
	Text     string
	Tool     string
	In       string
	Reject   string
	Thinking string
	Cut      bool
}

func (f *Model) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/messages") {
		http.NotFound(w, r) // provider 还会查模型信息，查不到就用默认值
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, string(body))
	rp, routed := Reply{}, false
	if f.Route != nil {
		rp, routed = f.Route(string(body))
	}
	if !routed && len(f.Replies) == 0 {
		f.mu.Unlock()
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"no more replies"}}`, http.StatusBadRequest)
		return
	}
	if !routed {
		rp = f.Replies[0]
		f.Replies = f.Replies[1:]
	}
	n := len(f.requests)
	f.mu.Unlock()
	if rp.Reject != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "message": rp.Reject}})
		_, _ = w.Write(b)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	ev := func(typ string, data any) {
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": fmt.Sprintf("msg_%d", n), "type": "message", "role": "assistant", "model": "claude-opus-5-5", "content": []any{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
	stop := "end_turn"
	idx := 0
	if rp.Thinking != "" {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": rp.Thinking}})
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "signature_delta", "signature": "sig"}})
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		idx = 1
	}
	if rp.Tool != "" {
		stop = "tool_use"
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", n), "name": rp.Tool, "input": map[string]any{}}})
		ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": rp.In}})
	} else {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
		for _, part := range strings.SplitAfter(rp.Text, " ") {
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "text_delta", "text": part}})
		}
		if rp.Cut {
			ev("error", map[string]any{"type": "error", "error": map[string]string{"type": "overloaded_error", "message": "Overloaded"}})
			return
		}
	}
	ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	ev("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 5}})
	ev("message_stop", map[string]any{"type": "message_stop"})
}

// LastRequest 是最近一次请求的正文。
func (f *Model) LastRequest() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

// Requests 是收到的全部请求正文，按到达先后。
func (f *Model) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}
