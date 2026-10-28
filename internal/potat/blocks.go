package potat

import (
	"encoding/json"

	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"

	"github.com/estonshi/aperture-glados/internal/tools/compat"
)

// Block 是宿主层看到的内容块，协议层再把它转成各自的形状（dev-docs/08-protocol.md §8.2.4）。
type Block struct {
	Type      string          `json:"type"` // text | thinking | tool_use | tool_result
	Text      string          `json:"text,omitempty"`
	Signature string          `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Content   []Block         `json:"content,omitempty"` // tool_result 的内容；图片等类型按协议需要再补
}

// fromContent 丢掉宿主不展示的块（reminder、opaque、hosted 等）。
func fromContent(c message.Content) []Block {
	var out []Block
	for _, b := range c {
		if blk, ok := fromBlock(b); ok {
			out = append(out, blk)
		}
	}
	return out
}

func fromBlock(b message.Block) (Block, bool) {
	switch b := b.(type) {
	case *message.TextBlock:
		return Block{Type: "text", Text: b.Text}, true
	case *message.ReasoningBlock:
		return Block{Type: "thinking", Text: b.Text, Signature: signature(b.Native)}, true
	case *message.ToolCallBlock:
		return Block{Type: "tool_use", ID: b.ID, Name: compat.ModelName(b.Name), Input: compat.ModelInput(b.Name, b.Input)}, true
	case *message.ToolResultBlock:
		return Block{Type: "tool_result", ID: b.CallID, Name: compat.ModelName(b.Name), IsError: b.IsError, Content: fromContent(b.Content)}, true
	}
	return Block{}, false
}

// signature 只在订阅带 kernel.WithNative 时取得到，公开事件里的 Native 被内核清空了。
func signature(n *message.Native) string {
	if n == nil || n.API != string(provider.APIAnthropicMessages) {
		return ""
	}
	var raw struct {
		Signature string `json:"signature"`
	}
	_ = json.Unmarshal(n.Raw, &raw)
	return raw.Signature
}
