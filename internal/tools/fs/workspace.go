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

// Workspace 是工具能碰的目录：工作目录加 --add-dir 的额外目录，第一个是工作目录。
type Workspace struct {
	dirs        []string
	sessionsDir string

	hidden func(abs string) bool // Read 的 deny 规则挡住的文件，Grep / Glob 遍历时跳过

	mu      sync.Mutex
	reads   map[string]map[string]stamp // 会话 id → 绝对路径 → 上次读或写之后的状态
	current map[string]string           // 根会话 id → 最近一条带 uuid 的输入，子 agent 和后台任务改的文件记到它名下
	added   int                         // 这个进程里 Edit、Write 累计增删的行数，/usage 照 CC 报
	removed int
}

// stamp 用来判断文件在模型读过之后有没有被别人改过。
type stamp struct {
	mod  time.Time
	size int64
}

func NewWorkspace(dir, sessionsDir string, extra ...string) (*Workspace, error) {
	w := &Workspace{sessionsDir: sessionsDir, reads: map[string]map[string]stamp{}, current: map[string]string{}}
	for _, d := range append([]string{dir}, extra...) {
		abs, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		if fi, err := os.Stat(abs); err != nil {
			return nil, err
		} else if !fi.IsDir() {
			return nil, fmt.Errorf("%s is not a directory", abs)
		}
		w.dirs = append(w.dirs, abs)
	}
	return w, nil
}

// Loc 是工作区里的一个位置：落在哪个允许的目录里，以及在里面的相对路径。
type Loc struct{ Dir, Rel string }

func (l Loc) Abs() string { return filepath.Join(l.Dir, l.Rel) }

// Root 每次现开，不用管 os.Root 的生命周期；符号链接指到这个目录外会在用它时报错。
func (l Loc) Root() (*os.Root, error) { return os.OpenRoot(l.Dir) }

// Resolve 找出路径落在哪个允许的目录里；相对路径按工作目录解析。
func (w *Workspace) Resolve(p string) (Loc, error) {
	if p == "" {
		return Loc{}, fmt.Errorf("file_path is empty")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(w.dirs[0], p)
	}
	p = filepath.Clean(p)
	for _, d := range w.dirs {
		if rel, ok := within(d, p); ok {
			return Loc{Dir: d, Rel: rel}, nil
		}
	}
	if len(w.dirs) > 1 {
		return Loc{}, fmt.Errorf("%s is outside the working directory and the added directories", p)
	}
	return Loc{}, fmt.Errorf("%s is outside the working directory %s", p, w.dirs[0])
}

// ResolveFile 给 Read / Write / Edit 用：工作区外的路径也给出位置，碰不碰由审批规则问人决定。
func (w *Workspace) ResolveFile(p string) (Loc, error) {
	loc, err := w.Resolve(p)
	if err == nil || p == "" {
		return loc, err
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(w.dirs[0], p)
	}
	p = filepath.Clean(p)
	vol := filepath.VolumeName(p) + string(filepath.Separator)
	rel, err := filepath.Rel(vol, p)
	if err != nil {
		return Loc{}, err
	}
	return Loc{Dir: vol, Rel: rel}, nil
}

func within(dir, p string) (string, bool) {
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// SetHidden 在会话开始前设一次；nil 表示没有要藏的文件。
func (w *Workspace) SetHidden(fn func(abs string) bool) { w.hidden = fn }

// Hidden 报告一个文件是不是被 Read 的 deny 规则挡住。
func (w *Workspace) Hidden(abs string) bool { return w.hidden != nil && w.hidden(abs) }

// Dir 是工作目录的绝对路径。
func (w *Workspace) Dir() string { return w.dirs[0] }

// Display 是给模型看的路径：工作目录里的用相对路径，额外目录里的用绝对路径。
func (w *Workspace) Display(abs string) string {
	if rel, ok := within(w.dirs[0], abs); ok {
		return rel
	}
	return abs
}

func (w *Workspace) markRead(sessionID, abs string, fi os.FileInfo) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := w.reads[sessionID]
	if m == nil {
		m = map[string]stamp{}
		w.reads[sessionID] = m
	}
	m[abs] = stamp{mod: fi.ModTime(), size: fi.Size()}
}

func (w *Workspace) forget(sessionID, abs string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.reads[sessionID], abs)
}

// checkFresh 照 Claude Code：改已有文件前必须在本会话读过，且读过之后没被改过。
func (w *Workspace) checkFresh(sessionID, abs, shown string, fi os.FileInfo) error {
	w.mu.Lock()
	st, ok := w.reads[sessionID][abs]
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
