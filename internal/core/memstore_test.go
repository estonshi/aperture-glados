package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/estonshi/aperture-potatos/ext/memory"
)

// 模型存一条项目记忆、一条全局记忆：分别落在仓库的 .glados/memory/ 和配置目录的 memory/，下一个会话开头就带着。
func TestLongTermMemory(t *testing.T) {
	cfg := testConfig(t)
	cfg.PermissionMode = "bypassPermissions"
	if err := os.MkdirAll(filepath.Join(cfg.Workdir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.RepoRoot = cfg.Workdir
	project, _ := json.Marshal(cfg.Workdir)
	reqs, outcome := runScript(t, cfg,
		toolCallSteps("m1", "memory_save", `{"content":"Indent with tabs in this repo.","user":"","project":`+string(project)+`}`),
		toolCallSteps("m2", "memory_save", `{"content":"Answer in Chinese.","user":"","project":""}`),
		toolCallSteps("m3", "memory_save", `{"content":"Wrong project.","user":"","project":"/elsewhere"}`),
		textSteps("saved"))
	if outcome != "completed" {
		t.Fatalf("outcome %s", outcome)
	}
	if res := toolResults(reqs[3]); !strings.HasPrefix(res["m1"], "success") || !strings.HasPrefix(res["m2"], "success") || strings.HasPrefix(res["m3"], "success") {
		t.Fatalf("results %v", res)
	}
	for dir, want := range map[string]string{filepath.Join(cfg.Workdir, ".glados", "memory"): "tabs", filepath.Join(cfg.ConfigDir, "memory"): "Chinese"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
		if len(files) != 1 {
			t.Fatalf("%s holds %v", dir, files)
		}
		if b, _ := os.ReadFile(files[0]); !strings.Contains(string(b), want) || !strings.HasPrefix(string(b), "---\ncreated: ") {
			t.Errorf("%s: %s", files[0], b)
		}
	}

	reqs, _ = runScript(t, cfg, textSteps("ok"))
	first, _ := json.Marshal(reqs[0].Messages)
	if !strings.Contains(string(first), "Indent with tabs") || !strings.Contains(string(first), "Answer in Chinese") {
		t.Errorf("the next session does not carry the memories: %s", first)
	}
}

// 改项目标签会把文件挪到另一边；删了就没了。
func TestMemStoreMoves(t *testing.T) {
	cfg := testConfig(t)
	m := newMemStore(cfg)
	ctx := t.Context()
	tag, empty, text := cfg.ProjectRoot(), "", "keep it short"
	done, err := m.Apply(ctx, memory.Scope{}, []memory.Change{{Op: "add", Content: &text, Project: &tag}})
	if err != nil {
		t.Fatal(err)
	}
	id := done[0].ID
	if _, err := m.Apply(ctx, memory.Scope{}, []memory.Change{{Op: "update", ID: id, Project: &empty}}); err != nil {
		t.Fatal(err)
	}
	items, _ := m.List(ctx, memory.Scope{})
	if len(items) != 1 || items[0].Project != "" || items[0].Content != text {
		t.Fatalf("after the move %+v", items)
	}
	if _, err := os.Stat(filepath.Join(cfg.ProjectRoot(), ".glados", "memory", id+".md")); !os.IsNotExist(err) {
		t.Error("the project copy must be gone")
	}
	if _, err := m.Apply(ctx, memory.Scope{}, []memory.Change{{Op: "delete", ID: id}}); err != nil {
		t.Fatal(err)
	}
	if items, _ := m.List(ctx, memory.Scope{}); len(items) != 0 {
		t.Errorf("left %+v", items)
	}
}
