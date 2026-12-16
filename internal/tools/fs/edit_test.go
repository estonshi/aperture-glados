package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"

	"github.com/estonshi/aperture-glados/internal/imaging"
)

func call(t *testing.T, tool kernel.Tool, in string) (string, bool) {
	t.Helper()
	res, err := tool.Call(context.Background(), &kernel.ToolContext{}, json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	return (message.Message{Content: res.Content}).Text(), res.IsError
}

func newWS(t *testing.T) (*Workspace, string) {
	t.Helper()
	dir := t.TempDir()
	ws, err := NewWorkspace(dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return ws, dir
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWrite(t *testing.T) {
	ws, dir := newWS(t)
	if got, isErr := call(t, Write(ws), `{"file_path":"sub/dir/new.txt","content":"a\nb\n"}`); isErr || got != "Created sub/dir/new.txt (2 lines)." {
		t.Fatalf("create: %q %v", got, isErr)
	}
	if mustRead(t, filepath.Join(dir, "sub/dir/new.txt")) != "a\nb\n" {
		t.Fatal("content not written")
	}
	// 自己写的文件算读过，可以接着改
	if got, isErr := call(t, Write(ws), `{"file_path":"sub/dir/new.txt","content":"c"}`); isErr || got != "Updated sub/dir/new.txt (1 line)." {
		t.Fatalf("rewrite own file: %q %v", got, isErr)
	}

	mustWrite(t, filepath.Join(dir, "old.txt"), "x")
	if got, isErr := call(t, Write(ws), `{"file_path":"old.txt","content":"y"}`); !isErr || !strings.Contains(got, "has not been read yet") {
		t.Fatalf("overwrite unread: %q %v", got, isErr)
	}
	call(t, Read(ws, imaging.Policy{}), `{"file_path":"old.txt"}`)
	time.Sleep(10 * time.Millisecond)
	mustWrite(t, filepath.Join(dir, "old.txt"), "changed elsewhere")
	if got, isErr := call(t, Write(ws), `{"file_path":"old.txt","content":"y"}`); !isErr || !strings.Contains(got, "has changed since you last read it") {
		t.Fatalf("overwrite stale: %q %v", got, isErr)
	}
	call(t, Read(ws, imaging.Policy{}), `{"file_path":"old.txt"}`)
	if _, isErr := call(t, Write(ws), `{"file_path":"old.txt","content":"y"}`); isErr || mustRead(t, filepath.Join(dir, "old.txt")) != "y" {
		t.Fatal("overwrite after read failed")
	}
	elsewhere := filepath.Join(t.TempDir(), "escape.txt")
	if got, isErr := call(t, Write(ws), `{"file_path":"`+elsewhere+`","content":"y"}`); isErr || !strings.Contains(got, "Created") {
		t.Fatalf("write outside: %q %v", got, isErr)
	}
	if got := mustRead(t, elsewhere); got != "y" {
		t.Fatalf("outside file = %q, want y", got)
	}
}

func TestEdit(t *testing.T) {
	ws, dir := newWS(t)
	p := filepath.Join(dir, "f.go")
	mustWrite(t, p, "func a() {\n\treturn 1\n}\n\nfunc b() {\n\treturn 1\n}\n")

	if got, isErr := call(t, Edit(ws), `{"file_path":"f.go","old_string":"return 1","new_string":"return 2"}`); !isErr || !strings.Contains(got, "has not been read yet") {
		t.Fatalf("unread: %q", got)
	}
	call(t, Read(ws, imaging.Policy{}), `{"file_path":"f.go"}`)

	cases := []struct{ name, in, want string }{
		{"not unique", `{"file_path":"f.go","old_string":"return 1","new_string":"return 2"}`, "old_string appears 2 times in f.go (lines 2, 6). Include more surrounding lines"},
		{"not found", `{"file_path":"f.go","old_string":"return 3","new_string":"return 2"}`, "old_string was not found in f.go. It must match the file exactly"},
		{"whitespace only", `{"file_path":"f.go","old_string":"    return 1\n}\n\nfunc b","new_string":"x"}`, "matches if spaces and tabs are ignored"},
		{"same", `{"file_path":"f.go","old_string":"a","new_string":"a"}`, "nothing to change"},
		{"empty old", `{"file_path":"f.go","old_string":"","new_string":"a"}`, "Use Write"},
		{"missing file", `{"file_path":"nope.go","old_string":"a","new_string":"b"}`, "File does not exist"},
	}
	for _, c := range cases {
		if got, isErr := call(t, Edit(ws), c.in); !isErr || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want error containing %q", c.name, got, c.want)
		}
	}

	got, isErr := call(t, Edit(ws), `{"file_path":"f.go","old_string":"func b() {\n\treturn 1","new_string":"func b() {\n\treturn 2"}`)
	if isErr || !strings.Contains(got, "replaced 1 occurrence") || !strings.Contains(got, "     6\t\treturn 2\n") {
		t.Fatalf("unique edit: %q", got)
	}
	// 上一次 Edit 后文件状态已更新，不用重读就能接着改
	if got, isErr := call(t, Edit(ws), `{"file_path":"f.go","old_string":"return","new_string":"yield","replace_all":true}`); isErr || !strings.Contains(got, "replaced 2 occurrences") {
		t.Fatalf("replace_all: %q", got)
	}
	if mustRead(t, p) != "func a() {\n\tyield 1\n}\n\nfunc b() {\n\tyield 2\n}\n" {
		t.Fatalf("content: %q", mustRead(t, p))
	}
}

func TestEditCRLF(t *testing.T) {
	ws, dir := newWS(t)
	p := filepath.Join(dir, "w.txt")
	mustWrite(t, p, "one\r\ntwo\r\nthree\r\n")
	call(t, Read(ws, imaging.Policy{}), `{"file_path":"w.txt"}`)
	if got, isErr := call(t, Edit(ws), `{"file_path":"w.txt","old_string":"one\ntwo","new_string":"1\n2"}`); isErr {
		t.Fatalf("crlf edit: %q", got)
	}
	if mustRead(t, p) != "1\r\n2\r\nthree\r\n" {
		t.Fatalf("content: %q", mustRead(t, p))
	}
}

func TestReadImage(t *testing.T) {
	ws, dir := newWS(t)
	png := []byte("\x89PNG\r\n\x1a\nfake")
	mustWrite(t, filepath.Join(dir, "pic.PNG"), string(png))
	res, err := Read(ws, imaging.Policy{}).Call(context.Background(), &kernel.ToolContext{}, json.RawMessage(`{"file_path":"pic.PNG"}`))
	if err != nil || res.IsError || len(res.Content) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	img, ok := res.Content[0].(*message.ImageBlock)
	if !ok || img.MediaType != "image/png" || string(img.Data) != string(png) {
		t.Fatalf("got %#v", res.Content[0])
	}
}

// 走真内核：uuid 从输入 Metadata 进来，快照按它分组，Revert 能把 Write / Edit 都退回去。
func TestSnapshotRevert(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, dir := newWS(t)
	mustWrite(t, filepath.Join(dir, "keep.txt"), "v1\n")

	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolSteps("c1", "Read", `{"file_path":"keep.txt"}`), toolSteps("c2", "Edit", `{"file_path":"keep.txt","old_string":"v1","new_string":"v2"}`), textSteps("ok"),
		toolSteps("c3", "Edit", `{"file_path":"keep.txt","old_string":"v2","new_string":"v3"}`), toolSteps("c4", "Write", `{"file_path":"new/made.txt","content":"x\n"}`), textSteps("ok"))
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}),
		kernel.WithTool(Read(ws, imaging.Policy{})), kernel.WithTool(Write(ws)), kernel.WithTool(Edit(ws)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, uuid := range []string{"m1", "m2"} {
		for _, err := range sess.Run(ctx, kernel.Text("go"), kernel.WithMetadata(map[string]string{MessageUUIDKey: uuid})) {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if mustRead(t, filepath.Join(dir, "keep.txt")) != "v3\n" || mustRead(t, filepath.Join(dir, "new/made.txt")) != "x\n" {
		t.Fatal("script did not run the edits")
	}
	sid := sess.Info().SessionID

	rep, err := ws.Revert(sid, []string{"m2"}, true)
	if err != nil || len(rep.Files) != 2 || rep.Insertions != 1 || rep.Deletions != 2 {
		t.Fatalf("dry run m2: %+v %v", rep, err)
	}
	if mustRead(t, filepath.Join(dir, "keep.txt")) != "v3\n" {
		t.Fatal("dry run changed a file")
	}

	rep, err = ws.Revert(sid, []string{"m1", "m2"}, false)
	if err != nil || len(rep.Files) != 2 {
		t.Fatalf("revert m1+m2: %+v %v", rep, err)
	}
	if mustRead(t, filepath.Join(dir, "keep.txt")) != "v1\n" {
		t.Fatalf("keep.txt = %q, want v1", mustRead(t, filepath.Join(dir, "keep.txt")))
	}
	if _, err := os.Stat(filepath.Join(dir, "new/made.txt")); !os.IsNotExist(err) {
		t.Fatal("a file created after m1 should be removed")
	}
	if got, isErr := call(t, Edit(ws), `{"file_path":"keep.txt","old_string":"v1","new_string":"v9"}`); !isErr || !strings.Contains(got, "has not been read yet") {
		t.Fatalf("reverted file should need a fresh Read: %q", got)
	}
}

var scriptUsage = message.Usage{InputTokens: 100, OutputTokens: 10}

func scriptMessage(stop provider.StopReason, c message.Content) *message.Message {
	return &message.Message{Role: message.RoleAssistant, Origin: message.Origin{Kind: message.OriginModel}, Content: c,
		Producer: &message.Producer{API: string(provider.APIAnthropicMessages), Endpoint: "script.invalid", Model: "m"}, Usage: &scriptUsage, StopReason: string(stop)}
}

func textSteps(s string) []providertest.Step {
	b := &message.TextBlock{Text: s}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStart, Index: 0, BlockType: message.TypeText}},
		{Event: provider.StreamEvent{Kind: provider.SETextDelta, Index: 0, Channel: "text", Text: s}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStop, Index: 0, Block: b}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopEndTurn, message.Content{b}), Stop: &provider.Stop{Reason: provider.StopEndTurn, Raw: "end_turn"}, Usage: &scriptUsage}},
	}
}

func toolSteps(id, name, input string) []providertest.Step {
	b := &message.ToolCallBlock{ID: id, Name: name, Input: json.RawMessage(input)}
	return []providertest.Step{
		{Event: provider.StreamEvent{Kind: provider.SEStart, ResponseID: "r"}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStart, Index: 0, BlockType: message.TypeToolCall, ToolCallID: id, ToolName: name}},
		{Event: provider.StreamEvent{Kind: provider.SEToolArgsDelta, Index: 0, ToolCallID: id, Text: input}},
		{Event: provider.StreamEvent{Kind: provider.SEBlockStop, Index: 0, Block: b}},
		{Event: provider.StreamEvent{Kind: provider.SEEnd, Message: scriptMessage(provider.StopToolUse, message.Content{b}), Stop: &provider.Stop{Reason: provider.StopToolUse, Raw: "tool_use"}, Usage: &scriptUsage}},
	}
}

// --add-dir：额外目录里的文件用绝对路径读写，快照能退回，两边都不在的路径被拒。
func TestExtraDirs(t *testing.T) {
	main, extra := t.TempDir(), t.TempDir()
	ws, err := NewWorkspace(main, t.TempDir(), extra)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(extra, "lib", "a.txt")
	if got, isErr := call(t, Write(ws), `{"file_path":"`+p+`","content":"one\n"}`); isErr || !strings.Contains(got, "Created") {
		t.Fatalf("write in extra dir: %q", got)
	}
	if got, isErr := call(t, Read(ws, imaging.Policy{}), `{"file_path":"`+p+`"}`); isErr || got != "     1\tone\n" {
		t.Fatalf("read in extra dir: %q", got)
	}
	if got, isErr := call(t, Edit(ws), `{"file_path":"`+p+`","old_string":"one","new_string":"two"}`); isErr {
		t.Fatalf("edit in extra dir: %q", got)
	}
	if got, isErr := call(t, Read(ws, imaging.Policy{}), `{"file_path":"`+filepath.Join(t.TempDir(), "x")+`"}`); !isErr || !strings.Contains(got, "File does not exist") {
		t.Errorf("outside both: %q", got)
	}
	if got, isErr := call(t, Write(ws), `{"file_path":"rel.txt","content":"x"}`); isErr || mustRead(t, filepath.Join(main, "rel.txt")) != "x" {
		t.Errorf("relative paths still go to the working directory: %q", got)
	}

	// 快照里记绝对路径，回滚时重新解析到额外目录
	mustWrite(t, p, "before\n")
	loc, _ := ws.Resolve(p)
	root, _ := loc.Root()
	defer root.Close()
	dir := ws.groupDir("s", "m1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	idx := snapshotIndex{Files: []snapshotEntry{{Path: p, Existed: true, Blob: "0"}}}
	b, _ := json.Marshal(idx)
	mustWrite(t, filepath.Join(dir, "index.json"), string(b))
	mustWrite(t, filepath.Join(dir, "0"), "snap\n")
	rep, err := ws.Revert("s", []string{"m1"}, false)
	if err != nil || len(rep.Files) != 1 || rep.Files[0] != p || mustRead(t, p) != "snap\n" {
		t.Errorf("revert in extra dir: %+v %v %q", rep, err, mustRead(t, p))
	}
}
