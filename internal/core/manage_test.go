package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// glados plugin list / enable / disable：状态按装配时的判法，开关写进对应的 settings，没装的报错。
func TestPluginListAndSwitch(t *testing.T) {
	cfg := testConfig(t)
	root := filepath.Join(cfg.ConfigDir, "plugins", "cache", "demo")
	writeFiles(t, root, map[string]string{".claude-plugin/plugin.json": `{"name":"demo","version":"1.2.0"}`})
	installed, _ := json.Marshal(map[string]any{"version": 2, "plugins": map[string]any{"demo@mkt": []map[string]string{{"scope": "user", "installPath": root}}}})
	writeFiles(t, cfg.ConfigDir, map[string]string{"plugins/installed_plugins.json": string(installed)})
	state := func() string {
		list, w := ListPlugins(cfg)
		if len(list) != 1 || len(w) > 0 {
			t.Fatalf("list %+v %v", list, w)
		}
		p := list[0]
		if p.ID != "demo@mkt" || p.Version != "1.2.0" || p.Scope != "user" || p.Source != "installed" {
			t.Errorf("listing %+v", p)
		}
		return map[bool]string{true: "on", false: "off"}[p.Enabled]
	}
	if state() != "on" {
		t.Error("enabled by default")
	}
	path, err := SetPluginEnabled(cfg, "demo@mkt", "", false)
	if err != nil || path != filepath.Join(cfg.ConfigDir, "settings.json") {
		t.Fatalf("disable wrote %s %v", path, err)
	}
	if state() != "off" {
		t.Error("should be off after disable")
	}
	if path, err = SetPluginEnabled(cfg, "demo@mkt", "local", true); err != nil || path != cfg.LocalSettingsPath() {
		t.Fatalf("enable -s local wrote %s %v", path, err)
	}
	if state() != "on" {
		t.Error("local settings should win over user settings")
	}
	if _, err := SetPluginEnabled(cfg, "nope@x", "", true); err == nil {
		t.Error("an uninstalled plugin should be refused")
	}
}

// glados agents / skills create、list、remove：只动 glados 用户级、项目级的文件；说明里带 YAML 特殊写法也读得回来。
func TestAgentsAndSkillsManagement(t *testing.T) {
	cfg := testConfig(t)
	if _, err := CreateAgent(cfg, "project", "reviewer", "Review: find bugs # carefully", []string{"Read", "Grep"}, "grand", "Be strict."); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateAgent(cfg, "project", "reviewer", "again", nil, "", ""); err == nil {
		t.Error("an existing agent should not be overwritten")
	}
	if _, err := CreateAgent(cfg, "project", "no desc", "", nil, "", ""); err == nil {
		t.Error("bad name and empty description should be refused")
	}
	agents, w := ListAgents(cfg)
	if len(w) > 0 || agents[0].Name != "reviewer" || agents[0].Description != "Review: find bugs # carefully" || agents[0].Model != "grand" || agents[0].Source != "projectSettings" {
		t.Fatalf("agents %+v %v", agents, w)
	}
	if !strings.HasSuffix(agents[len(agents)-1].Source, "builtIn") {
		t.Errorf("built-ins come last: %+v", agents)
	}
	if _, err := RemoveExtension(cfg, "agents", "", "Explore"); err == nil {
		t.Error("a built-in agent cannot be removed")
	}
	if p, err := RemoveExtension(cfg, "agents", "", "reviewer"); err != nil || !strings.HasSuffix(p, filepath.Join(".glados", "agents", "reviewer.md")) {
		t.Fatalf("remove agent %s %v", p, err)
	}

	if _, err := CreateSkill(cfg, "user", "release-notes", "Write release notes.", "Body."); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateSkill(cfg, "project", "release-notes", "Project copy.", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateSkill(cfg, "user", "Bad_Name", "x", ""); err == nil {
		t.Error("a bad skill name should be refused")
	}
	skills, _ := ListSkills(context.Background(), cfg)
	if len(skills) != 1 || skills[0].Description != "Write release notes." {
		t.Errorf("user skills win over project skills of the same name: %+v", skills)
	}
	if _, err := RemoveExtension(cfg, "skills", "", "release-notes"); err == nil || !strings.Contains(err.Error(), "both") {
		t.Errorf("ambiguous remove: %v", err)
	}
	p, err := RemoveExtension(cfg, "skills", "user", "release-notes")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("skill dir still there: %v", err)
	}
}
