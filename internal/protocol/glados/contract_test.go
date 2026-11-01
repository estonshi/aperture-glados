package glados

import (
	"os"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var (
	schemaOnce sync.Once
	schema     *jsonschema.Schema
	schemaErr  error
)

// gladosOnly 是 App 的 AgentEvent 里没有的事件，provider 不认识就忽略（dev-docs/08-protocol.md §8.3）。
var gladosOnly = map[string]bool{"anomaly": true, "notice": true}

// checkEvent 用 App 类型生成的 schema 校验一个事件；App 改了类型，这里先炸（testdata/gen-schema.sh 重新生成）。
func checkEvent(t *testing.T, ev map[string]any) {
	t.Helper()
	if ev["type"] == "side_event" {
		ev, _ = ev["event"].(map[string]any) // 外面那层是 glados 扩展，里面的工具卡要合 App 的类型
	}
	if gladosOnly[ev["type"].(string)] {
		return
	}
	schemaOnce.Do(func() {
		f, err := os.Open("testdata/agent-event.schema.json")
		if err != nil {
			schemaErr = err
			return
		}
		defer f.Close()
		doc, err := jsonschema.UnmarshalJSON(f)
		if err != nil {
			schemaErr = err
			return
		}
		c := jsonschema.NewCompiler()
		if schemaErr = c.AddResource("agent-event.schema.json", doc); schemaErr == nil {
			schema, schemaErr = c.Compile("agent-event.schema.json")
		}
	})
	if schemaErr != nil {
		t.Fatal(schemaErr)
	}
	if err := schema.Validate(ev); err != nil {
		t.Errorf("event %v does not match App's AgentEvent: %v", ev, err)
	}
}

func TestContractCatchesDrift(t *testing.T) {
	checkEvent(t, map[string]any{"type": "done", "stopReason": "end_turn"})
	for _, bad := range []map[string]any{
		{"type": "done", "stopReason": "finished"},
		{"type": "tool_call", "id": "c1", "name": "Read"},
		{"type": "no_such_event"},
	} {
		if err := schema.Validate(bad); err == nil {
			t.Errorf("%v passed the schema", bad)
		}
	}
}
