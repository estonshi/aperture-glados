package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/event"
	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"

	"github.com/estonshi/aperture-glados/internal/config"
)

// writeAgent 在配置目录下写一个自定义子 agent，装配时按用户级读进来。
func writeAgent(t *testing.T, cfg *config.Config, name, body string) string {
	t.Helper()
	dir := filepath.Join(cfg.ConfigDir, "agents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name+".md")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// scriptAgent 用脚本化模型装配一个 agent，返回它和模型收到的请求。
// 走 BuildWithProvider：主 agent 换模型时用的是同一个 provider，模型这边看到的也是 Claude Code 的工具名。
func scriptAgent(t *testing.T, cfg *config.Config, scripts ...[]providertest.Step) (*Agent, *providertest.ScriptProvider) {
	t.Helper()
	cfg.Model.Name = "m"
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages, scripts...)
	ag, err := BuildWithProvider(cfg, sp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := ag.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return ag, sp
}

// runSession 跑一轮，返回这一轮的结局。
func runSession(t *testing.T, sess *kernel.Session, text string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	outcome := ""
	for ev, err := range sess.Run(ctx, kernel.Text(text)) {
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := ev.Data.(*event.TurnCompleted); ok && len(ev.Path) == 0 {
			outcome = d.Outcome
			if d.Error != nil {
				t.Logf("turn ended %s: %+v", d.Outcome, *d.Error)
			}
		}
	}
	return outcome
}

// runOnce 新建一个会话跑一轮。
func runOnce(t *testing.T, ag *Agent, text string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return runSession(t, sess, text)
}

// 指定主 agent 的内置 Explore：提示词换成它的正文、工具只剩只读的、会话打得着 agent 标签。
func TestMainAgentExplore(t *testing.T) {
	cfg := testConfig(t)
	cfg.Agent = "Explore"
	if err := os.WriteFile(filepath.Join(cfg.Workdir, "GLADOS.md"), []byte("project note marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ag, sp := scriptAgent(t, cfg, textSteps("found it"))
	if ag.MainAgent() != "Explore" {
		t.Errorf("MainAgent = %q", ag.MainAgent())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := sess.Info().Labels["agent"]; got != "Explore" {
		t.Errorf("session label agent = %q", got)
	}
	if outcome := runSession(t, sess, "look around"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	reqs := sp.Requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests", len(reqs))
	}
	names := toolNames(reqs[0])
	for _, want := range []string{"Read", "Glob", "Grep", "WebFetch", "WebSearch"} {
		if !slices.Contains(names, want) {
			t.Errorf("Explore lost %s: %v", want, names)
		}
	}
	for _, gone := range []string{"Write", "Edit", "Bash", "Agent", "TodoWrite"} {
		if slices.Contains(names, gone) {
			t.Errorf("Explore kept %s: %v", gone, names)
		}
	}
	sys := systemText(reqs[0])
	if !strings.Contains(sys, exploreInstructions) || strings.Contains(sys, "always tag code blocks") {
		t.Errorf("agent prompt not swapped in:\n%s", sys)
	}
	for _, kept := range []string{"Your name is GLaDOS.", "<environment>", "Working directory: " + cfg.Workdir} {
		if !strings.Contains(sys, kept) {
			t.Errorf("system prompt lost %q:\n%s", kept, sys)
		}
	}
	// 说明文件照旧读（SessionStart 时作为上下文带进第一轮）。
	if b, err := json.Marshal(reqs[0].Messages); err != nil || !strings.Contains(string(b), "project note marker") {
		t.Errorf("the instruction file was not loaded: %s %v", b, err)
	}
}

// 宿主给了 systemPrompt 时照旧换身份段，agent 正文作为开发者段。
func TestMainAgentWithHostPrompt(t *testing.T) {
	cfg := testConfig(t)
	cfg.SystemPrompt = "You are the App's assistant."
	cfg.Agent = "Explore"
	ag, sp := scriptAgent(t, cfg, textSteps("ok"))
	if outcome := runOnce(t, ag, "go"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	sys := systemText(sp.Requests()[0])
	for _, want := range []string{"<identity>\nYou are the App's assistant.\n</identity>", exploreInstructions, "<environment>", "<runtime-conventions>"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, sys)
		}
	}
	for _, gone := range []string{"Your name is GLaDOS.", "always tag code blocks"} {
		if strings.Contains(sys, gone) {
			t.Errorf("system prompt still has %q:\n%s", gone, sys)
		}
	}
}

// 定义里写了 tools 的自定义 agent：只留写了的两个；Agent 写在内核名上是 subagent，模型看到的是 Claude Code 的 Agent。
func TestMainAgentCustomTools(t *testing.T) {
	cfg := testConfig(t)
	writeAgent(t, cfg, "reviewer", "---\nname: reviewer\ndescription: reviews code\ntools: Read, Agent\n---\nYou review code and report what you find.\n")
	cfg.Agent = "reviewer"
	ag, sp := scriptAgent(t, cfg, textSteps("reviewed"))
	if outcome := runOnce(t, ag, "review"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	names := toolNames(sp.Requests()[0])
	slices.Sort(names)
	if !slices.Equal(names, []string{"Agent", "Read"}) {
		t.Errorf("tools = %v", names)
	}
	req := sp.Requests()[0]
	if sys := systemText(req); !strings.Contains(sys, "You review code and report what you find.") {
		t.Errorf("custom prompt missing:\n%s", sys)
	}
	// 派的工具还在：Agent 的定义里列着三种内置子 agent。
	if schema := schemaOf(req, "Agent"); !strings.Contains(schema, "Explore") {
		t.Errorf("Agent tool lost its types: %s", schema)
	}
}

// 定义里的 model 和 effort：档名换成配了的模型，完整 id 直接用，inherit 不换。
func TestMainAgentModel(t *testing.T) {
	for _, c := range []struct {
		name    string
		tiers   map[string]string
		model   string
		effort  string
		wantMod string
	}{
		{"tier", map[string]string{"haiku": "m-mini"}, "mini", "low", "m-mini"},
		{"full id", nil, "some-vendor-model", "", "some-vendor-model"},
		{"inherit", map[string]string{"haiku": "m-mini"}, "inherit", "", "m"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Model.Tiers = c.tiers
			body := "---\nname: tuned\ndescription: tuned agent\nmodel: " + c.model + "\n"
			if c.effort != "" {
				body += "effort: " + c.effort + "\n"
			}
			writeAgent(t, cfg, "tuned", body+"---\nWork carefully.\n")
			cfg.Agent = "tuned"
			ag, sp := scriptAgent(t, cfg, textSteps("ok"))
			if outcome := runOnce(t, ag, "go"); outcome != "completed" {
				t.Fatalf("outcome %q", outcome)
			}
			req := sp.Requests()[0]
			if req.Model != c.wantMod || req.Params.Reasoning.Effort != c.effort {
				t.Errorf("model %q effort %q", req.Model, req.Params.Reasoning.Effort)
			}
			if ag.ModelName() != c.wantMod {
				t.Errorf("ModelName = %q", ag.ModelName())
			}
		})
	}
}

// 主 agent 能派子 agent：subagent 扩展装在 Derive 出来的这一层上（装在父 agent 上内核找不到定义）。
func TestMainAgentDelegates(t *testing.T) {
	cfg := testConfig(t)
	cfg.Agent = "general-purpose"
	if err := os.WriteFile(filepath.Join(cfg.Workdir, "notes.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ag, sp := scriptAgent(t, cfg,
		toolCallSteps("p1", "Agent", `{"subagent_type":"Explore","description":"read notes","prompt":"Read notes.txt"}`),
		toolCallSteps("k1", "Read", `{"file_path":"notes.txt"}`),
		textSteps("nothing there"),
		textSteps("done"))
	if outcome := runOnce(t, ag, "go"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	reqs := sp.Requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	for _, n := range toolNames(reqs[1]) {
		if !slices.Contains([]string{"Read", "Glob", "Grep", "WebFetch", "WebSearch", "ask_parent"}, n) {
			t.Errorf("the child got %s", n)
		}
	}
	// 结果回到了主会话。
	if b, err := json.Marshal(reqs[3].Messages); err != nil || !strings.Contains(string(b), "nothing there") {
		t.Errorf("the subagent's answer did not reach the main session: %s %v", b, err)
	}
}

// 恢复：没有显式指定 agent 时按会话标签重新套同一个主 agent；定义删了照 CC 用默认的继续。
func TestMainAgentResume(t *testing.T) {
	cfg := testConfig(t)
	path := writeAgent(t, cfg, "reviewer", "---\nname: reviewer\ndescription: reviews code\ntools: Read\n---\nYou review code.\n")
	cfg.Agent = "reviewer"
	ag, sp := scriptAgent(t, cfg, textSteps("done"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := runSession(t, sess, "review"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	if names := toolNames(sp.Requests()[0]); !slices.Equal(names, []string{"Read"}) {
		t.Fatalf("tools on the first run: %v", names)
	}
	sid := sess.Info().SessionID
	if err := sess.Close(ctx); err != nil { // 先关掉，模拟进程退出后再恢复
		t.Fatal(err)
	}
	if err := ag.Close(ctx); err != nil {
		t.Fatal(err)
	}

	list, err := StoredSessions(cfg)
	if err != nil || len(list) != 1 || list[0].ID != sid {
		t.Fatalf("StoredSessions = %v, %v", list, err)
	}
	if got := sessionAgent(cfg, sid); got != "reviewer" {
		t.Fatalf("stored agent label = %q", got)
	}

	// 不带 --agent 恢复：工具限制和提示词还在。
	resumed := *cfg
	resumed.Agent, resumed.ResumeSessionID = "", sid
	ag2, sp2 := scriptAgent(t, &resumed, textSteps("reviewed again"))
	if ag2.MainAgent() != "reviewer" {
		t.Fatalf("resumed with agent %q", ag2.MainAgent())
	}
	sess2, err := ag2.Resume(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := runSession(t, sess2, "again"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	req := sp2.Requests()[0]
	if names := toolNames(req); !slices.Equal(names, []string{"Read"}) {
		t.Errorf("tools after resume: %v", names)
	}
	if sys := systemText(req); !strings.Contains(sys, "You review code.") || strings.Contains(sys, "always tag code blocks") {
		t.Errorf("prompt after resume:\n%s", sys)
	}

	// 分叉出来的会话也带着主 agent 的标签。
	if err := sess2.Close(ctx); err != nil {
		t.Fatal(err)
	}
	fork, err := ag2.ResumeFork(ctx, sid, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := fork.Info().Labels["agent"]; got != "reviewer" {
		t.Errorf("fork label agent = %q", got)
	}
	if err := fork.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// 定义没了：用默认的工具继续（警告写 stderr，测试里不查）。
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	gone := *cfg
	gone.Agent, gone.ResumeSessionID = "", sid
	ag3, sp3 := scriptAgent(t, &gone, textSteps("ok"))
	if ag3.MainAgent() != "" {
		t.Errorf("MainAgent = %q with no definition", ag3.MainAgent())
	}
	sess3, err := ag3.Resume(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := runSession(t, sess3, "still there?"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	if names := toolNames(sp3.Requests()[0]); !slices.Contains(names, "Write") {
		t.Errorf("default tools expected after losing the agent: %v", names)
	}
}

// Derive 出来的会话写文件照样走 Broker：没接人批就拒绝。
func TestMainAgentApproval(t *testing.T) {
	cfg := testConfig(t)
	cfg.Agent = "general-purpose"
	ag, sp := scriptAgent(t, cfg,
		toolCallSteps("w1", "Write", `{"file_path":"made.txt","content":"x"}`),
		textSteps("done"))
	if outcome := runOnce(t, ag, "write it"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	if res := toolResults(sp.Requests()[1])["w1"]; !strings.HasPrefix(res, "denied") {
		t.Errorf("Write must still go through the Broker: %q", res)
	}
	if _, err := os.Stat(filepath.Join(cfg.Workdir, "made.txt")); err == nil {
		t.Error("the file was written without an approval")
	}
}

// settings.json 的 agent 键在没指定 --agent 时生效；恢复会话时只认会话自己的标签。
func TestMainAgentFromSettings(t *testing.T) {
	cfg := testConfig(t)
	settings := `{"agent":"Explore"}`
	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	ag, _ := scriptAgent(t, cfg, textSteps("ok"))
	if ag.MainAgent() != "Explore" {
		t.Errorf("MainAgent = %q", ag.MainAgent())
	}

	// 恢复一个没标签的老会话：settings 的 agent 不看。
	plain := *cfg
	plain.Agent, plain.ResumeSessionID = "", "ses_missing"
	ag2, _ := scriptAgent(t, &plain)
	if ag2.MainAgent() != "" {
		t.Errorf("settings leaked into a resume: %q", ag2.MainAgent())
	}
}

// 只看配置的装配（glados mcp list）不套主 agent：settings 里的名字写错也不影响它。
func TestMainAgentSkippedForConfigOnlyBuild(t *testing.T) {
	cfg := testConfig(t)
	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, "settings.json"), []byte(`{"agent":"no-such-agent"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.NoMainAgent = true
	ag, sp := scriptAgent(t, cfg, textSteps("ok"))
	if ag.MainAgent() != "" {
		t.Errorf("MainAgent = %q", ag.MainAgent())
	}
	if outcome := runOnce(t, ag, "go"); outcome != "completed" {
		t.Fatalf("outcome %q", outcome)
	}
	if names := toolNames(sp.Requests()[0]); !slices.Contains(names, "Write") {
		t.Errorf("the default tools were expected: %v", names)
	}
}

// 名字写错就报错，不悄悄用默认的启动。
func TestMainAgentUnknown(t *testing.T) {
	cfg := testConfig(t)
	cfg.Agent = "no-such-agent"
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages)
	if _, err := Build(cfg, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"})); !errors.Is(err, ErrUnknownAgent) {
		t.Fatalf("err = %v", err)
	}
}
