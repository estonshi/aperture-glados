package glados

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
)

// /skill 是带提示词的命令：命令跑完不能先发 done，要等它带出的那一轮结束；session/info 列出 skill。
func TestSkillCommand(t *testing.T) {
	model := &fakemodel.Model{Route: titleRoute, Replies: []fakemodel.Reply{{Text: "tidied up"}}}
	srv := httptest.NewServer(model)
	defer srv.Close()
	work, confDir := t.TempDir(), t.TempDir()
	skill := filepath.Join(work, ".glados", "skills", "tidy", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("---\ndescription: Tidy things up.\n---\nTidy $ARGUMENTS"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startHost(t, map[string]string{"ANTHROPIC_API_KEY": "test"})
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, map[string]any{"promptSuggestions": false})); e != nil {
		t.Fatal(e)
	}
	mark := len(h.events)
	h.turn("u1", "/tidy the desk")
	var text string
	for _, ev := range h.events[mark:] {
		if ev["type"] == "text_delta" {
			text += ev["text"].(string)
		}
	}
	if text != "tidied up" {
		t.Errorf("done came before the skill's turn finished; text so far %q, events %v", text, types(h.events[mark:]))
	}
	if req := model.LastRequest(); !strings.Contains(req, "Tidy the desk") {
		t.Errorf("the skill's prompt: %s", req)
	}
	res, e := h.call("session/info", map[string]any{})
	if e != nil {
		t.Fatal(e)
	}
	if list, _ := res["skills"].([]any); len(list) != 1 || list[0].(map[string]any)["name"] != "tidy" || list[0].(map[string]any)["source"] != "projectSettings" {
		t.Errorf("skills in info: %v", res["skills"])
	}
	h.call("session/close", map[string]any{})
	<-h.done
}
