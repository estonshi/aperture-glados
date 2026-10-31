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

// session/info 列出 pluginPaths 给的插件，子 agent 按生效的定义列：App 设置里的、项目里的、插件的、没被盖掉的内置的。
func TestPluginsAndAgentsInInfo(t *testing.T) {
	work, confDir, plug := t.TempDir(), t.TempDir(), t.TempDir()
	for path, body := range map[string]string{
		filepath.Join(plug, ".claude-plugin", "plugin.json"): `{"name":"demo"}`,
		filepath.Join(plug, "agents", "checker.md"):          "---\nname: checker\ndescription: Checks.\n---\nCHECK",
		filepath.Join(work, ".glados", "agents", "Plan.md"):  "---\nname: Plan\ndescription: My planner.\n---\nPLAN",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := startHost(t, map[string]string{"ANTHROPIC_API_KEY": "test"})
	if _, e := h.call("session/open", testOpen(work, confDir, "http://127.0.0.1:1", map[string]any{"promptSuggestions": false, "pluginPaths": []string{plug},
		"subagents": []any{map[string]any{"name": "fixer", "description": "Fixes.", "prompt": "FIX", "enabled": true}}})); e != nil {
		t.Fatal(e)
	}
	res, e := h.call("session/info", map[string]any{})
	if e != nil {
		t.Fatal(e)
	}
	if list, _ := res["plugins"].([]any); len(list) != 1 || list[0].(map[string]any)["name"] != "demo" || list[0].(map[string]any)["path"] != plug {
		t.Errorf("plugins in info: %v", res["plugins"])
	}
	var agents []string
	for _, a := range res["agents"].([]any) {
		m := a.(map[string]any)
		agents = append(agents, m["name"].(string)+"@"+m["source"].(string))
	}
	if got := strings.Join(agents, " "); got != "fixer@host Plan@projectSettings demo:checker@plugin general-purpose@builtIn Explore@builtIn" {
		t.Errorf("agents in info: %s", got)
	}
	h.call("session/close", map[string]any{})
	<-h.done
}
