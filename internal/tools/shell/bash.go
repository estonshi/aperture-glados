package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
)

const (
	defaultTimeout = 2 * time.Minute
	maxTimeout     = 10 * time.Minute
	maxOutputChars = 30000
)

type bashIn struct {
	Command     string `json:"command"`
	Timeout     int    `json:"timeout,omitempty"` // 毫秒
	Description string `json:"description,omitempty"`
}

// 本文件三个工具的说明和入参说明都是系统提示词，改之前先跟用户讨论；要尽量简洁（dev-docs/reminders.md 第 1 条）。

// Bash 声明 Background，内核会在 schema 里加 background 开关，compat 再改名成 run_in_background（dev-docs/05-tools.md §5.1）。
func (m *Manager) Bash() kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "Bash",
		Description: "Runs a command in a persistent bash shell: the working directory and exported variables carry over between calls. Output over 30000 characters is cut in the middle.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "command": {"type": "string", "description": "The command to run"},
    "timeout": {"type": "integer", "description": "Timeout in milliseconds (default 120000, max 600000)"},
    "description": {"type": "string", "description": "What the command does, in a few words"}
  },
  "required": ["command"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Serial,
		Timeout:     maxTimeout + time.Minute, // 真正的超时由 timeout 参数控制，这里只兜底
		Background:  true,
	}, func(ctx context.Context, tc *kernel.ToolContext, in bashIn) (kernel.ToolResult, error) {
		if !supported {
			return kernel.ErrorResult("Bash is not supported on this platform yet."), nil
		}
		if strings.TrimSpace(in.Command) == "" {
			return kernel.ErrorResult("command is empty"), nil
		}
		timeout := defaultTimeout
		if in.Timeout > 0 {
			timeout = min(time.Duration(in.Timeout)*time.Millisecond, maxTimeout)
		}
		sid := tc.Session().Info().SessionID
		taskID, background := backgroundTask(tc)
		key := tc.CallID() // 后台任务里的 call id 是内核另起的，按任务 id 记，BashOutput 才找得到
		if background {
			key = taskID
		}
		cmdFile, outFile, err := m.files(sid, key, in.Command)
		if err != nil {
			return kernel.ToolResult{}, err
		}
		defer os.Remove(cmdFile)

		if background {
			code, err := runDetached(ctx, m.shellDir(sid), cmdFile, outFile, m.Env)
			m.finish(key, code)
			if errors.Is(err, context.Canceled) {
				return kernel.ErrorResult("%s", withNote(readOutput(outFile), "The command was stopped.")), nil
			}
			if err != nil {
				return kernel.ErrorResult("Cannot run the command: %v", err), nil
			}
			return result(readOutput(outFile), code, ""), nil
		}

		sh, note, err := m.acquire(sid)
		if err != nil {
			return kernel.ErrorResult("Cannot start a shell: %v", err), nil
		}
		defer m.release(sh)
		r, err := sh.run(ctx, cmdFile, outFile, timeout)
		m.finish(key, r.exitCode)
		if err != nil {
			return kernel.ErrorResult("%v", err), nil
		}
		out := readOutput(outFile)
		switch {
		case r.timedOut:
			return kernel.ErrorResult("%s", withNote(out, fmt.Sprintf("The command timed out after %s and was killed; the shell will be restarted.", timeout))), nil
		case r.killed && ctx.Err() != nil:
			return kernel.ErrorResult("%s", withNote(out, "The command was interrupted; the shell will be restarted.")), nil
		case r.killed:
			return kernel.ErrorResult("%s", withNote(out, "The shell exited; the next command starts a new one.")), nil
		}
		if !m.inside(r.cwd) {
			sh.cd(m.workdir)
			note = joinNotes(note, "Shell cwd was reset to "+m.workdir+".")
		}
		return result(out, r.exitCode, note), nil
	})
}

type bashOutputIn struct {
	BashID string `json:"bash_id"`
	Filter string `json:"filter,omitempty"`
}

func (m *Manager) BashOutput() kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "BashOutput",
		Description: "Returns the new output of a background Bash command since the last check, and whether it is still running.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "bash_id": {"type": "string", "description": "The task id the background command was started with"},
    "filter": {"type": "string", "description": "Only return lines matching this regular expression"}
  },
  "required": ["bash_id"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Parallel,
		Timeout:     10 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in bashOutputIn) (kernel.ToolResult, error) {
		var re *regexp.Regexp
		if in.Filter != "" {
			var err error
			if re, err = regexp.Compile(in.Filter); err != nil {
				return kernel.ErrorResult("Invalid filter: %v", err), nil
			}
		}
		info, o, errRes := m.lookup(tc, in.BashID)
		if errRes != nil {
			return *errRes, nil
		}
		m.mu.Lock()
		offset, done, code := o.offset, o.done, o.exitCode
		m.mu.Unlock()
		var text string
		if o.path != "" {
			var next int64
			text, next = readFrom(o.path, offset)
			m.mu.Lock()
			o.offset = next
			m.mu.Unlock()
		}
		if re != nil {
			var keep []string
			for l := range strings.SplitSeq(text, "\n") {
				if re.MatchString(l) {
					keep = append(keep, l)
				}
			}
			text = strings.Join(keep, "\n")
		}
		status := "running"
		switch {
		case done && code >= 0:
			status = fmt.Sprintf("exited with code %d", code)
		case done || info.Status.Terminal():
			status = string(info.Status)
		}
		if strings.TrimSpace(text) == "" {
			text = "(no new output)"
		}
		return kernel.TextResult("Status: " + status + "\n" + truncate(text)), nil
	})
}

type killShellIn struct {
	ShellID string `json:"shell_id"`
}

func (m *Manager) KillShell() kernel.Tool {
	return kernel.NewTool(kernel.ToolSpec{
		Name:        "KillShell",
		Description: "Stops a background Bash command.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "shell_id": {"type": "string", "description": "The task id the background command was started with"}
  },
  "required": ["shell_id"],
  "additionalProperties": false
}`),
		Concurrency: kernel.Serial,
		Timeout:     10 * time.Second,
	}, func(ctx context.Context, tc *kernel.ToolContext, in killShellIn) (kernel.ToolResult, error) {
		info, _, errRes := m.lookup(tc, in.ShellID)
		if errRes != nil {
			return *errRes, nil
		}
		if info.Status.Terminal() {
			return kernel.TextResult("The command had already finished (" + string(info.Status) + ")."), nil
		}
		if err := tc.Session().Tasks().Stop(ctx, in.ShellID, "stopped by KillShell"); err != nil {
			return kernel.ErrorResult("Cannot stop %s: %v", in.ShellID, err), nil
		}
		return kernel.TextResult("Stopping " + in.ShellID + "."), nil
	})
}

// lookup 只认后台跑的 Bash 调用；别的任务交给 task_status / task_stop。
func (m *Manager) lookup(tc *kernel.ToolContext, id string) (kernel.TaskInfo, *output, *kernel.ToolResult) {
	info, ok := tc.Session().Tasks().Get(id)
	if !ok {
		r := kernel.ErrorResult("No background command with id %s.", id)
		return info, nil, &r
	}
	m.mu.Lock()
	o := m.outputs[id] // 一开始就在后台跑的按任务 id 记
	if o == nil {
		o = m.outputs[info.CallID] // 跑到一半被挪到后台的还是按原来的 call id
	}
	m.mu.Unlock()
	switch {
	case o != nil:
		return info, o, nil
	case info.Kind == kernel.ToolExecKind && info.Title == "Bash":
		return info, &output{}, nil // 任务刚起，命令还没开始写输出
	}
	r := kernel.ErrorResult("%s is not a background Bash command; use task_status or task_stop for other tasks.", id)
	return info, nil, &r
}

// backgroundTask 认出被内核转成后台任务的调用：Path 末尾是本会话的 tool_exec 任务，子 agent 的跳挂在父会话上，不会认错。
func backgroundTask(tc *kernel.ToolContext) (string, bool) {
	p := tc.Path()
	if len(p) == 0 {
		return "", false
	}
	h := p[len(p)-1]
	return h.ID, h.Kind == "task" && h.Name == kernel.ToolExecKind && h.SessionID == tc.Session().Info().SessionID
}

func result(out string, code int, note string) kernel.ToolResult {
	text := out
	if code != 0 {
		text = withNote(text, fmt.Sprintf("Exit code %d", code))
	}
	text = withNote(text, note)
	if strings.TrimSpace(text) == "" {
		text = "(no output)"
	}
	if code != 0 {
		return kernel.ToolResult{Content: kernel.TextResult(text).Content, IsError: true}
	}
	return kernel.TextResult(text)
}

func readOutput(path string) string {
	text, _ := readFrom(path, 0)
	return truncate(text)
}

func readFrom(path string, offset int64) (string, int64) {
	f, err := os.Open(path)
	if err != nil {
		return "", offset
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", offset
	}
	b, _ := io.ReadAll(f)
	return string(b), offset + int64(len(b))
}

// truncate 保留头尾、去掉中间，报错信息通常在末尾。
func truncate(s string) string {
	r := []rune(s)
	if len(r) <= maxOutputChars {
		return s
	}
	half := maxOutputChars / 2
	return string(r[:half]) + fmt.Sprintf("\n… [%d characters omitted] …\n", len(r)-2*half) + string(r[len(r)-half:])
}

func withNote(text, note string) string {
	if note == "" {
		return text
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + note
}

func joinNotes(a, b string) string {
	if a == "" {
		return b
	}
	return a + " " + b
}
