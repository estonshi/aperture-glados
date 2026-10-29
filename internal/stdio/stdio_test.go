package stdio

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuffer 让测试读输出时不和后台 goroutine 的写撞上。
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestServe(t *testing.T) {
	in := strings.NewReader(`{oops}
{"id":1,"method":"x"}
{"jsonrpc":"2.0","method":"note"}
{"jsonrpc":"2.0","id":2,"method":"ok"}
{"jsonrpc":"2.0","id":3,"method":"missing"}
{"jsonrpc":"2.0","id":4,"method":"slow"}
{"jsonrpc":"2.0","id":5,"method":"unblock"}
`)
	out := &lockedBuffer{}
	c := NewConn(out)
	var calls []string
	release := make(chan struct{})
	h := func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		calls = append(calls, method)
		switch method {
		case "ok":
			return &Then{Result: map[string]int{"n": 1}, Fn: func() { _ = c.Notify("event", "after") }}, nil
		case "note":
			return nil, nil
		case "slow":
			return &Async{Fn: func() (any, error) { <-release; return "late", nil }}, nil
		case "unblock":
			close(release)
			return nil, nil
		}
		return nil, Errorf(CodeNoMethod, "no %s", method)
	}
	if err := Serve(context.Background(), in, c, h, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && !strings.Contains(out.String(), `"late"`); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	want := []string{
		`{"error":{"code":-32700,`,
		`{"error":{"code":-32600,"message":"not a JSON-RPC 2.0 request"},"id":1,"jsonrpc":"2.0"}`,
		`{"id":2,"jsonrpc":"2.0","result":{"n":1}}`,
		`{"jsonrpc":"2.0","method":"event","params":"after"}`, // Then 在回复之后
		`{"error":{"code":-32601,"message":"no missing"},"id":3,"jsonrpc":"2.0"}`,
		`{"id":5,"jsonrpc":"2.0","result":{}}`, // slow 还没回，后面的请求照常处理
		`{"id":4,"jsonrpc":"2.0","result":"late"}`,
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d lines:\n%s", len(lines), out.String())
	}
	for i, w := range want {
		if !strings.HasPrefix(lines[i], w) {
			t.Errorf("line %d = %s, want %s", i, lines[i], w)
		}
	}
	if strings.Join(calls, ",") != "note,ok,missing,slow,unblock" {
		t.Errorf("calls %v (the notification is handled but not answered)", calls)
	}
}
