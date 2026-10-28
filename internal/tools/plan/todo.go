// Package plan 是 TodoWrite / AskUserQuestion / ExitPlanMode；后两个的审批和模式切换在 M3 的 perm.Broker 里（dev-docs/05-tools.md §5.4、§5.5）。
package plan

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
)

// 本包工具的说明和入参说明都是系统提示词，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。

type todo struct {
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"activeForm"`
}

type todoIn struct {
	Todos []todo `json:"todos"`
}

// TodoWrite 把整张清单作为 pin 带在结果上：压缩后内核把最新一份放回上下文，不用每轮注入（dev-docs/05-tools.md §5.4）。
func TodoWrite() kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "TodoWrite",
		Description: "Records your task list for multi-step work. Send the whole list each time, keep one item in_progress while working, and mark items completed as soon as they are done.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "todos": {
      "type": "array",
      "description": "The full, updated list",
      "items": {
        "type": "object",
        "properties": {
          "content": {"type": "string", "description": "The task, in imperative form (Run the tests)"},
          "status": {"type": "string", "enum": ["pending", "in_progress", "completed"]},
          "activeForm": {"type": "string", "description": "The task in present continuous form (Running the tests)"}
        },
        "required": ["content", "status", "activeForm"],
        "additionalProperties": false
      }
    }
  },
  "required": ["todos"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Serial,
		Timeout:     5 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in todoIn) (kernel.ToolResult, error) {
		active := 0
		for i, t := range in.Todos {
			switch t.Status {
			case "pending", "completed":
			case "in_progress":
				active++
			default:
				return kernel.ErrorResult("todos[%d].status must be pending, in_progress or completed", i), nil
			}
			if strings.TrimSpace(t.Content) == "" {
				return kernel.ErrorResult("todos[%d].content is empty", i), nil
			}
		}
		if active > 1 {
			return kernel.ErrorResult("%d items are in_progress; keep exactly one in_progress at a time", active), nil
		}
		res := kernel.TextResult("Todo list updated.")
		res.Pin = &kernel.Pin{Key: "todos", Content: renderTodos(in.Todos)}
		return res, nil
	})
}

func renderTodos(todos []todo) string {
	if len(todos) == 0 {
		return "The todo list is empty."
	}
	var b strings.Builder
	b.WriteString("Current todo list:\n")
	for i, t := range todos {
		fmt.Fprintf(&b, "%d. [%s] %s\n", i+1, t.Status, t.Content)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
