package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/estonshi/aperture-potatos/kernel"
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// Manager 管每个会话的长驻 shell 和每次调用的输出文件；会话结束时由 session_end 钩子关掉它的 shell。
type Manager struct {
	workdir string
	extra   []string // --add-dir 的额外目录：cd 进去不算出了工作区
	tmpDir  string

	Env []string // 加在进程环境后面，比如插件的 bin/ 照 CC 进 PATH

	mu      sync.Mutex
	shells  map[string]*shell  // 会话 id → 当前的前台 shell
	outputs map[string]*output // 调用 id → 输出文件，BashOutput 靠它读后台命令
}

// output 记着 BashOutput 读到哪儿了，以及命令结束时的退出码。
type output struct {
	path     string
	offset   int64
	done     bool
	exitCode int
}

func NewManager(workdir string, extra ...string) *Manager {
	return &Manager{
		workdir: workdir,
		extra:   extra,
		tmpDir:  filepath.Join(os.TempDir(), fmt.Sprintf("glados-%d", os.Getuid())),
		shells:  map[string]*shell{},
		outputs: map[string]*output{},
	}
}

// files 给这次调用准备命令文件和输出文件，放在 <tmp>/glados-<uid>/<session>/ 下。
func (m *Manager) files(sessionID, callID, command string) (cmdFile, outFile string, err error) {
	dir := filepath.Join(m.tmpDir, unsafeName.ReplaceAllString(sessionID, "_"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	base := filepath.Join(dir, unsafeName.ReplaceAllString(callID, "_"))
	cmdFile, outFile = base+".cmd", base+".output"
	if err := os.WriteFile(cmdFile, []byte(command), 0o600); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(outFile, nil, 0o600); err != nil {
		return "", "", err
	}
	m.mu.Lock()
	m.outputs[callID] = &output{path: outFile}
	m.mu.Unlock()
	return cmdFile, outFile, nil
}

func (m *Manager) finish(callID string, exitCode int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o := m.outputs[callID]; o != nil {
		o.done, o.exitCode = true, exitCode
	}
}

// acquire 拿到这个会话可用的前台 shell 并占住它；note 非空时要告诉模型 shell 换过了。
func (m *Manager) acquire(sessionID string) (sh *shell, note string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.shells[sessionID]
	if cur != nil && cur.alive() && cur.busy.TryLock() {
		return cur, "", nil
	}
	dir := m.workdir
	switch {
	case cur == nil:
	case !cur.alive():
		dir = cur.dir()
		note = "The shell was restarted, so variables exported by earlier commands are no longer set."
	default: // 上一条命令被挪到后台，还占着这个 shell
		dir = cur.dir()
		cur.mu.Lock()
		cur.retired = true
		cur.mu.Unlock()
		note = "Started a new shell because the previous one is still running a command in the background; variables exported earlier are not set here."
	}
	if !m.inside(dir) {
		dir = m.workdir
	}
	sh, err = startShell(dir, m.Env)
	if err != nil {
		return nil, "", err
	}
	sh.busy.Lock()
	m.shells[sessionID] = sh
	return sh, note, nil
}

func (m *Manager) release(sh *shell) {
	sh.mu.Lock()
	retired := sh.retired
	sh.mu.Unlock()
	if retired {
		sh.close()
	}
	sh.busy.Unlock()
}

// shellDir 是后台命令的起始目录：会话前台 shell 当前所在的目录。
func (m *Manager) shellDir(sessionID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sh := m.shells[sessionID]; sh != nil {
		if d := sh.dir(); m.inside(d) {
			return d
		}
	}
	return m.workdir
}

// inside 两边都解开符号链接再比，macOS 的 /var 和 /private/var 是同一处。
func (m *Manager) inside(dir string) bool {
	d := realPath(dir)
	for _, base := range append([]string{m.workdir}, m.extra...) {
		if within(realPath(base), d) {
			return true
		}
	}
	return false
}

func within(base, dir string) bool {
	rel, err := filepath.Rel(base, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// closeSession 在会话结束时关掉它的 shell。
func (m *Manager) closeSession(sessionID string) {
	m.mu.Lock()
	sh := m.shells[sessionID]
	delete(m.shells, sessionID)
	m.mu.Unlock()
	if sh != nil {
		sh.close()
	}
}

// SessionEndHook 注册到 agent 上，会话关闭时关掉它的长驻 shell。
func (m *Manager) SessionEndHook() kernel.Option {
	return kernel.WithHook(kernel.SessionEnd, "shell", func(ctx context.Context, in kernel.SessionEndInput) (kernel.SessionEndOutput, error) {
		m.closeSession(in.SessionID)
		return kernel.SessionEndOutput{}, nil
	})
}
