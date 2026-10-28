package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/config"
)

// 本文件的文本都是系统提示词，改之前先跟用户讨论（dev-docs/reminders.md 第 1 条）。

const (
	nickname    = "GLaDOS"
	description = "A coding agent that works in the user's repository."

	instructions = `You work in the user's repository through the tools you are given.

- Read a file before you change it, and make the smallest change that does what was asked. Do not refactor, rename or add features nobody asked for.
- For file work use Read, Edit, Write, Glob and Grep rather than shell commands; use Bash for builds, tests, git and other programs.
- When a call fails, read the error and change your approach instead of repeating the same call.
- Do not commit, push, delete data or take other hard-to-undo actions unless the user asked for them.
- If the request is ambiguous in a way that changes what you would do, ask before acting.
- Keep replies short. Refer to code as path:line. Answer in the language the user writes in.
- Format replies in Markdown, and always tag code blocks with their language (for example bash, python or text).`
)

// promptOptions 在宿主给了 systemPrompt 时换掉身份段、清空开发者段，运行时约定和环境段不动（dev-docs/04-core.md §4.3）。
func promptOptions(cfg *config.Config) []kernel.Option {
	opts := []kernel.Option{
		kernel.WithNickname(nickname),
		kernel.WithDescription(description),
		kernel.WithPromptSection(kernel.PromptSection{
			Name: "environment",
			Slot: kernel.SlotEnvironment,
			Render: func(ctx context.Context, rc kernel.RenderContext) (string, error) {
				return environment(cfg.Workdir, cfg.ExtraDirs, time.Now()), nil
			},
		}),
	}
	if cfg.SystemPrompt != "" {
		return append(opts, kernel.WithTexts(map[string]string{"identity": "<identity>\n" + cfg.SystemPrompt + "\n</identity>"}))
	}
	return append(opts, kernel.WithInstructions(instructions))
}

// environment 每个 epoch 开头渲染一次，日期在 epoch 内不变，提示词缓存才不会每轮失效。
func environment(workdir string, extra []string, now time.Time) string {
	platform := runtime.GOOS
	if sh := filepath.Base(os.Getenv("SHELL")); sh != "." && sh != "/" {
		platform += " (" + sh + ")"
	}
	git := "no"
	if inGitRepo(workdir) {
		git = "yes"
	}
	lines := []string{"<environment>", "Working directory: " + workdir}
	if len(extra) > 0 {
		lines = append(lines, "Additional directories: "+strings.Join(extra, ", "))
	}
	lines = append(lines, "Platform: "+platform, "Git repository: "+git, fmt.Sprintf("Today's date: %s", now.Format("2006-01-02")), "</environment>")
	return strings.Join(lines, "\n")
}

func inGitRepo(dir string) bool {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}
