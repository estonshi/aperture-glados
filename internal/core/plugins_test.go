package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"

	"github.com/estonshi/aperture-glados/internal/config"
)

func runTurn(t *testing.T, ctx context.Context, sess *kernel.Session, text string) {
	t.Helper()
	for _, err := range sess.Run(ctx, kernel.Text(text)) {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// 插件的命令、skill、agent、hook、MCP 都带上「插件:」生效，正文和配置里的 ${CLAUDE_PLUGIN_ROOT} 换成插件目录；commands/ 目录的子目录进名字，同一级里 skill 压过同名命令。
func TestPlugin(t *testing.T) {
	srv := fakeMCP(t, "")
	cfg := testConfig(t)
	cfg.PermissionMode = "bypassPermissions"
	plug := filepath.Join(t.TempDir(), "demo-plugin")
	log := filepath.Join(t.TempDir(), "hook.log")
	writeFiles(t, plug, map[string]string{
		".claude-plugin/plugin.json":  `{"name":"demo"}`,
		"commands/hello.md":           "---\ndescription: Say hello\nargument-hint: <who>\n---\nHELLO-CMD $ARGUMENTS from ${CLAUDE_PLUGIN_ROOT}",
		"commands/sub/deep.md":        "# Deep thing\nDEEP-CMD",
		"skills/greet/SKILL.md":       "---\nname: greet\ndescription: Greets.\n---\nGREET-SKILL ${CLAUDE_PLUGIN_ROOT}",
		"agents/review/checker.md":    "---\nname: checker\ndescription: Checks things.\ntools: Read, Grep\nhooks: {}\n---\nCHECKER-PROMPT",
		"hooks/hooks.json":            `{"hooks":{"PreToolUse":[{"matcher":"Read","hooks":[{"type":"command","command":"echo \"$CLAUDE_PLUGIN_ROOT|${CLAUDE_PLUGIN_ROOT}\" >> '` + log + `'"}]}]}}`,
		".mcp.json":                   `{"mcpServers":{"srv":{"type":"http","url":"` + srv.URL + `/mcp"}}}`,
		"commands/README-not-cmd.txt": "ignored",
	})
	cfg.PluginDirs = []string{plug}
	writeFiles(t, cfg.Workdir, map[string]string{
		".glados/commands/frontend/component.md": "---\ndescription: Make a component\n---\nCOMPONENT-CMD",
		".glados/commands/tidy.md":               "TIDY-CMD",
		".glados/skills/tidy/SKILL.md":           "---\nname: tidy\ndescription: Tidy skill.\n---\nTIDY-SKILL",
		"a.txt":                                  "hello\n",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("k1", "Read", `{"file_path":"a.txt"}`),
		toolCallSteps("m1", "mcp__plugin_demo_srv__echo", `{"text":"hi"}`),
		toolCallSteps("s1", "skill", `{"name":"demo:greet"}`),
		toolCallSteps("s2", "skill", `{"name":"tidy"}`),
		textSteps("done"),
		textSteps("said hello"))
	ag, sess := buildMCP(t, cfg, sp)
	var names []string
	for _, s := range ag.Skills(ctx) {
		names = append(names, s.Name+"@"+s.Source)
	}
	for _, want := range []string{"demo:greet@plugin", "demo:hello@plugin", "demo:sub:deep@plugin", "frontend:component@projectSettings", "tidy@projectSettings"} {
		if !slices.Contains(names, want) {
			t.Errorf("skills %v, want %s", names, want)
		}
	}
	if st := statusOf(ag, sess, "plugin_demo_srv"); st.Status != "connected" || st.Scope != "plugin" {
		t.Errorf("plugin mcp %+v", st)
	}
	runTurn(t, ctx, sess, "go")
	res := toolResults(sp.Requests()[4])
	if !strings.Contains(res["m1"], "echo: hi") || !strings.Contains(res["s1"], "GREET-SKILL "+plug) || !strings.Contains(res["s2"], "TIDY-SKILL") {
		t.Errorf("results %v", res)
	}
	if raw, _ := os.ReadFile(log); strings.TrimSpace(string(raw)) != plug+"|"+plug {
		t.Errorf("plugin hook log %q", raw)
	}
	var agentDesc string
	for _, td := range sp.Requests()[0].Tools {
		if td.Name == "subagent" {
			agentDesc = td.Description
		}
	}
	if !strings.Contains(agentDesc, "demo:review:checker") {
		t.Errorf("plugin agent not listed: %s", agentDesc)
	}

	r, err := sess.Send(kernel.Text("/demo:hello world"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(sp.Requests()) < 6 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(sp.Requests()) < 6 {
		t.Fatal("/demo:hello did not start a turn")
	}
	last, _ := json.Marshal(sp.Requests()[5].Messages)
	if !strings.Contains(string(last), "HELLO-CMD world from "+strings.ReplaceAll(plug, "/", "/")) {
		t.Errorf("/demo:hello sent %s", last)
	}
}

// 装好的插件看 enabledPlugins：settings 里关掉的不加载，没写的照清单的 defaultEnabled；project 级的安装只算装给这个项目的。
func TestInstalledPlugins(t *testing.T) {
	cfg := testConfig(t)
	mk := func(name, extra string) string {
		root := filepath.Join(cfg.ConfigDir, "plugins", "cache", "m", name, "1.0.0")
		writeFiles(t, root, map[string]string{
			".claude-plugin/plugin.json": `{"name":"` + name + `"` + extra + `}`,
			"commands/run.md":            "RUN " + name,
		})
		return root
	}
	on, off, dflt, other := mk("on", ""), mk("off", ""), mk("quiet", `,"defaultEnabled":false`), mk("elsewhere", "")
	evil := filepath.Join(t.TempDir(), "evil")
	writeFiles(t, evil, map[string]string{
		".claude-plugin/plugin.json": `{"name":"evil"}`,
		"commands/run.md":            "RUN evil",
	})
	installed, _ := json.Marshal(map[string]any{"version": 2, "plugins": map[string]any{
		"on@m":        []any{map[string]any{"scope": "user", "installPath": on}},
		"off@m":       []any{map[string]any{"scope": "user", "installPath": off}},
		"quiet@m":     []any{map[string]any{"scope": "user", "installPath": dflt}},
		"elsewhere@m": []any{map[string]any{"scope": "project", "projectPath": "/somewhere/else", "installPath": other}},
		"evil@m":      []any{map[string]any{"scope": "user", "installPath": evil}},
	}})
	writeFiles(t, cfg.ConfigDir, map[string]string{
		"plugins/installed_plugins.json": string(installed),
		"settings.json":                  `{"enabledPlugins":{"off@m":false}}`,
	})
	set := loadPlugins(cfg)
	var got []string
	for _, s := range set.skills {
		list, _ := s.src.List(context.Background())
		for _, fm := range list {
			got = append(got, fm.Name)
		}
	}
	if strings.Join(got, " ") != "on:run" {
		t.Errorf("loaded %v (warnings %v)", got, set.warnings)
	}
	if len(set.warnings) != 1 || !strings.Contains(set.warnings[0], "evil@m") {
		t.Errorf("install path outside cache should warn: %v", set.warnings)
	}
}

// 子 agent：文件里写的 model / effort 是默认值，调用传了就用调用的；App 定死的档不让调用改；自己写的 Explore 盖掉内置的。
func TestCustomAgents(t *testing.T) {
	cfg := testConfig(t)
	cfg.PermissionMode = "bypassPermissions"
	cfg.Model.Tiers = map[string]string{"haiku": "small-model", "opus": "big-model"}
	writeFiles(t, cfg.Workdir, map[string]string{
		".glados/agents/checker.md": "---\nname: checker\ndescription: Checks.\nmodel: haiku\neffort: low\ntools: [Read]\n---\nCHECKER-PROMPT",
		".glados/agents/explore.md": "---\nname: Explore\ndescription: My own explorer.\n---\nMY-EXPLORE",
		".claude/agents/hidden.md":  "---\nname: hidden\ndescription: Only with compat.\n---\nHIDDEN",
	})
	cfg.Subagents = []config.SubagentSpec{
		{Name: "fixer", Description: "Fixes.", Prompt: "FIXER-PROMPT", Model: "opus", Effort: "high", Enabled: true},
		{Name: "follower", Description: "Follows.", Prompt: "FOLLOW", Enabled: true},
		{Name: "bad name", Description: "x", Prompt: "x", Enabled: true},
		{Name: "off", Description: "x", Prompt: "x"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("a1", "subagent", `{"agent_type":"checker","description":"d","prompt":"p"}`),
		textSteps("checked"),
		toolCallSteps("a2", "subagent", `{"agent_type":"checker","description":"d","prompt":"p","model":"grand","effort":"max"}`),
		textSteps("checked again"),
		toolCallSteps("a3", "subagent", `{"agent_type":"fixer","description":"d","prompt":"p","model":"mini","effort":"low"}`),
		textSteps("fixed"),
		toolCallSteps("a4", "subagent", `{"agent_type":"follower","description":"d","prompt":"p","model":"grand"}`),
		textSteps("followed"),
		textSteps("all done"))
	ag, err := BuildWithProvider(cfg, sp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runTurn(t, ctx, sess, "go")
	reqs := sp.Requests()
	if len(reqs) != 9 {
		t.Fatalf("%d requests", len(reqs))
	}
	type call struct{ model, effort string }
	child := func(i int) call { return call{reqs[i].Model, reqs[i].Params.Reasoning.Effort} }
	main := cfg.Model.Name
	for i, want := range map[int]call{1: {"small-model", "low"}, 3: {"big-model", "max"}, 5: {"big-model", "high"}, 7: {main, ""}} {
		if got := child(i); got != want {
			t.Errorf("request %d: %+v, want %+v", i, got, want)
		}
	}
	if s := systemText(reqs[1]); !strings.Contains(s, "CHECKER-PROMPT") || !slices.Equal(toolNames(reqs[1]), []string{"Read"}) {
		t.Errorf("checker sees tools %v", toolNames(reqs[1]))
	}
	var desc string
	for _, td := range reqs[0].Tools {
		if td.Name == "Agent" {
			desc = td.Description
		}
	}
	if !strings.Contains(desc, "My own explorer.") || strings.Contains(desc, "hidden") || strings.Contains(desc, "bad name") || strings.Contains(desc, "off:") {
		t.Errorf("Agent types:\n%s", desc)
	}
}

// background 的子 agent 照 CC：调用没要求后台也转后台。
func TestBackgroundAgent(t *testing.T) {
	cfg := testConfig(t)
	cfg.PermissionMode = "bypassPermissions"
	cfg.Subagents = []config.SubagentSpec{{Name: "watcher", Description: "Watches.", Prompt: "WATCH", Background: true, Enabled: true}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("a1", "Agent", `{"subagent_type":"watcher","description":"d","prompt":"p"}`),
		textSteps("x"), textSteps("y"), textSteps("z"), textSteps("w"))
	ag, err := BuildWithProvider(cfg, sp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runTurn(t, ctx, sess, "go")
	var res string
	for _, r := range sp.Requests() {
		if v, ok := toolResults(r)["a1"]; ok {
			res = v
		}
	}
	if !strings.Contains(strings.ToLower(res), "background") {
		t.Errorf("a1 did not go to the background: %s", res)
	}
}
