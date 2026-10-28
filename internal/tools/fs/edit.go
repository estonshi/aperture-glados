package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
)

type editIn struct {
	FilePath   string `json:"file_path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

// Edit 的说明、入参说明和报错文本都是给模型看的，改之前先跟用户讨论（dev-docs/reminders.md 第 1 条）。
func Edit(ws *Workspace) kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name: "Edit",
		Description: "Replaces exact text in a file. You must have read the file with Read in this conversation, and it must not have changed since. " +
			"old_string must match the file exactly, including whitespace and indentation; copy it from the Read output without the line-number prefix. " +
			"The edit fails if old_string is not found, or if it appears more than once and replace_all is not set; add surrounding lines to make it unique. " +
			"Use Write to create a new file.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {"type": "string", "description": "The path of the file to edit"},
    "old_string": {"type": "string", "description": "The exact text to replace"},
    "new_string": {"type": "string", "description": "The text to replace it with; must differ from old_string"},
    "replace_all": {"type": "boolean", "description": "Replace every occurrence of old_string (default false)"}
  },
  "required": ["file_path", "old_string", "new_string"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Serial,
		Timeout:     30 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in editIn) (kernel.ToolResult, error) {
		rel, err := ws.Resolve(in.FilePath)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		if in.OldString == "" {
			return kernel.ErrorResult("old_string is empty. Use Write to create a file or to replace its whole content."), nil
		}
		if in.OldString == in.NewString {
			return kernel.ErrorResult("old_string and new_string are the same, so there is nothing to change."), nil
		}
		root, err := ws.root()
		if err != nil {
			return kernel.ToolResult{}, err
		}
		defer root.Close()
		sid := sessionID(tc)
		fi, err := root.Stat(rel)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return kernel.ErrorResult("File does not exist: %s. Use Write to create it.", in.FilePath), nil
		case err != nil:
			return kernel.ErrorResult("Cannot open %s: %v", in.FilePath, err), nil
		case fi.IsDir():
			return kernel.ErrorResult("%s is a directory, not a file", in.FilePath), nil
		}
		if err := ws.checkFresh(sid, rel, in.FilePath, fi); err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		data, err := root.ReadFile(rel)
		if err != nil {
			return kernel.ErrorResult("Cannot read %s: %v", in.FilePath, err), nil
		}
		content := string(data)
		oldS, newS := in.OldString, in.NewString
		if strings.Contains(content, "\r\n") && !strings.Contains(oldS, "\r\n") {
			oldS, newS = toCRLF(oldS), toCRLF(newS) // 模型看到的 Read 输出没有 \r，按文件的换行写回去
		}

		n := strings.Count(content, oldS)
		switch {
		case n == 0:
			return kernel.ErrorResult("%s", notFoundHint(content, oldS, in.FilePath)), nil
		case n > 1 && !in.ReplaceAll:
			return kernel.ErrorResult("old_string appears %d times in %s (lines %s). Include more surrounding lines to make it unique, or set replace_all to true to replace every occurrence.",
				n, in.FilePath, lineList(content, oldS, 5)), nil
		}
		at := strings.Index(content, oldS)
		var updated string
		if in.ReplaceAll {
			updated = strings.ReplaceAll(content, oldS, newS)
		} else {
			updated = content[:at] + newS + content[at+len(oldS):]
		}

		if err := ws.snapshot(root, sid, messageUUID(tc), rel); err != nil {
			return kernel.ToolResult{}, err
		}
		if err := root.WriteFile(rel, []byte(updated), fi.Mode().Perm()); err != nil {
			return kernel.ErrorResult("Cannot write %s: %v", in.FilePath, err), nil
		}
		if fi, err := root.Stat(rel); err == nil {
			ws.markRead(sid, rel, fi)
		}
		first := strings.Count(updated[:at], "\n") + 1
		last := first + strings.Count(newS, "\n")
		return kernel.TextResult(fmt.Sprintf("Edited %s: replaced %s. The edited part now reads:\n%s",
			in.FilePath, plural(n, "occurrence"), excerpt(updated, first, last, 3))), nil
	})
}

var spaceRun = regexp.MustCompile(`[ \t]+`)

// notFoundHint 区分「只差空白」和「根本不在文件里」，让模型知道该重读还是该照抄缩进。
func notFoundHint(content, old, shown string) string {
	norm := func(s string) string { return spaceRun.ReplaceAllString(strings.ReplaceAll(s, "\r\n", "\n"), " ") }
	if strings.Contains(norm(content), norm(old)) {
		return fmt.Sprintf("old_string was not found in %s, but it matches if spaces and tabs are ignored. Copy the exact indentation from the Read output (the text after the tab that follows the line number).", shown)
	}
	return fmt.Sprintf("old_string was not found in %s. It must match the file exactly; Read the file again to see its current content.", shown)
}

func lineList(content, old string, max int) string {
	var lines []string
	for off := 0; len(lines) < max; {
		i := strings.Index(content[off:], old)
		if i < 0 {
			break
		}
		lines = append(lines, fmt.Sprint(strings.Count(content[:off+i], "\n")+1))
		off += i + len(old)
	}
	if strings.Count(content, old) > max {
		lines = append(lines, "…")
	}
	return strings.Join(lines, ", ")
}

// excerpt 给出 first..last 行和前后 ctx 行，格式和 Read 一样。
func excerpt(content string, first, last, ctx int) string {
	lines := strings.Split(content, "\n")
	from, to := max(first-ctx, 1), min(last+ctx, len(lines))
	var b strings.Builder
	for n := from; n <= to; n++ {
		fmt.Fprintf(&b, "%6d\t%s\n", n, strings.TrimSuffix(lines[n-1], "\r"))
	}
	return b.String()
}

func toCRLF(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
