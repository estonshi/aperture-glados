package fs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/imaging"
)

const (
	defaultReadLimit = 2000
	maxLineChars     = 2000
)

type readIn struct {
	FilePath string `json:"file_path"`
	Offset   int    `json:"offset,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

// Read 的说明和入参说明是系统提示词的一部分，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。
// images 只在预检里用：配了 images 的会话要把大图读进来交给 PostToolUse 的 imageHook，不能在这里先按 5 MiB 拒掉。
func Read(ws *Workspace, images imaging.Policy) kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name: "Read",
		Description: "Reads a file inside the working directory. Returns up to 2000 numbered lines (cat -n format); use offset and limit for long files. " +
			"PNG, JPEG, GIF and WebP files are returned as images.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {"type": "string", "description": "The path of the file to read"},
    "offset": {"type": "integer", "description": "The line number to start reading from, starting at 1"},
    "limit": {"type": "integer", "description": "The number of lines to read"}
  },
  "required": ["file_path"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Parallel,
		Timeout:     30 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in readIn) (kernel.ToolResult, error) {
		loc, err := ws.ResolveFile(in.FilePath)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		root, err := loc.Root()
		if err != nil {
			return kernel.ToolResult{}, err
		}
		defer root.Close()
		f, err := root.Open(loc.Rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return kernel.ErrorResult("File does not exist: %s", in.FilePath), nil
			}
			return kernel.ErrorResult("Cannot open %s: %v", in.FilePath, err), nil
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return kernel.ErrorResult("Cannot open %s: %v", in.FilePath, err), nil
		}
		if fi.IsDir() {
			return kernel.ErrorResult("%s is a directory, not a file", in.FilePath), nil
		}
		if mt, ok := imageTypes[strings.ToLower(filepath.Ext(loc.Rel))]; ok {
			return readImage(f, fi, mt, in.FilePath, images), nil
		}
		text, err := numberedLines(f, in.Offset, in.Limit)
		if err != nil {
			return kernel.ErrorResult("Cannot read %s: %v", in.FilePath, err), nil
		}
		ws.markRead(sessionID(tc), loc.Abs(), fi)
		return kernel.TextResult(text), nil
	})
}

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

const (
	// maxImageBytes 是 Anthropic API 单张图片的上限，超了整个请求会被拒；没配 images.maxSide 时按它先挡。
	maxImageBytes = 5 << 20
	// maxImageRead 是配了 images 之后能读进来的文件上限，再大光解码就把内存吃光了。
	maxImageRead = 64 << 20
)

func readImage(f *os.File, fi os.FileInfo, mediaType, shown string, images imaging.Policy) kernel.ToolResult {
	if !images.Enabled() && fi.Size() > maxImageBytes {
		return kernel.ErrorResult("%s is %d bytes; images larger than %d bytes cannot be read", shown, fi.Size(), maxImageBytes)
	}
	if fi.Size() > maxImageRead {
		return kernel.ErrorResult("%s is %d bytes; too large to read as an image", shown, fi.Size())
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return kernel.ErrorResult("Cannot read %s: %v", shown, err)
	}
	return kernel.ToolResult{Content: message.Content{&message.ImageBlock{MediaType: mediaType, Data: data}}}
}

func numberedLines(r io.Reader, offset, limit int) (string, error) {
	offset, limit = max(offset, 1), orDefault(limit, defaultReadLimit)
	br := bufio.NewReaderSize(r, 64<<10)
	head, _ := br.Peek(8 << 10)
	if bytes.IndexByte(head, 0) >= 0 {
		return "", errors.New("it looks like a binary file")
	}
	var out strings.Builder
	n := 0
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			n++
			if n >= offset && n < offset+limit {
				line = strings.TrimRight(line, "\r\n")
				if r := []rune(line); len(r) > maxLineChars {
					line = string(r[:maxLineChars]) + "…"
				}
				fmt.Fprintf(&out, "%6d\t%s\n", n, line)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if n >= offset+limit-1 && out.Len() > 0 {
			if _, err := br.Peek(1); err == nil {
				fmt.Fprintf(&out, "(more lines follow; continue with offset %d)\n", n+1)
			}
			break
		}
	}
	switch {
	case n == 0:
		return "(the file is empty)", nil
	case out.Len() == 0:
		return fmt.Sprintf("(the file has %d lines; offset %d is past the end)", n, offset), nil
	}
	return out.String(), nil
}

// orDefault 把 0 和负数当成没给。
func orDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
