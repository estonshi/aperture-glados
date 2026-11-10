package core

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/estonshi/aperture-potatos/ext/memory"

	"github.com/estonshi/aperture-glados/internal/config"
)

// writeFiles 按相对 root 的路径写一批文件。
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func loadInstructions(t *testing.T, cfg *config.Config) (sources []string, text string) {
	t.Helper()
	docs, err := instructionFiles{cfg}.Load(context.Background(), memory.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, d := range docs {
		rel, _ := filepath.Rel(cfg.Home, d.Source)
		sources = append(sources, rel)
		all = append(all, d.Content)
	}
	return sources, strings.Join(all, "\n")
}

func TestInstructionFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFiles(t, home, map[string]string{
		"cfg/GLADOS.md":               "user glados",
		".claude/CLAUDE.md":           "user claude",
		".claude/rules/style.md":      "claude user rule",
		"cfg/rules/style.md":          "glados user rule wins",
		"repo/.git/HEAD":              "",
		"repo/AGENTS.md":              "repo agents\n@docs/extra.md\n`@not-this.md`\n```\n@nor-this.md\n```",
		"repo/CLAUDE.md":              "repo claude, shadowed by AGENTS.md",
		"repo/docs/extra.md":          "imported once\n@../../outside.md",
		"repo/.glados/rules/a.md":     "project rule",
		"repo/.glados/rules/p.md":     "---\npaths:\n  - src/**\n---\npath scoped",
		"repo/sub/CLAUDE.md":          "sub claude",
		"repo/sub/CLAUDE.local.md":    "sub local",
		"repo/sub/.claude/rules/b.md": "---\ndescription: x\n---\nclaude project rule",
		"outside.md":                  "outside the project",
		"not-this.md":                 "in a code span",
	})
	load := func(compat, trusted bool) *config.Config {
		cfg, err := config.Load(config.Flags{Workdir: filepath.Join(home, "repo", "sub"), ConfigDir: filepath.Join(home, "cfg"), ClaudeCodePolicy: compat}, func(string) string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		cfg.Trusted = trusted
		cfg.ManagedClaude = "" // 不读本机公司托管的 CLAUDE.md
		return cfg
	}

	src, text := loadInstructions(t, load(false, false))
	want := []string{"cfg/GLADOS.md", "cfg/rules/style.md", "repo/AGENTS.md", "repo/.glados/rules/a.md"} // 引到 cwd 外的要信任了才读
	if !slices.Equal(src, want) {
		t.Errorf("without compat\n got %q\nwant %q", src, want)
	}
	for _, no := range []string{"code span", "imported once", "path scoped", "shadowed"} {
		if strings.Contains(text, no) {
			t.Errorf("%q must not load:\n%s", no, text)
		}
	}

	src, text = loadInstructions(t, load(true, true))
	want = []string{"cfg/GLADOS.md", "cfg/rules/style.md", "repo/AGENTS.md", "repo/docs/extra.md", "outside.md", "repo/.glados/rules/a.md",
		"repo/sub/CLAUDE.md", "repo/sub/CLAUDE.local.md", "repo/sub/.claude/rules/b.md"}
	if !slices.Equal(src, want) {
		t.Errorf("with compat\n got %q\nwant %q", src, want)
	}
	if strings.Contains(text, "user claude") || strings.Contains(text, "claude user rule") || strings.Contains(text, "description:") {
		t.Errorf("glados's user file and rule win, frontmatter is cut:\n%s", text)
	}
}
