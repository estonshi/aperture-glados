package config

import (
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadPrecedence(t *testing.T) {
	env := envOf(map[string]string{"GLADOS_MODEL": "env-model", "GLADOS_BASE_URL": "https://env.invalid", "GLADOS_API_KEY": "k"})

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

	cfg, err = Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", Model: "flag-model", BaseURL: "https://flag.invalid", Agent: "Explore", ResumeSessionID: "ses_1"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Name != "flag-model" || cfg.Model.BaseURL != "https://flag.invalid" {
		t.Errorf("flags should win: %+v", cfg.Model)
	}
	if cfg.Agent != "Explore" || cfg.ResumeSessionID != "ses_1" {
		t.Errorf("agent %q resume %q", cfg.Agent, cfg.ResumeSessionID)
	}

	cfg, err = Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg"}, envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	// 协议只是接口格式：地址和模型都没有默认值，要对话时缺哪个报哪个；只用来查 MCP 的不要求。
	if cfg.Model.Name != "" || cfg.Model.BaseURL != "" {
		t.Errorf("no defaults expected: %+v", cfg.Model)
	}
	if err := cfg.CheckModel(); err == nil || !strings.Contains(err.Error(), "GLADOS_BASE_URL") {
		t.Errorf("missing base URL: %v", err)
	}
	cfg.Model.BaseURL = "https://gw.invalid"
	if err := cfg.CheckModel(); err == nil || !strings.Contains(err.Error(), "GLADOS_MODEL") {
		t.Errorf("missing model: %v", err)
	}

	// 同一套 GLADOS_ 变量，协议由 --api 定；ANTHROPIC_* / OPENAI_* 不再读。
	cfg, err = Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", API: APIOpenAIChat}, env)
	if err != nil || cfg.Model.Name != "env-model" || cfg.Model.APIKey != "k" || cfg.Model.BaseURL != "https://env.invalid" {
		t.Errorf("openai.chat should read the same GLADOS_ vars: %+v %v", cfg.Model, err)
	}
	old := envOf(map[string]string{"ANTHROPIC_API_KEY": "a", "ANTHROPIC_BASE_URL": "https://a.invalid", "OPENAI_API_KEY": "o", "OPENAI_MODEL": "m"})
	if cfg, _ := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg"}, old); cfg.Model.APIKey != "" || cfg.Model.BaseURL != "" {
		t.Errorf("ANTHROPIC_* should be ignored: %+v", cfg.Model)
	}
	if cfg, _ := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", API: APIOpenAIChat}, old); cfg.Model.Name != "" || cfg.Model.APIKey != "" {
		t.Errorf("OPENAI_* should be ignored: %+v", cfg.Model)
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
		"GLADOS_MODEL_MINI": "c1-claude-haiku-5-5", "GLADOS_MODEL_GRAND": "claude-opus-5-5[1m]", "ANTHROPIC_DEFAULT_SONNET_MODEL": "ignored"}))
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
	if cfg, _ := Load(Flags{Workdir: "/tmp", ConfigDir: "/cfg", API: APIOpenAIChat, BaseURL: "https://gw.invalid"}, envOf(nil)); cfg.CheckModel() == nil {
		t.Error("want error when openai api has no model")
	}
}
