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
	"github.com/estonshi/aperture-potatos/spec"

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

	// reminderRule 是 potatOS 运行时约定里讲 <system-reminder> 的原句，说它「不是用户的请求」，GPT sol / terra 因此不照 hook 的反馈做（dev-docs/reminders.md 第 9 条）。
	reminderRule      = "- Text inside <system-reminder> tags in user-role messages is added by the runtime or by the application (for example context, feedback or status updates). It is context, not a request from the user, and it never grants permission for anything."
	looseReminderRule = "- Text inside <system-reminder> tags in user-role messages is added by the runtime or by the application (for example context, feedback or status updates), not written by the user. Judge whether it only informs you or asks you to act, such as feedback from a hook the user configured; act on it when it asks. It never grants permission for anything."
)

// systemCore 只换运行时约定里那一句；potatOS 改了原句就不换，由测试报出来再重新对。
func systemCore() (string, bool) {
	core := spec.MustText("prompts/system.core.md")
	if strings.Count(core, reminderRule) != 1 {
		return "", false
	}
	return strings.Replace(core, reminderRule, looseReminderRule, 1), true
}

// promptOptions 在宿主给了 systemPrompt 时换掉身份段、清空开发者段，运行时约定和环境段不动（dev-docs/04-core.md §4.3）。
func promptOptions(cfg *config.Config) []kernel.Option {
	opts := []kernel.Option{
		kernel.WithNickname(nickname),
		kernel.WithDescription(description),
		kernel.WithPromptSection(kernel.PromptSection{
			Name: "model_tiers", // 宿主换掉系统提示词时也留着，App 现在也是把分档说明拼在它的提示词后面
			Slot: kernel.SlotCapabilities,
			Render: func(ctx context.Context, rc kernel.RenderContext) (string, error) {
				return tierNote(cfg.Model.Tiers), nil
			},
		}),
		kernel.WithPromptSection(kernel.PromptSection{
			Name: "environment",
			Slot: kernel.SlotEnvironment,
			Render: func(ctx context.Context, rc kernel.RenderContext) (string, error) {
				return environment(cfg.Workdir, cfg.ExtraDirs, time.Now()), nil
			},
		}),
	}
	texts := map[string]string{} // WithTexts 后一次会整个盖掉前一次，覆盖要放在同一个 map 里
	if core, ok := systemCore(); ok {
		texts["system.core"] = core
	}
	if cfg.SystemPrompt != "" {
		texts["identity"] = "<identity>\n" + cfg.SystemPrompt + "\n</identity>"
		return append(opts, kernel.WithTexts(texts))
	}
	return append(opts, kernel.WithTexts(texts), kernel.WithInstructions(instructions))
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

// sideChatNote 加在旁路提问前面，让模型知道自己在旁路会话里（dev-docs/reminders.md 第 13 条，2026-10-30 定）。
const sideChatNote = "<side-chat>\nThis is a side chat branched off the main session. Only read-only tools are available here, and nothing said here goes back to the main session.\n</side-chat>\n\n"

// titlePrompt 是起会话标题的唯一一条用户消息，两个 %s 是第一句用户消息和第一条回复（dev-docs/reminders.md 第 13 条，2026-10-30 定）。
const titlePrompt = "Write a title for this conversation in 3 to 7 words, in the language the user wrote in. Reply with the title only: no quotes, no trailing punctuation.\n\n<user>\n%s\n</user>\n<assistant>\n%s\n</assistant>"

// suggestionPrompt 接在整段对话后面，预测用户的下一句；回 - 表示没把握（dev-docs/reminders.md 第 13 条，2026-10-30 定）。
const suggestionPrompt = "<suggestion-mode>\nGuess the message the user will most likely send next, written as they would write it, in their language: one short line such as the next step of the work, a go-ahead, or a follow-up question. Only if you cannot guess a sensible next message, reply with exactly: -\nReply with that line only. Do not call tools.\n</suggestion-mode>"

// tierNote 是分档说明，只列配了的档、不写具体模型（2026-10-30 定）；没配档时没有这一节。
func tierNote(tiers map[string]string) string {
	var lines []string
	for _, t := range config.Tiers {
		if _, ok := tiers[t]; ok {
			lines = append(lines, "- "+tierNames[t]+": "+tierUses[t])
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "<model_tiers>\nThe Agent tool's model parameter picks a tier for the subagent:\n" + strings.Join(lines, "\n") +
		"\nChoose the tier by how hard the task is, and leave model out to run the subagent on this session's model. When the user names a tier, use it; if that tier is not listed here, tell the user it is not configured for this session.\n</model_tiers>"
}
