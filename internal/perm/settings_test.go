package perm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadSettingsLayers(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	local := write("local.json", `{"permissions":{"allow":["Read"],"defaultMode":"bypassPermissions"},"env":{"A":"local"}}`)
	project := write("project.json", `{"permissions":{"allow":["Bash(make:*)"],"deny":["Bash(rm *)"],"additionalDirectories":["../shared"]},"hooks":{"Stop":[]},"env":{"A":"project","B":"project"}}`)
	user := write("user.json", `{"permissions":{"ask":["WebFetch"],"defaultMode":"acceptEdits","additionalDirectories":["~/notes"]},"env":{"B":"user"}}`)
	broken := write("broken.json", `{`)
	files := []SettingsFile{
		{Path: local, Anchor: "/repo", Project: true},
		{Path: project, Anchor: "/repo", Project: true, Gated: true},
		{Path: filepath.Join(dir, "missing.json")},
		{Path: broken},
		{Path: user, Anchor: dir},
	}
	l, w := LoadSettings(files, "/repo/sub", "/home/u")
	if len(w) != 2 {
		t.Errorf("want a warning for the broken file and the project bypass mode: %q", w)
	}
	var got []string
	for _, r := range l.Rules {
		got = append(got, string(r.Action)+" "+r.Rule+" @"+r.Dir)
	}
	if want := []string{"allow Read @/repo", "deny Bash(rm *) @/repo", "ask WebFetch @" + dir}; !slices.Equal(got, want) {
		t.Errorf("rules %q, want %q (an untrusted project's allow rules are dropped, its deny kept)", got, want)
	}
	if !slices.Equal(l.Dirs, []string{"/home/u/notes"}) || !slices.Equal(l.Untrusted, []string{project}) {
		t.Errorf("dirs %q untrusted %q", l.Dirs, l.Untrusted)
	}
	if l.Env["A"] != "local" || l.Env["B"] != "project" || l.DefaultMode != "acceptEdits" || len(l.Hooks) != 1 {
		t.Errorf("env %v mode %q hooks %d", l.Env, l.DefaultMode, len(l.Hooks))
	}

	files[1].Gated = false
	if l, _ := LoadSettings(files, "/repo/sub", "/home/u"); !slices.Equal(l.Dirs, []string{"/repo/shared", "/home/u/notes"}) || len(l.Rules) != 4 {
		t.Errorf("a trusted project: dirs %q rules %v", l.Dirs, l.Rules)
	}
}

// images 整条采用高优先级的层：maxSide 和 onExceed 不跨层拼；Claude Code 的配置里不认它。
func TestLoadSettingsImages(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	local := write("local.json", `{"images":{"maxSide":1000,"onExceed":"split"}}`)
	user := write("user.json", `{"images":{"maxSide":2000,"onExceed":"compress"}}`)
	if l, _ := LoadSettings([]SettingsFile{{Path: local}, {Path: user}}, dir, dir); l.Images.MaxSide != 1000 || l.Images.OnExceed != "split" {
		t.Errorf("got %+v, want the local layer's 1000/split", l.Images)
	}
	if l, _ := LoadSettings([]SettingsFile{{Path: write("empty.json", `{}`)}, {Path: user}}, dir, dir); l.Images.MaxSide != 2000 || l.Images.OnExceed != "compress" {
		t.Errorf("got %+v, want the user layer's 2000/compress", l.Images)
	}
	// Claude Code 的设置里就算有 images（形状还不一定一样）也不认，而且不能因此丢掉同一份文件里别的设置。
	cc := write("cc.json", `{"images":true,"permissions":{"deny":["Bash(rm *)"]}}`)
	l, warnings := LoadSettings([]SettingsFile{{Path: cc, Claude: true}}, dir, dir)
	if l.Images.Enabled() || len(warnings) != 0 || len(l.Rules) != 1 {
		t.Errorf("images %+v, warnings %q, rules %v", l.Images, warnings, l.Rules)
	}
	// 兼容模式下 glados 自己的设置仍然赢。
	if l, _ := LoadSettings([]SettingsFile{{Path: user}, {Path: cc, Claude: true}}, dir, dir); l.Images.MaxSide != 2000 {
		t.Errorf("got %+v, want glados's own 2000", l.Images)
	}
}

// glados 自己的 settings 里 images 写错：只忽略这一项并警告，同一份文件里的规则照常生效。
func TestLoadSettingsBadImages(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(p, []byte(`{"images":{"maxSide":"3k"},"permissions":{"deny":["Bash(rm *)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	l, warnings := LoadSettings([]SettingsFile{{Path: p}}, dir, dir)
	if l.Images.Enabled() || len(l.Rules) != 1 || len(warnings) != 1 || !strings.Contains(warnings[0], "images") {
		t.Errorf("images %+v, rules %v, warnings %q", l.Images, l.Rules, warnings)
	}
}

func TestAddAllow(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".glados", "settings.local.json")
	if err := AddAllow(path, []string{"Read", "Edit(./**)"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"hooks":{"Stop":[]},"permissions":{"allow":["Read"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddAllow(path, []string{"Read", "Edit(./**)"}); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks       any `json:"hooks"`
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	b, _ := os.ReadFile(path)
	if json.Unmarshal(b, &doc) != nil || doc.Hooks == nil || !slices.Equal(doc.Permissions.Allow, []string{"Read", "Edit(./**)"}) {
		t.Errorf("got %s", b)
	}

	if err := os.WriteFile(path, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddAllow(path, []string{"Read"}); err == nil {
		t.Error("an unreadable settings file must not be overwritten")
	}
}
