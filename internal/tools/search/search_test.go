package search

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

	"github.com/estonshi/aperture-glados/internal/tools/fs"
)

func call(t *testing.T, tool kernel.Tool, in string) (string, bool) {
	t.Helper()
	res, err := tool.Call(context.Background(), &kernel.ToolContext{}, json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	return (message.Message{Content: res.Content}).Text(), res.IsError
}

// tree 建一个带 .gitignore、隐藏文件、版本库目录、二进制文件和外指符号链接的工作目录。
func tree(t *testing.T) *fs.Workspace {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		".gitignore":          "build/\n*.log\n",
		"main.go":             "package main\n\nfunc main() {\n\tprintln(\"Hello\")\n}\n",
		"pkg/util.go":         "package pkg\n\n// Hello is a greeting.\nfunc Hello() string {\n\treturn \"hello\"\n}\n",
		"pkg/util_test.go":    "package pkg\n",
		"web/app.ts":          "export const hello = 1;\n",
		"build/out.go":        "package build // hello\n",
		"debug.log":           "hello\n",
		".github/ci.yml":      "name: hello\n",
		".git/config":         "hello\n",
		"bin/tool":            "hello\x00\x01",
		"docs/notes.md":       "alpha\nbeta\ngamma\ndelta\nepsilon\n",
		"docs/deep/a/b/c.txt": "x\n",
	}
	base := time.Now().Add(-time.Hour)
	i := 0
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		i++
		_ = os.Chtimes(p, base, base.Add(time.Duration(i)*time.Second))
	}
	_ = os.Chtimes(filepath.Join(dir, "pkg/util.go"), base, base.Add(time.Minute)) // 最新
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.go"), []byte("package secret // hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.go"), filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}
	ws, err := fs.NewWorkspace(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestGlob(t *testing.T) {
	ws := tree(t)
	cases := []struct{ name, in, want string }{
		{"recursive, gitignore respected", `{"pattern":"**/*.go"}`, "pkg/util.go\n"},
		{"top level only", `{"pattern":"*.go"}`, "main.go"},
		{"braces", `{"pattern":"**/*.{ts,md}"}`, "web/app.ts"},
		{"under path", `{"pattern":"*.go","path":"pkg"}`, "pkg/util.go\npkg/util_test.go\n"},
		{"hidden dirs included", `{"pattern":".github/*"}`, ".github/ci.yml\n"},
		{"nothing", `{"pattern":"**/*.rs"}`, "No files found."},
	}
	for _, c := range cases {
		got, isErr := call(t, Glob(ws), c.in)
		if isErr || !strings.HasPrefix(got, c.want) && !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q", c.name, got)
		}
	}
	got, _ := call(t, Glob(ws), `{"pattern":"**/*.go"}`)
	if strings.Index(got, "pkg/util.go") > strings.Index(got, "main.go") || strings.Contains(got, "build/") || strings.Contains(got, ".git/") {
		t.Errorf("order or ignore wrong: %q", got)
	}
	got, _ = call(t, Glob(ws), `{"pattern":"**/config"}`)
	if got != "No files found." {
		t.Errorf(".git should be skipped: %q", got)
	}
	if got, isErr := call(t, Glob(ws), `{"pattern":"a[","path":"."}`); !isErr || !strings.Contains(got, "Invalid glob") {
		t.Errorf("invalid: %q", got)
	}
	if got, isErr := call(t, Glob(ws), `{"pattern":"*","path":"../"}`); !isErr || !strings.Contains(got, "outside the working directory") {
		t.Errorf("escape: %q", got)
	}
}

func TestGrep(t *testing.T) {
	ws := tree(t)
	cases := []struct {
		name, in, want string
		isErr          bool
	}{
		{"files mode default, newest first", `{"pattern":"hello"}`, "pkg/util.go\n", false},
		{"case-insensitive", `{"pattern":"hello","-i":true,"glob":"*.go"}`, "pkg/util.go\nmain.go\n", false},
		{"content with line numbers", `{"pattern":"Hello","output_mode":"content","type":"go"}`, "main.go:4:\tprintln(\"Hello\")\npkg/util.go:3:// Hello is a greeting.\npkg/util.go:4:func Hello() string {\n", false},
		{"no line numbers", `{"pattern":"^func Hello","output_mode":"content","-n":false}`, "pkg/util.go:func Hello() string {\n", false},
		{"context", `{"pattern":"gamma","output_mode":"content","-C":1,"path":"docs"}`, "docs/notes.md-2-beta\ndocs/notes.md:3:gamma\ndocs/notes.md-4-delta\n", false},
		{"context blocks", `{"pattern":"alpha|epsilon","output_mode":"content","-A":0,"-B":1,"path":"docs/notes.md"}`, "docs/notes.md:1:alpha\n--\ndocs/notes.md-4-delta\ndocs/notes.md:5:epsilon\n", false},
		{"count", `{"pattern":"a","output_mode":"count","path":"docs"}`, "docs/notes.md:4\n", false}, // epsilon 里没有 a
		{"multiline", `{"pattern":"beta.gamma","multiline":true,"output_mode":"content","path":"docs"}`, "docs/notes.md:2:beta\ndocs/notes.md:3:gamma\n", false},
		{"head_limit", `{"pattern":"hello","head_limit":1}`, "pkg/util.go\n(output cut at 1 lines", false},
		{"glob with slash", `{"pattern":"package","glob":"pkg/*_test.go"}`, "pkg/util_test.go\n", false},
		{"no match", `{"pattern":"zzz"}`, "No matches found.", false},
		{"bad regex", `{"pattern":"("}`, "Invalid regular expression", true},
		{"unknown type", `{"pattern":"x","type":"cobol"}`, "Unknown file type", true},
		{"missing path", `{"pattern":"x","path":"nope"}`, "path does not exist", true},
	}
	for _, c := range cases {
		got, isErr := call(t, Grep(ws), c.in)
		if isErr != c.isErr || !strings.HasPrefix(got, c.want) {
			t.Errorf("%s:\n got %q\nwant prefix %q (error=%v)", c.name, got, c.want, c.isErr)
		}
	}
	got, _ := call(t, Grep(ws), `{"pattern":"hello"}`)
	for _, want := range []string{".github/ci.yml", "web/app.ts"} {
		if !strings.Contains(got, want) {
			t.Errorf("files mode lacks %s: %q", want, got)
		}
	}
	for _, skipped := range []string{"build/", "debug.log", ".git/", "bin/tool"} {
		if strings.Contains(got, skipped) {
			t.Errorf("files mode should skip %s: %q", skipped, got)
		}
	}
	if got, _ := call(t, Grep(ws), `{"pattern":"secret"}`); strings.Contains(got, "link.go") {
		t.Errorf("symlink to outside was read: %q", got)
	}
}

func TestExtraDirSearch(t *testing.T) {
	main, extra := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(extra, "lib.go"), []byte("package lib // needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := fs.NewWorkspace(main, "", extra)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(extra, "lib.go")
	if got, _ := call(t, Glob(ws), `{"pattern":"*.go","path":"`+extra+`"}`); got != want+"\n" {
		t.Errorf("glob in extra dir: %q", got)
	}
	if got, _ := call(t, Grep(ws), `{"pattern":"needle","path":"`+extra+`","output_mode":"content","glob":"*.go"}`); got != want+":1:package lib // needle\n" {
		t.Errorf("grep in extra dir: %q", got)
	}
	if got, isErr := call(t, Glob(ws), `{"pattern":"*","path":"`+t.TempDir()+`"}`); !isErr || !strings.Contains(got, "outside") {
		t.Errorf("outside both: %q", got)
	}
}
