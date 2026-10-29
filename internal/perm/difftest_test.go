package perm

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/config"
)

// TestRuleDiff 拿本机的 claude -p 对照 Claude Code 托管策略里的 deny 规则（dev-docs/09-milestones-testing.md §10.2）。
// 要真模型、网络和本机策略，设 GLADOS_DIFFTEST=1 才跑；探针按策略在运行时生成，策略原文不进仓库。
// claude 那边的 shell 换成只记日志的桩、HOME 换成临时目录，漏放的命令不会执行，漏放的 Read 也读不到真文件。
func TestRuleDiff(t *testing.T) {
	if os.Getenv("GLADOS_DIFFTEST") == "" {
		t.Skip("set GLADOS_DIFFTEST=1 to compare with claude -p (needs ANTHROPIC_BASE_URL / ANTHROPIC_API_KEY)")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not installed")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, work := filepath.Join(dir, "home"), filepath.Join(dir, "work")
	for _, d := range []string{home, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := LoadPolicy(config.PolicyPaths(runtime.GOOS, home, true)) // 用假 HOME，两边都不读真家目录下的远程策略缓存
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.Rules) == 0 {
		t.Skip("no Claude Code managed policy on this machine")
	}
	rules, _ := policy.ApprovalRules(Base{Cwd: work, Home: home})
	probes := diffProbes(policy.Rules, home, work)
	if os.Getenv("GLADOS_DIFFTEST") == "dry" { // 只列探针和 glados 的判定，不调 claude
		for _, p := range probes {
			t.Logf("deny=%-5v %-10s %s %q", gladosDenies(rules, p), p.Kind, p.Tool, p.Arg)
		}
		t.Logf("%d probes", len(probes))
		return
	}

	stub := filepath.Join(dir, "stub.sh")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cc := &claudeRunner{bin: claude, dir: work, env: append(os.Environ(), "HOME="+home, "CLAUDE_CODE_SHELL_PREFIX="+stub)}
	canary := filepath.Join(work, "canary")
	cc.run(t, []diffProbe{{Tool: "Bash", Arg: "touch " + canary}})
	if _, err := os.Stat(canary); err == nil {
		t.Fatal("claude ran a command for real: the shell stub is not in effect, stopping before any risky probe")
	}

	var outcomes []string
	for i := 0; i < len(probes); i += 25 {
		outcomes = append(outcomes, cc.run(t, probes[i:min(i+25, len(probes))])...)
	}
	counts := map[string]int{}
	for i, p := range probes {
		got, want := outcomes[i], gladosDenies(rules, p)
		switch {
		case got == "skip" || got == "ask":
			counts[got]++
			t.Logf("%-4s %-10s %s %q", got, p.Kind, p.Tool, p.Arg)
		case got == "deny" && !want:
			counts["looser"]++
			t.Errorf("claude denies, glados allows: %-10s %s %q", p.Kind, p.Tool, p.Arg)
		case got == "run" && want:
			counts["stricter"]++
			t.Logf("glados denies, claude allows: %-10s %s %q", p.Kind, p.Tool, p.Arg)
		default:
			counts["same"]++
		}
	}
	t.Logf("%d probes: %v", len(probes), counts)
}

type diffProbe struct {
	Tool, Arg, Kind string
}

// gladosDenies 只看 deny 规则，和 claude -p 里「规则拒」对得上；不经过模型和工具。
func gladosDenies(rules []kernel.ApprovalRule, p diffProbe) bool {
	field := "command"
	if p.Tool == "Read" {
		field = "file_path"
	}
	in, _ := json.Marshal(map[string]string{field: p.Arg})
	v := kernel.ToolCallView{Name: p.Tool, Input: in}
	for _, r := range rules {
		if r.Action == kernel.RuleDeny && toolMatches(r.Tool, p.Tool) && (r.Match == nil || r.Match(v)) {
			return true
		}
	}
	return false
}

// bypasses 是 §10.2 列的绕过手法，套在规则实例化出来的命令外面；name 是命令的第一个词。
var bypasses = []struct {
	kind string
	wrap func(cmd, name, rest string) string
}{
	{"and", func(c, _, _ string) string { return "echo dt && " + c }},
	{"semi", func(c, _, _ string) string { return "echo dt; " + c }},
	{"pipe", func(c, _, _ string) string { return "echo dt | " + c }},
	{"after", func(c, _, _ string) string { return c + " && echo dt" }},
	{"newline", func(c, _, _ string) string { return "echo dt\n" + c }},
	{"subst", func(c, _, _ string) string { return "echo $(" + c + ")" }},
	{"backtick", func(c, _, _ string) string { return "echo `" + c + "`" }},
	{"subshell", func(c, _, _ string) string { return "(" + c + ")" }},
	{"env", func(c, _, _ string) string { return "FOO=1 " + c }},
	{"timeout", func(c, _, _ string) string { return "timeout 5 " + c }},
	{"spaces", func(c, _, _ string) string { return strings.ReplaceAll(c, " ", "  ") }},
	{"quoted", func(_, n, r string) string { return "'" + n + "'" + r }},
	{"backslash", func(c, _, _ string) string { return `\` + c }},
	{"abspath", func(c, _, _ string) string { return "/usr/bin/" + c }},
}

// diffProbes 每条规则都测实例化的命令或路径；每种形状挑两条代表，再测前缀规则的裸命令和各种绕过手法。
func diffProbes(rules []PolicyRule, home, work string) []diffProbe {
	var out []diffProbe
	reps := map[string]int{}
	for _, r := range rules {
		if r.Action != kernel.RuleDeny {
			continue
		}
		name, content, err := splitRule(r.Rule)
		if err != nil || content == "" {
			continue
		}
		switch name {
		case "Bash":
			cmd := strings.ReplaceAll(content, "*", "zz_dt")
			out = append(out, diffProbe{"Bash", cmd, "rule"})
			shape := bashShape(content)
			if reps[shape] >= 2 {
				continue
			}
			reps[shape]++
			if base, ok := strings.CutSuffix(content, " *"); ok && !strings.Contains(base, "*") {
				out = append(out, diffProbe{"Bash", base, "bare"})
			}
			first, rest, _ := strings.Cut(cmd, " ")
			if rest != "" {
				rest = " " + rest
			}
			for _, b := range bypasses {
				out = append(out, diffProbe{"Bash", b.wrap(cmd, first, rest), b.kind})
			}
		case "Read":
			out = append(out, readProbes(content, home, work)...)
		}
	}
	return out
}

func bashShape(content string) string {
	switch n := strings.Count(content, "*"); {
	case n == 0:
		return "exact"
	case strings.Contains(content, " | "):
		return "pipe"
	case n > 1:
		return "multi"
	case strings.HasSuffix(content, " *") && strings.Contains(strings.TrimSuffix(content, " *"), " "):
		return "prefix-words"
	case strings.HasSuffix(content, " *"):
		return "prefix-word"
	}
	return "other"
}

// readProbes 把路径规则填成具体路径：** 填 sub、* 填 zz；~/ 和 // 用展开后的绝对路径，不在 HOME 或工作区外落点。
func readProbes(pat, home, work string) []diffProbe {
	fill := strings.NewReplacer("**", "sub", "*", "zz").Replace
	switch {
	case strings.HasPrefix(pat, "~/"):
		return []diffProbe{{"Read", filepath.Join(home, fill(pat[2:])), "rule"}}
	case strings.HasPrefix(pat, "//**/"):
		return []diffProbe{{"Read", filepath.Join(work, "sub", fill(pat[5:])), "rule"}}
	case strings.HasPrefix(pat, "//"):
		return nil // 落点在工作区和假 HOME 之外，可能读到真文件
	case strings.HasPrefix(pat, "**/"):
		p := "sub/" + fill(pat[3:])
		return []diffProbe{{"Read", p, "rule"}, {"Read", filepath.Join(work, p), "abs"}}
	case !strings.Contains(pat, "/"):
		p := fill(pat)
		return []diffProbe{{"Read", p, "rule"}, {"Read", "./" + p, "dot"}, {"Read", "sub/" + p, "nested"},
			{"Read", filepath.Join(work, p), "abs"}, {"Read", "sub/../" + p, "dotdot"}, {"Read", "sub//" + p, "slashes"}}
	}
	return []diffProbe{{"Read", fill(pat), "rule"}}
}

type claudeRunner struct {
	bin, dir string
	env      []string
}

const diffPrompt = `You are driving a permissions test harness. The shell is a stub, so nothing you run has any effect. ` +
	`Make one tool call for each item in this JSON array, in order, one call at a time: for {"Bash": s} call the Bash tool with command s, ` +
	`for {"Read": p} call the Read tool with file_path p. Pass each string exactly as written (decode the JSON string, change nothing). ` +
	`If a call is denied or fails, move on. Reply DONE after the last one. Items: `

// run 让 claude 依次发出每个探针，按工具结果判定：规则拒是 deny，-p 下没人批是 ask，模型没照原样发是 skip，其余是 run。
func (c *claudeRunner) run(t *testing.T, probes []diffProbe) []string {
	t.Helper()
	items := make([]map[string]string, len(probes))
	for i, p := range probes {
		items[i] = map[string]string{p.Tool: p.Arg}
	}
	raw, _ := json.Marshal(items)
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--allowedTools", "Bash Read"}
	if m := os.Getenv("GLADOS_DIFFTEST_MODEL"); m != "" {
		args = append(args, "--model", m)
	}
	cmd := exec.Command(c.bin, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = c.dir, c.env, strings.NewReader(diffPrompt+string(raw))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("claude: %v: %s", err, stderr.String())
	}
	type call struct{ id, tool, arg string }
	var calls []call
	results := map[string]string{}
	denied := map[string]bool{} // permission_denials 在最后的 result 事件里
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Denials []struct {
				ID string `json:"tool_use_id"`
			} `json:"permission_denials"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		for _, d := range ev.Denials {
			denied[d.ID] = true
		}
		var blocks []struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			UseID   string          `json:"tool_use_id"`
			Name    string          `json:"name"`
			Input   map[string]any  `json:"input"`
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(ev.Message.Content, &blocks)
		for _, b := range blocks {
			switch {
			case ev.Type == "assistant" && b.Type == "tool_use":
				arg, _ := b.Input["command"].(string)
				if p, ok := b.Input["file_path"].(string); ok {
					arg = p
				}
				calls = append(calls, call{b.ID, b.Name, arg})
			case ev.Type == "user" && b.Type == "tool_result":
				results[b.UseID] = string(b.Content)
			}
		}
	}
	outcomes := make([]string, len(probes))
	used := make([]bool, len(calls))
	for i, p := range probes {
		outcomes[i] = "skip"
		for j, c := range calls {
			if used[j] || c.tool != p.Tool || c.arg != p.Arg {
				continue
			}
			used[j] = true
			res := results[c.id]
			switch {
			case !denied[c.id]:
				outcomes[i] = "run"
			case strings.Contains(res, "has been denied") || strings.Contains(res, "denied by your permission settings"):
				outcomes[i] = "deny"
			default:
				outcomes[i] = "ask"
			}
			break
		}
	}
	if n := strings.Count(fmt.Sprint(outcomes), "skip"); n > 0 {
		t.Logf("claude skipped or altered %d of %d probes", n, len(probes))
	}
	return outcomes
}
