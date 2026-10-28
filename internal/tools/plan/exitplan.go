package plan

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
)

type exitPlanIn struct {
	Plan string `json:"plan"`
}

// ExitPlanMode 在 plan 模式下一律询问；handler 只在用户批准后才跑，切回原来的权限模式由 Broker 做（M3）。
func ExitPlanMode() kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "ExitPlanMode",
		Description: "In plan mode, shows your plan to the user for approval. Call it when the plan is ready; once approved, you can start making changes.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "plan": {"type": "string", "description": "The plan, in Markdown"}
  },
  "required": ["plan"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Serial,
		Timeout:     5 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in exitPlanIn) (kernel.ToolResult, error) {
		if strings.TrimSpace(in.Plan) == "" {
			return kernel.ErrorResult("plan is empty"), nil
		}
		return kernel.TextResult("The user approved the plan. You can start making changes."), nil
	})
}
