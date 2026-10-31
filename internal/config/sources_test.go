package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// fakeHome 搭一个 home：里面有仓库 repo 和它的子目录 repo/sub，cwd 在子目录。
func fakeHome(t *testing.T, compat bool) (*Config, string) {
	t.Helper()
	home := t.TempDir()
	sub := filepath.Join(home, "repo", "sub")
	if err := os.MkdirAll(filepath.Join(home, "repo", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	cfg, err := Load(Flags{Workdir: sub, ConfigDir: filepath.Join(home, "cfg"), ClaudeCodePolicy: compat}, envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	return cfg, home
}

func TestSources(t *testing.T) {
	cfg, home := fakeHome(t, true)
	repo, sub := filepath.Join(home, "repo"), filepath.Join(home, "repo", "sub")
	if cfg.RepoRoot != repo || cfg.ProjectRoot() != repo || !slices.Equal(cfg.ProjectDirs(), []string{sub, repo}) {
		t.Fatalf("repo %q dirs %q", cfg.RepoRoot, cfg.ProjectDirs())
	}
	var got []string
	for _, f := range cfg.SettingsFiles() {
		got = append(got, f.Scope+" "+f.Path)
	}
	want := []string{
		"local " + repo + "/.glados/settings.local.json", "local " + sub + "/.glados/settings.local.json",
		"project " + sub + "/.glados/settings.json", "user " + home + "/cfg/settings.json",
		"local " + repo + "/.claude/settings.local.json", "local " + sub + "/.claude/settings.local.json",
		"project " + sub + "/.claude/settings.json", "user " + home + "/.claude/settings.json",
	}
	if !slices.Equal(got, want) {
		t.Errorf("settings files\n got %q\nwant %q", got, want)
	}
	if cfg.LocalSettingsPath() != repo+"/.glados/settings.local.json" {
		t.Errorf("local settings at %s", cfg.LocalSettingsPath())
	}
	var dirs []string
	for _, d := range cfg.SkillDirs() {
		dirs = append(dirs, d.Path)
	}
	if !slices.Equal(dirs[1:], []string{
		home + "/cfg/skills", home + "/cfg/commands", sub + "/.glados/skills", repo + "/.glados/skills", sub + "/.glados/commands", repo + "/.glados/commands",
		home + "/.claude/skills", home + "/.claude/commands", sub + "/.claude/skills", repo + "/.claude/skills", sub + "/.claude/commands", repo + "/.claude/commands"}) {
		t.Errorf("skill dirs %q", dirs)
	}
	dirs = nil
	for _, d := range cfg.AgentDirs() {
		dirs = append(dirs, d.Path)
	}
	if !slices.Equal(dirs, []string{sub + "/.glados/agents", repo + "/.glados/agents", home + "/cfg/agents", sub + "/.claude/agents", repo + "/.claude/agents", home + "/.claude/agents"}) {
		t.Errorf("agent dirs %q", dirs)
	}

	cfg, _ = fakeHome(t, false)
	if len(cfg.SettingsFiles()) != 4 || len(cfg.SkillDirs()) != 6 || cfg.ManagedClaudeMD() != "" {
		t.Errorf("without compat only glados's own: %v %v", cfg.SettingsFiles(), cfg.SkillDirs())
	}
}

func TestTrust(t *testing.T) {
	cfg, home := fakeHome(t, true)
	if cfg.Trusted || cfg.Covered() {
		t.Fatal("a new repo is not trusted")
	}
	if err := cfg.Trust(); err != nil {
		t.Fatal(err)
	}
	again, _ := Load(Flags{Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir}, envOf(nil))
	if !again.Trusted {
		t.Error("trust must be kept per repository root")
	}

	// CC 记的信任在兼容时也算；不在仓库里时父目录的信任盖住子目录，但不算项目自己信任过。
	plain := filepath.Join(home, "plain", "deep")
	if err := os.MkdirAll(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"projects":{"`+filepath.Join(home, "plain")+`":{"hasTrustDialogAccepted":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, compat := range []bool{false, true} {
		c, err := Load(Flags{Workdir: plain, ConfigDir: cfg.ConfigDir, ClaudeCodePolicy: compat}, envOf(nil))
		if err != nil {
			t.Fatal(err)
		}
		if c.Trusted || c.Covered() != compat {
			t.Errorf("compat=%v: trusted %v covered %v", compat, c.Trusted, c.Covered())
		}
	}

	// cwd 是 home 时只在本次有效。
	h, err := Load(Flags{Workdir: home, ConfigDir: cfg.ConfigDir}, envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Trust(); err != nil || !h.Trusted {
		t.Fatal(err)
	}
	if h2, _ := Load(Flags{Workdir: home, ConfigDir: cfg.ConfigDir}, envOf(nil)); h2.Trusted {
		t.Error("trusting home must not be saved")
	}
}
