package config

import (
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadPrecedence(t *testing.T) {
	env := envOf(map[string]string{"ANTHROPIC_MODEL": "env-model", "ANTHROPIC_BASE_URL": "https://env.invalid", "ANTHROPIC_API_KEY": "k"})

	cfg, err := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Name != "env-model" || cfg.Model.BaseURL != "https://env.invalid" || cfg.Model.APIKey != "k" || cfg.Model.API != APIAnthropic {
		t.Errorf("env not applied: %+v", cfg.Model)
	}
	if cfg.SessionsDir() != "/cfg/store" {
		t.Errorf("SessionsDir = %s", cfg.SessionsDir())
	}

	cfg, err = Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", Model: "flag-model", BaseURL: "https://flag.invalid"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Name != "flag-model" || cfg.Model.BaseURL != "https://flag.invalid" {
		t.Errorf("flags should win: %+v", cfg.Model)
	}

	cfg, err = Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg"}, envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Name != DefaultModel {
		t.Errorf("default model = %s", cfg.Model.Name)
	}
}

func TestLoadOneMillionSuffix(t *testing.T) {
	cfg, err := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", Model: "claude-opus-5-5[1m]"}, envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Name != "claude-opus-5-5" || cfg.Model.ContextWindow != 1_000_000 {
		t.Errorf("got %+v", cfg.Model)
	}
}

func TestLoadTiers(t *testing.T) {
	cfg, err := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg"}, envOf(map[string]string{
		"ANTHROPIC_DEFAULT_HAIKU_MODEL": "c1-claude-haiku-5-5", "ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5-5[1m]"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Model.Tiers) != 2 || cfg.Model.Tiers["haiku"] != "c1-claude-haiku-5-5" || cfg.Model.Tiers["opus"] != "claude-opus-5-5" {
		t.Errorf("tiers = %v", cfg.Model.Tiers)
	}
}

func TestPolicyPaths(t *testing.T) {
	got := PolicyPaths("darwin", "/Users/u", true)
	want := []string{
		"/Library/Managed Preferences/com.aperture.glados.plist",
		"/Library/Application Support/GLaDOS/managed-settings.json",
		"/Library/Managed Preferences/com.anthropic.claudecode.plist",
		"/Library/Application Support/ClaudeCode/managed-settings.json",
		"/Users/u/.claude/remote-settings.json",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("darwin: %q", got)
	}
	if got := PolicyPaths("linux", "/home/u", true); got[0] != "/etc/glados/managed-settings.json" || got[1] != "/etc/claude-code/managed-settings.json" {
		t.Errorf("linux: %q", got)
	}
	if got := PolicyPaths("darwin", "/Users/u", false); strings.Join(got, "|") != strings.Join(want[:2], "|") {
		t.Errorf("without claude code: %q", got)
	}
}

func TestSplitRules(t *testing.T) {
	got := SplitRules(`Bash(npm test:*), Read  Edit(src/**),Bash(echo \(a b\))`)
	want := []string{"Bash(npm test:*)", "Read", "Edit(src/**)", `Bash(echo \(a b\))`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
	if SplitRules("  ") != nil {
		t.Error("empty list")
	}
}

func TestLoadUnknownAPI(t *testing.T) {
	if _, err := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", API: "nope"}, envOf(nil)); err == nil {
		t.Error("want error for unknown api")
	}
	if _, err := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", API: APIOpenAIChat}, envOf(nil)); err == nil {
		t.Error("want error when openai api has no model")
	}
}
