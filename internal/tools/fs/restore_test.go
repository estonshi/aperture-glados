package fs

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/estonshi/aperture-potatos/message"
)

func TestRestoreReads(t *testing.T) {
	ws, dir := newWS(t)
	for _, f := range []string{"read.txt", "written.txt", "failed.txt", "denied.txt"} {
		mustWrite(t, filepath.Join(dir, f), "v1\n")
	}
	call := func(id, name, path string) *message.ToolCallBlock {
		in, _ := json.Marshal(map[string]string{"file_path": path})
		return &message.ToolCallBlock{ID: id, Name: name, Input: in}
	}
	result := func(id string, outcome message.Outcome) *message.ToolResultBlock {
		return &message.ToolResultBlock{CallID: id, Outcome: outcome, IsError: outcome != message.OutcomeSuccess}
	}
	history := []message.Message{
		{Role: message.RoleAssistant, Content: message.Content{call("1", "Read", "read.txt"), call("2", "Write", filepath.Join(dir, "written.txt")), call("3", "Edit", "failed.txt"), call("4", "Read", "denied.txt")}},
		{Role: message.RoleTool, Content: message.Content{result("1", message.OutcomeSuccess), result("2", message.OutcomeSuccess), result("3", message.OutcomeError), result("4", message.OutcomeDenied)}},
	}
	mustWrite(t, filepath.Join(dir, "read.txt"), "changed between the two sessions\n") // 照 Claude Code：恢复前改过也不用重读
	ws.RestoreReads("", history)

	for _, c := range []struct {
		file string
		ok   bool
	}{{"read.txt", true}, {"written.txt", true}, {"failed.txt", false}, {"denied.txt", false}} {
		got, isErr := call2(t, ws, c.file)
		if isErr == c.ok {
			t.Errorf("%s: %q", c.file, got)
		}
	}

	mustWrite(t, filepath.Join(dir, "written.txt"), "changed after the resume\n")
	if got, isErr := call2(t, ws, "written.txt"); !isErr || !strings.Contains(got, "changed since you last read it") {
		t.Errorf("a change after the resume should need a new read: %q", got)
	}
}

// call2 用 Write 改一个已有文件，看读过的状态认不认。
func call2(t *testing.T, ws *Workspace, file string) (string, bool) {
	t.Helper()
	in, _ := json.Marshal(map[string]string{"file_path": file, "content": "v2\n"})
	return call(t, Write(ws), string(in))
}
