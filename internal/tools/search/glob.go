package search

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/tools/fs"
)

const globLimit = 100

type globIn struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
}

// Glob 的说明和入参说明是系统提示词的一部分，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。
func Glob(ws *fs.Workspace) kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "Glob",
		Description: "Finds files by glob pattern, such as **/*.go or src/**/*.{ts,tsx}. Returns paths newest first. Skips files ignored by .gitignore.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {"type": "string", "description": "Glob pattern, relative to path"},
    "path": {"type": "string", "description": "Directory to search (default: the working directory)"}
  },
  "required": ["pattern"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Parallel,
		Timeout:     60 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in globIn) (kernel.ToolResult, error) {
		if !doublestar.ValidatePattern(in.Pattern) {
			return kernel.ErrorResult("Invalid glob pattern: %s", in.Pattern), nil
		}
		dir, err := resolveDir(ws, in.Path)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		if fi, err := statDir(dir, in.Path); err != nil {
			return kernel.ErrorResult("%v", err), nil
		} else if !fi.IsDir() {
			return kernel.ErrorResult("%s is not a directory", in.Path), nil
		}
		root, err := dir.Root()
		if err != nil {
			return kernel.ToolResult{}, err
		}
		defer root.Close()

		type hit struct {
			rel string
			mod time.Time
		}
		var hits []hit
		err = walk(ctx, dir, func(abs string) bool {
			if ws.Hidden(abs) {
				return true
			}
			if ok, _ := doublestar.Match(in.Pattern, filepath.ToSlash(relTo(dir.Abs(), abs))); ok {
				h := hit{rel: ws.Display(abs)}
				if fi, err := root.Lstat(relTo(dir.Dir, abs)); err == nil {
					h.mod = fi.ModTime()
				}
				hits = append(hits, h)
			}
			return true
		})
		if err != nil {
			return kernel.ErrorResult("Search failed: %v", err), nil
		}
		if len(hits) == 0 {
			return kernel.TextResult("No files found."), nil
		}
		sort.Slice(hits, func(i, j int) bool {
			if !hits[i].mod.Equal(hits[j].mod) {
				return hits[i].mod.After(hits[j].mod)
			}
			return hits[i].rel < hits[j].rel
		})
		var b strings.Builder
		for i, h := range hits {
			if i == globLimit {
				fmt.Fprintf(&b, "(showing %d of %d files; use a narrower pattern or path)\n", globLimit, len(hits))
				break
			}
			b.WriteString(h.rel)
			b.WriteByte('\n')
		}
		return kernel.TextResult(b.String()), nil
	})
}
