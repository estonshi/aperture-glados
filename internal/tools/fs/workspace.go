// Package fs 是 Read / Write / Edit，读写都经 os.Root，越界路径和指向外面的符号链接在这里被挡住（dev-docs/06-permissions.md §6.2.1）。
package fs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
)

// MessageUUIDKey 是输入 Metadata 里 App 消息 uuid 的键，快照按它分组（dev-docs/05-tools.md §5.7）。
const MessageUUIDKey = "uuid"

// Workspace 是工具能碰的目录；--add-dir 的额外目录在 M3 加。
type Workspace struct {
	dir         string
	sessionsDir string

	mu      sync.Mutex
	reads   map[string]map[string]stamp // 会话 id → 相对路径 → 上次读或写之后的状态
	current map[string]string           // 根会话 id → 最近一条带 uuid 的输入，子 agent 和后台任务改的文件记到它名下
}

// stamp 用来判断文件在模型读过之后有没有被别人改过。
type stamp struct {
	mod  time.Time
	size int64
}

func NewWorkspace(dir, sessionsDir string) (*Workspace, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(abs); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", abs)
	}
	return &Workspace{dir: abs, sessionsDir: sessionsDir, reads: map[string]map[string]stamp{}, current: map[string]string{}}, nil
}

// Resolve 把模型给的路径变成相对工作目录的路径；相对路径按工作目录解析。
func (w *Workspace) Resolve(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("file_path is empty")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(w.dir, p)
	}
	rel, err := filepath.Rel(w.dir, filepath.Clean(p))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside the working directory %s", p, w.dir)
	}
	return rel, nil
}

// Root 每次现开，不用管 os.Root 的生命周期；符号链接指到工作目录外会在用它时报错。
func (w *Workspace) Root() (*os.Root, error) { return os.OpenRoot(w.dir) }

// Dir 是工作目录的绝对路径。
func (w *Workspace) Dir() string { return w.dir }

func (w *Workspace) markRead(sessionID, rel string, fi os.FileInfo) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := w.reads[sessionID]
	if m == nil {
		m = map[string]stamp{}
		w.reads[sessionID] = m
	}
	m[rel] = stamp{mod: fi.ModTime(), size: fi.Size()}
}

func (w *Workspace) forget(sessionID, rel string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.reads[sessionID], rel)
}

// checkFresh 照 Claude Code：改已有文件前必须在本会话读过，且读过之后没被改过。
func (w *Workspace) checkFresh(sessionID, rel, shown string, fi os.FileInfo) error {
	w.mu.Lock()
	st, ok := w.reads[sessionID][rel]
	w.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s has not been read yet. Read it first, then change it", shown)
	}
	if !st.mod.Equal(fi.ModTime()) || st.size != fi.Size() {
		return fmt.Errorf("%s has changed since you last read it. Read it again before changing it", shown)
	}
	return nil
}

// sessionID 在单测里 tc 没有会话，返回空串。
func sessionID(tc *kernel.ToolContext) string {
	if tc == nil || tc.Session() == nil {
		return ""
	}
	return tc.Session().Info().SessionID
}

// snapshotTarget 决定快照记在哪个会话、哪条消息下：输入自带 uuid 就用它；子 agent 和后台任务没有，记到根会话当前那条消息上。
func (w *Workspace) snapshotTarget(tc *kernel.ToolContext) (session, group string) {
	if tc == nil || tc.Session() == nil {
		return "", ""
	}
	if u := tc.InputMetadata()[MessageUUIDKey]; u != "" {
		return sessionID(tc), u
	}
	p := tc.Path()
	if len(p) == 0 {
		return "", ""
	}
	root := p[0].SessionID
	w.mu.Lock()
	defer w.mu.Unlock()
	return root, w.current[root]
}

// PromptHook 记下根会话最近一条输入的 uuid；只有 user_prompt_submit 看得到输入的 Metadata。
func (w *Workspace) PromptHook() kernel.Option {
	return kernel.WithHook(kernel.UserPromptSubmit, "fs-message-uuid", func(ctx context.Context, in kernel.UserPromptSubmitInput) (kernel.UserPromptSubmitOutput, error) {
		if len(in.Path) == 0 {
			for _, p := range in.Inputs {
				if u := p.Metadata[MessageUUIDKey]; u != "" {
					w.mu.Lock()
					w.current[in.SessionID] = u
					w.mu.Unlock()
				}
			}
		}
		return kernel.UserPromptSubmitOutput{}, nil
	})
}
