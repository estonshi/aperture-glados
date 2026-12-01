package fs

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/imaging"
)

func runRead(t *testing.T, ws *Workspace, in string) (string, bool) {
	t.Helper()
	res, err := Read(ws, imaging.Policy{}).Call(context.Background(), &kernel.ToolContext{}, json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	return (message.Message{Content: res.Content}).Text(), res.IsError
}

func TestRead(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "one\ntwo\r\nthree\nfour")
	write("empty.txt", "")
	write("bin", "x\x00y")
	write("long.txt", strings.Repeat("x", maxLineChars+5)+"\n")
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(dir, "")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, in, want string
		isErr          bool
	}{
		{"whole file", `{"file_path":"a.txt"}`, "     1\tone\n     2\ttwo\n     3\tthree\n     4\tfour\n", false},
		{"absolute path", `{"file_path":"` + filepath.Join(dir, "a.txt") + `"}`, "     1\tone\n", false},
		{"offset and limit", `{"file_path":"a.txt","offset":2,"limit":2}`, "     2\ttwo\n     3\tthree\n(more lines follow; continue with offset 4)\n", false},
		{"last lines", `{"file_path":"a.txt","offset":3,"limit":5}`, "     3\tthree\n     4\tfour\n", false},
		{"past the end", `{"file_path":"a.txt","offset":9}`, "(the file has 4 lines; offset 9 is past the end)", false},
		{"empty", `{"file_path":"empty.txt"}`, "(the file is empty)", false},
		{"long line", `{"file_path":"long.txt"}`, "…\n", false},
		{"missing", `{"file_path":"nope.txt"}`, "File does not exist", true},
		{"directory", `{"file_path":"sub"}`, "is a directory", true},
		{"binary", `{"file_path":"bin"}`, "binary", true},
		{"dotdot", `{"file_path":"../x"}`, "outside the working directory", true},
		{"absolute outside", `{"file_path":"` + filepath.Join(outside, "secret") + `"}`, "outside the working directory", true},
		{"symlink out", `{"file_path":"link"}`, "Cannot open", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, isErr := runRead(t, ws, c.in)
			if isErr != c.isErr || !strings.Contains(got, c.want) {
				t.Errorf("got (%q, error=%v), want it to contain %q with error=%v", got, isErr, c.want, c.isErr)
			}
		})
	}
}

// 配了 images 的会话要把超过 5 MiB 的图读进来交给 imageHook 压缩，不能在这一层先拒；
// 没配的时候照旧按模型 API 的单张上限拒绝。
func TestReadLargeImage(t *testing.T) {
	ws, dir := newWS(t)
	mustWrite(t, filepath.Join(dir, "big.png"), string(bytes.Repeat([]byte{0xab}, 6<<20)))
	read := func(p imaging.Policy) kernel.ToolResult {
		t.Helper()
		res, err := Read(ws, p).Call(context.Background(), &kernel.ToolContext{}, json.RawMessage(`{"file_path":"big.png"}`))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := read(imaging.Policy{MaxSide: 3000}); res.IsError || len(res.Content) != 1 {
		t.Fatalf("with images: %+v", res)
	} else if _, ok := res.Content[0].(*message.ImageBlock); !ok {
		t.Fatalf("with images: got %#v, want the image block", res.Content[0])
	}
	if res := read(imaging.Policy{}); !res.IsError {
		t.Fatalf("without images a 6 MiB image is still refused: %+v", res)
	}
}
