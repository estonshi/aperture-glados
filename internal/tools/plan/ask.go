package plan

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/estonshi/aperture-potatos/kernel"
)

type option struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type question struct {
	Question    string   `json:"question"`
	Header      string   `json:"header"`
	MultiSelect bool     `json:"multiSelect"`
	Options     []option `json:"options"`
}

// askIn 声明 answers：App 的回答经审批的 UpdatedInput 写进来，NewTool 严格解码，不声明会被拒（dev-docs/05-tools.md §5.5）。
type askIn struct {
	Questions []question        `json:"questions"`
	Answers   map[string]string `json:"answers,omitempty"`
}

// AskUserQuestion 在所有模式下都有一条 ask 规则（M3），调用一定经过 Asker；没人答时 answers 为空。
func AskUserQuestion() kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "AskUserQuestion",
		Description: "Asks the user 1-4 multiple-choice questions and waits for the answers. Use it when a decision is the user's to make; the user can also type their own answer.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "questions": {
      "type": "array",
      "minItems": 1,
      "maxItems": 4,
      "items": {
        "type": "object",
        "properties": {
          "question": {"type": "string", "description": "The full question"},
          "header": {"type": "string", "description": "A short label, at most 12 characters"},
          "multiSelect": {"type": "boolean", "description": "Allow choosing several options"},
          "options": {
            "type": "array",
            "minItems": 2,
            "maxItems": 4,
            "items": {
              "type": "object",
              "properties": {
                "label": {"type": "string", "description": "The choice, in a few words"},
                "description": {"type": "string", "description": "What choosing it means"}
              },
              "required": ["label", "description"],
              "additionalProperties": false
            }
          }
        },
        "required": ["question", "header", "multiSelect", "options"],
        "additionalProperties": false
      }
    },
    "answers": {"type": "object", "additionalProperties": {"type": "string"}, "description": "Filled in by the app with the user's answers; leave it out"}
  },
  "required": ["questions"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Serial,
		Timeout:     5 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in askIn) (kernel.ToolResult, error) {
		if n := len(in.Questions); n < 1 || n > 4 {
			return kernel.ErrorResult("Ask 1 to 4 questions; got %d.", n), nil
		}
		for i, q := range in.Questions {
			if n := len(q.Options); n < 2 || n > 4 {
				return kernel.ErrorResult("questions[%d] needs 2 to 4 options; got %d.", i, n), nil
			}
			if utf8.RuneCountInString(q.Header) > 12 {
				return kernel.ErrorResult("questions[%d].header is longer than 12 characters.", i), nil
			}
		}
		if len(in.Answers) == 0 {
			return kernel.ErrorResult("No one answered. Continue with your best judgment and say what you assumed."), nil
		}
		var b strings.Builder
		b.WriteString("The user answered:\n")
		for _, q := range in.Questions {
			a, ok := in.Answers[q.Question]
			if !ok {
				a = "(no answer)"
			}
			fmt.Fprintf(&b, "- %s → %s\n", q.Question, a)
		}
		return kernel.TextResult(strings.TrimSuffix(b.String(), "\n")), nil
	})
}
