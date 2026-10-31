package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"

	"github.com/estonshi/aperture-glados/internal/config"
)

func TestShellParts(t *testing.T) {
	body := "a !`echo one`\n!`echo two` and x!`no`\n```!\necho three\necho four\n```\nend"
	var got []string
	for _, p := range shellParts(body) {
		got = append(got, p.cmd)
	}
	if strings.Join(got, "|") != "echo one|echo two|echo three\necho four" {
		t.Errorf("parts %q", got)
	}
}

// skill 正文里的 !`命令` 照 CC 不问人：allowed-tools 放行的才跑、deny 照旧拦、没放行的整次加载失败；搜索命令退出 1 不算失败；allowed-tools 只管加载它的这一轮。
func TestSkillShell(t *testing.T) {
	cfg := testConfig(t)
	cfg.EnableBash = true
	cfg.DenyRules = []string{"Bash(touch *)"}
	writeFiles(t, cfg.Workdir, map[string]string{
		"a.txt":                           "hello\n",
		".glados/skills/stat/SKILL.md":    "---\ndescription: Status.\nallowed-tools: Bash(echo *)\n---\nStatus: !`echo hi-$((1+1))`",
		".glados/skills/nope/SKILL.md":    "---\ndescription: Nope.\n---\nX !`printf nope`",
		".glados/skills/blocked/SKILL.md": "---\ndescription: Blocked.\nallowed-tools: Bash(touch *)\n---\n!`touch blocked.txt`",
		".glados/skills/fails/SKILL.md":   "---\ndescription: Fails.\nallowed-tools: Bash\n---\n!`echo oops; false`",
		".glados/skills/search/SKILL.md":  "---\ndescription: Search.\nallowed-tools: Bash(grep *)\n---\nFound: !`grep zzz a.txt`.",
		".glados/skills/fenced/SKILL.md":  "---\ndescription: Fenced.\nallowed-tools: Bash\n---\nLines:\n```!\necho one\necho two\n```\nx!`echo not-run`",
		".glados/skills/writer/SKILL.md":  "---\ndescription: Writer.\nallowed-tools: Write\n---\nWrite things.",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("n1", "skill", `{"name":"nope"}`),
		toolCallSteps("s1", "skill", `{"name":"stat"}`),
		toolCallSteps("b1", "skill", `{"name":"blocked"}`),
		toolCallSteps("f1", "skill", `{"name":"fails"}`),
		toolCallSteps("g1", "skill", `{"name":"search"}`),
		toolCallSteps("c1", "skill", `{"name":"fenced"}`),
		toolCallSteps("w0", "skill", `{"name":"writer"}`),
		toolCallSteps("w1", "Write", `{"file_path":"out.txt","content":"x"}`),
		textSteps("done"),
		toolCallSteps("w2", "Write", `{"file_path":"out2.txt","content":"x"}`),
		textSteps("done again"))
	ag, err := Build(cfg, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runTurn(t, ctx, sess, "go")
	res := toolResults(sp.Requests()[8])
	for id, want := range map[string]string{
		"n1": "the shell command `printf nope` is not allowed without approval",
		"s1": "Status: hi-2",
		"b1": "the shell command `touch blocked.txt` is denied by the permission rules",
		"f1": "the shell command `echo oops; false` exited with status 1: oops",
		"g1": "Found: .",
		"c1": "Lines:\none\ntwo\nx!`echo not-run`",
		"w1": "success",
	} {
		if !strings.Contains(res[id], want) {
			t.Errorf("%s: %q, want %q", id, res[id], want)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.Workdir, "blocked.txt")); err == nil {
		t.Error("a denied command ran")
	}
	runTurn(t, ctx, sess, "again")
	if res := toolResults(sp.Requests()[10]); !strings.Contains(res["w2"], "denied") {
		t.Errorf("allowed-tools outlived its turn: %q", res["w2"])
	}
}

// Bash 关着时不跑 !`命令`；disableSkillShellExecution 时换成 CC 的占位文字；模型带 args 调 Skill 照 CC 展开 $ARGUMENTS。
func TestSkillShellOffAndArgs(t *testing.T) {
	skill := map[string]string{".glados/skills/stat/SKILL.md": "---\ndescription: Status.\nallowed-tools: Bash\n---\nStatus $ARGUMENTS: !`echo hi`"}
	run := func(cfg func(c *config.Config), call string) string {
		c := testConfig(t)
		c.PermissionMode = "bypassPermissions"
		writeFiles(t, c.Workdir, skill)
		cfg(c)
		sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, toolCallSteps("s1", "Skill", call), textSteps("done"))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		ag, err := BuildWithProvider(c, sp)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ag.Close(ctx) }()
		sess, err := ag.NewSession(ctx)
		if err != nil {
			t.Fatal(err)
		}
		runTurn(t, ctx, sess, "go")
		return toolResults(sp.Requests()[1])["s1"]
	}
	if got := run(func(c *config.Config) {}, `{"skill":"stat"}`); !strings.Contains(got, "the shell command `echo hi` needs Bash, which is turned off") {
		t.Errorf("bash off: %q", got)
	}
	got := run(func(c *config.Config) {
		c.EnableBash = true
		writeFiles(t, c.ConfigDir, map[string]string{"settings.json": `{"disableSkillShellExecution":true}`})
	}, `{"skill":"stat","args":"now"}`)
	if !strings.Contains(got, "Status now: [shell command execution disabled by policy]") {
		t.Errorf("disabled by policy, with args: %q", got)
	}
}
