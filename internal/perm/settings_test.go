package perm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
