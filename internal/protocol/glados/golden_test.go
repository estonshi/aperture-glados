package glados

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
)

var update = flag.Bool("update", false, "rewrite the golden event files under testdata/golden")

// 每次跑都会变的：会话、调用、审批的 id 按出现先后编号，耗时清零，重试的秒数不比。
var (
	goldenIDs   = map[string]bool{"sessionId": true, "id": true, "toolCallId": true, "requestId": true, "parent": true}
	goldenTimes = map[string]bool{"apiMs": true, "totalMs": true}
	retryWait   = regexp.MustCompile(`\d+ 秒后`)
)

// TestGolden 把几段典型会话发出的事件序列和 testdata/golden 里的快照比，协议被无意改动时先炸；改了是有意的就 go test -run TestGolden -update。
func TestGolden(t *testing.T) {
	for _, c := range []struct {
		name    string
		replies []fakemodel.Reply
		run     func(h *host)
	}{
		{"approve-edit-usage", []fakemodel.Reply{
			{Tool: "Read", In: `{"file_path":"a.txt"}`},
			{Tool: "Edit", In: `{"file_path":"a.txt","old_string":"hello","new_string":"world"}`},
			{Text: "Changed it."},
		}, func(h *host) {
			if _, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "change hello to world"}); e != nil {
				h.t.Fatal(e)
			}
			perm := h.waitEvent("permission_request")
			h.call("session/respondPermission", map[string]any{"requestId": perm["requestId"], "outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}})
			h.waitEvent("done")
			h.turn("u2", "/usage")
		}},
		{"retry-retract", []fakemodel.Reply{{Thinking: "let me see", Text: "half of it", Cut: true}, {Text: "the full answer"}}, func(h *host) {
			h.turn("u1", "go")
		}},
		{"side-question-tools", []fakemodel.Reply{{Text: "main answer"}, {Tool: "Read", In: `{"file_path":"a.txt"}`}, {Text: "side answer"}}, func(h *host) {
			h.turn("u1", "first question")
			h.call("session/sideQuestion", map[string]any{"question": "look", "live": "r1"})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			model := &fakemodel.Model{Route: titleRoute, Replies: c.replies}
			srv := httptest.NewServer(model)
			defer srv.Close()
			work, confDir := t.TempDir(), t.TempDir()
			writeTestFile(t, filepath.Join(work, "a.txt"), "hello\n")
			h := startHost(t, map[string]string{"ANTHROPIC_API_KEY": "test"})
			h.call("initialize", map[string]any{"protocolVersion": 1})
			if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
				t.Fatal(e)
			}
			c.run(h)
			h.call("session/close", map[string]any{})
			<-h.done
			got := goldenLines(t, h.log, map[string]string{work: "<work>", confDir: "<config>", srv.URL: "<model>"})
			file := filepath.Join("testdata", "golden", c.name+".jsonl")
			if *update {
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("events differ from %s (run with -update if the change is intended):\n%s", file, firstDiff(string(want), string(got)))
			}
		})
	}
}

// goldenLines 把事件一行一个写成 JSON，换掉每次都变的值；标题是另起的调用，到的先后不定，不比。
func goldenLines(t *testing.T, events []map[string]any, paths map[string]string) []byte {
	ids := map[string]string{}
	var norm func(key string, v any) any
	norm = func(key string, v any) any {
		switch x := v.(type) {
		case map[string]any:
			out := map[string]any{}
			for k, e := range x {
				out[k] = norm(k, e)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = norm(key, e)
			}
			return out
		case float64:
			if goldenTimes[key] {
				return 0
			}
		case string:
			if goldenIDs[key] {
				if ids[x] == "" {
					ids[x] = fmt.Sprintf("<id%d>", len(ids)+1)
				}
				return ids[x]
			}
			for p, r := range paths {
				x = strings.ReplaceAll(x, p, r)
			}
			return retryWait.ReplaceAllString(x, "N 秒后")
		}
		return v
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // 占位符里的 <> 照原样写，快照好读
	for _, ev := range events {
		if ev["type"] == "title" {
			continue
		}
		if err := enc.Encode(norm("", ev)); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < max(len(w), len(g)); i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return fmt.Sprintf("line %d\nwant: %s\ngot:  %s", i+1, wl, gl)
		}
	}
	return ""
}
