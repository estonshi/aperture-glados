package fs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
)

type writeIn struct {
	FilePath string `json:"file_path"`
	Content  string `json:"content"`
}

// Write 的说明和入参说明是系统提示词的一部分，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。
func Write(ws *Workspace) kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "Write",
		Description: "Writes a whole file, creating parent directories as needed. An existing file must be Read first. Prefer Edit for partial changes.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {"type": "string", "description": "The path of the file to write"},
    "content": {"type": "string", "description": "The full content to write to the file"}
  },
  "required": ["file_path", "content"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Serial,
		Timeout:     30 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in writeIn) (kernel.ToolResult, error) {
		loc, err := ws.ResolveFile(in.FilePath)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		root, err := loc.Root()
		if err != nil {
			return kernel.ToolResult{}, err
		}
		defer root.Close()
		sid := sessionID(tc)
		mode := os.FileMode(0o644)
		fi, err := root.Stat(loc.Rel)
		existed := err == nil
		switch {
		case existed && fi.IsDir():
			return kernel.ErrorResult("%s is a directory, not a file", in.FilePath), nil
		case existed:
			if err := ws.checkFresh(sid, loc.Abs(), in.FilePath, fi); err != nil {
				return kernel.ErrorResult("%v", err), nil
			}
			mode = fi.Mode().Perm()
		case !errors.Is(err, os.ErrNotExist):
			return kernel.ErrorResult("Cannot write %s: %v", in.FilePath, err), nil
		}
		if err := ws.snapshot(root, tc, loc); err != nil {
			return kernel.ToolResult{}, err
		}
		var old []byte
		if existed {
			old, _ = root.ReadFile(loc.Rel) // 只为算增删行数，读不到当新文件
		}
		if err := root.MkdirAll(filepath.Dir(loc.Rel), 0o755); err != nil {
			return kernel.ErrorResult("Cannot create the directory for %s: %v", in.FilePath, err), nil
		}
		if err := root.WriteFile(loc.Rel, []byte(in.Content), mode); err != nil {
			return kernel.ErrorResult("Cannot write %s: %v", in.FilePath, err), nil
		}
		ws.countChange(string(old), in.Content)
		if fi, err := root.Stat(loc.Rel); err == nil {
			ws.markRead(sid, loc.Abs(), fi)
		}
		verb := "Updated"
		if !existed {
			verb = "Created"
		}
		return kernel.TextResult(verb + " " + in.FilePath + " (" + plural(len(splitLines(in.Content)), "line") + ")."), nil
	})
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
