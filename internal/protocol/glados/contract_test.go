package glados

import (
	"maps"
	"os"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var schemas sync.Map // 文件名 → func() (*jsonschema.Schema, error)，每份只编译一次

// loadSchema 读 testdata 里 App 类型生成的 schema。
func loadSchema(t *testing.T, file string) *jsonschema.Schema {
	t.Helper()
	load, _ := schemas.LoadOrStore(file, sync.OnceValues(func() (*jsonschema.Schema, error) {
		f, err := os.Open("testdata/" + file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		doc, err := jsonschema.UnmarshalJSON(f)
		if err != nil {
			return nil, err
		}
		c := jsonschema.NewCompiler()
		if err := c.AddResource(file, doc); err != nil {
			return nil, err
		}
		return c.Compile(file)
	}))
	s, err := load.(func() (*jsonschema.Schema, error))()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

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
	if err := loadSchema(t, "agent-event.schema.json").Validate(ev); err != nil {
		t.Errorf("event %v does not match App's AgentEvent: %v", ev, err)
	}
}

// resultSchemas 是 App 直接当自己类型用的方法返回值；gladosExtra 是返回值里 App 类型没有的 glados 扩展字段，校验前去掉。
var (
	resultSchemas = map[string]string{"session/info": "session-info.schema.json", "session/rewind": "rewind-result.schema.json"}
	gladosExtra   = map[string][]string{"session/info": {"plugins", "agents", "agent"}}
)

// checkResult 用 App 类型生成的 schema 校验方法返回值，别的方法不管。
func checkResult(t *testing.T, method string, res map[string]any) {
	t.Helper()
	file, ok := resultSchemas[method]
	if !ok {
		return
	}
	v := maps.Clone(res)
	for _, k := range gladosExtra[method] {
		delete(v, k)
	}
	if err := loadSchema(t, file).Validate(v); err != nil {
		t.Errorf("%s returned %v, which does not match App's type: %v", method, res, err)
	}
}

func TestContractCatchesDrift(t *testing.T) {
	checkEvent(t, map[string]any{"type": "done", "stopReason": "end_turn"})
	for _, bad := range []map[string]any{
		{"type": "done", "stopReason": "finished"},
		{"type": "tool_call", "id": "c1", "name": "Read"},
		{"type": "no_such_event"},
	} {
		if err := loadSchema(t, "agent-event.schema.json").Validate(bad); err == nil {
			t.Errorf("%v passed the schema", bad)
		}
	}
	for file, bad := range map[string]map[string]any{
		"rewind-result.schema.json": {"ok": "yes"},
		"session-info.schema.json":  {"mcp": []any{map[string]any{"name": "x", "status": "up"}}},
	} {
		if err := loadSchema(t, file).Validate(bad); err == nil {
			t.Errorf("%s: %v passed the schema", file, bad)
		}
	}
}
