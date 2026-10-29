// Package stdio 是 JSON-RPC 2.0 over NDJSON 的传输：stdin 一行一个请求，stdout 只写协议帧（dev-docs/08-protocol.md §8.1）。
package stdio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// JSON-RPC 标准错误码，和协议 B 自己的错误码（dev-docs/08-protocol.md §8.3）。
const (
	CodeParse          = -32700
	CodeInvalidRequest = -32600
	CodeNoMethod       = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
	CodePolicy         = -32001
	CodeUnsupported    = -32002
	CodeNotOpen        = -32003
)

// Error 是带错误码的错误，Handler 返回它时原样回给宿主，其他错误一律算 CodeInternal。
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

func Errorf(code int, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Conn 是写 stdout 的唯一出口，加锁写整行，几个 goroutine 同时写也不会交错成半行 JSON。
type Conn struct {
	mu  sync.Mutex
	out io.Writer
}

func NewConn(out io.Writer) *Conn { return &Conn{out: out} }

// Notify 发一个通知；写失败说明宿主已经不读了，调用方没什么可补救的，只返回错误。
func (c *Conn) Notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *Conn) write(v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.out.Write(buf.Bytes())
	return err
}

// Handler 处理一个请求；返回的 result 编码成 JSON 回给宿主。
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// Then 包着一个 result：回完宿主之后再跑 Fn，用来保证「先回结果、后发事件」的顺序。
type Then struct {
	Result any
	Fn     func()
}

// Async 是要跑很久的请求（旁路提问）：在另一个 goroutine 里跑 Fn，跑完再回，后面的请求照常处理。
type Async struct {
	Fn func() (any, error)
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// Serve 按顺序处理请求，直到 stdin 结束、ctx 取消或 done 关闭；没有 id 的通知照样处理但不回。
func Serve(ctx context.Context, in io.Reader, c *Conn, h Handler, done <-chan struct{}) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 64<<20) // 带图片的 send 一行可能有几 MB
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			c.reply(nil, nil, Errorf(CodeParse, "parse error: %v", err))
			continue
		}
		if req.JSONRPC != "2.0" || req.Method == "" {
			c.reply(req.ID, nil, Errorf(CodeInvalidRequest, "not a JSON-RPC 2.0 request"))
			continue
		}
		res, err := h(ctx, req.Method, req.Params)
		if async, ok := res.(*Async); ok {
			id := req.ID
			go func() {
				res, err := async.Fn()
				if id != nil {
					c.reply(id, res, err)
				}
			}()
			continue
		}
		then, _ := res.(*Then)
		if then != nil {
			res = then.Result
		}
		if req.ID != nil {
			c.reply(req.ID, res, err)
		}
		if then != nil && then.Fn != nil {
			then.Fn()
		}
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}
	return sc.Err()
}

func (c *Conn) reply(id json.RawMessage, res any, err error) {
	if id == nil {
		id = json.RawMessage("null")
	}
	if err != nil {
		var e *Error
		if !errors.As(err, &e) {
			e = &Error{Code: CodeInternal, Message: err.Error()}
		}
		_ = c.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
		return
	}
	if res == nil {
		res = struct{}{}
	}
	_ = c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
}
