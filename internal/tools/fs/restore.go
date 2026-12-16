package fs

import (
	"encoding/json"
	"os"

	"github.com/estonshi/aperture-potatos/message"
)

// RestoreReads 照实测 claude 2.1.312：恢复会话时，历史里 Read / Write / Edit 成功碰过的文件都算读过；
// 按恢复这一刻的状态记，所以两段会话之间被改过的文件也不用重读，之后再被改才要。
func (w *Workspace) RestoreReads(sessionID string, history []message.Message) {
	paths := map[string]string{} // 调用 id → file_path
	for _, m := range history {
		for _, b := range m.Content {
			switch b := b.(type) {
			case *message.ToolCallBlock:
				if b.Name != "Read" && b.Name != "Write" && b.Name != "Edit" {
					continue
				}
				var in struct {
					FilePath string `json:"file_path"`
				}
				if json.Unmarshal(b.Input, &in) == nil && in.FilePath != "" {
					paths[b.ID] = in.FilePath
				}
			case *message.ToolResultBlock:
				p, ok := paths[b.CallID]
				if !ok || b.IsError || b.Outcome != message.OutcomeSuccess {
					continue
				}
				loc, err := w.ResolveFile(p)
				if err != nil {
					continue
				}
				if fi, err := os.Stat(loc.Abs()); err == nil && !fi.IsDir() {
					w.markRead(sessionID, loc.Abs(), fi)
				}
			}
		}
	}
}
