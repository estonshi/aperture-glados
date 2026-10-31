// Package shell 是 Bash / BashOutput / KillShell：前台命令跑在每个会话一个的长驻 bash 里，后台命令各起一个进程（dev-docs/05-tools.md §5.3）。
package shell

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const killGrace = 2 * time.Second

// envFileLine 让 App 写的项目环境脚本（CLAUDE_ENV_FILE）在每条命令前生效。
const envFileLine = `[ -n "$CLAUDE_ENV_FILE" ] && [ -f "$CLAUDE_ENV_FILE" ] && . "$CLAUDE_ENV_FILE" >/dev/null 2>&1`

// shell 是一个长驻 bash；命令输出写文件，stdout 管道只用来收结束标记，命令自己的输出伪造不了它。
type shell struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines *bufio.Reader

	busy    sync.Mutex // 一条命令跑完才放开；被挪到后台的命令会一直占着
	mu      sync.Mutex
	cwd     string
	dead    bool
	retired bool // 已有替身，手上的命令跑完就关掉
}

func startShell(cwd string, env []string) (*shell, error) {
	cmd := exec.Command(bashPath(), "--noprofile", "--norc")
	cmd.Dir = cwd
	cmd.Env = append(append(os.Environ(), "PWD="+cwd), env...) // 不给 PWD，bash 会用解开符号链接的路径，和工作目录对不上
	cmd.SysProcAttr = groupAttr()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	sh := &shell{cmd: cmd, stdin: stdin, lines: bufio.NewReader(stdout), cwd: cwd}
	go func() { _ = cmd.Wait() }()
	return sh, nil
}

func bashPath() string {
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "/bin/bash"
}

type runResult struct {
	exitCode int
	cwd      string
	timedOut bool
	killed   bool // 超时或被打断，shell 已被杀掉
}

// run 执行 cmdFile 里的命令，输出写到 outFile；ctx 取消或超时就杀掉整个进程组，这个 shell 随之作废。
func (sh *shell) run(ctx context.Context, cmdFile, outFile string, timeout time.Duration) (runResult, error) {
	marker := newMarker()
	script := envFileLine + "\n" +
		fmt.Sprintf("eval \"$(cat %s)\" >%s 2>&1 </dev/null\n", quote(cmdFile), quote(outFile)) +
		fmt.Sprintf("printf '\\n%%s %%d %%s\\n' %s \"$?\" \"$PWD\"\n", marker)
	if _, err := io.WriteString(sh.stdin, script); err != nil {
		sh.markDead()
		return runResult{}, fmt.Errorf("the shell is gone: %w", err)
	}

	done := make(chan runResult, 1)
	go func() {
		for {
			line, err := sh.lines.ReadString('\n')
			if rest, ok := strings.CutPrefix(line, marker+" "); ok {
				code, cwd, _ := strings.Cut(strings.TrimSuffix(rest, "\n"), " ")
				n, _ := strconv.Atoi(code)
				done <- runResult{exitCode: n, cwd: cwd}
				return
			}
			if err != nil {
				done <- runResult{exitCode: -1, killed: true} // 命令里 exit 了，shell 已退出
				return
			}
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.killed {
			sh.markDead()
			return r, nil
		}
		sh.mu.Lock()
		sh.cwd = r.cwd
		sh.mu.Unlock()
		return r, nil
	case <-timer.C:
		sh.kill()
		return runResult{exitCode: -1, timedOut: true, killed: true}, nil
	case <-ctx.Done():
		sh.kill()
		return runResult{exitCode: -1, killed: true}, nil
	}
}

func (sh *shell) kill() {
	killGroup(sh.cmd.Process.Pid)
	sh.markDead()
}

func (sh *shell) markDead() {
	sh.mu.Lock()
	sh.dead = true
	sh.mu.Unlock()
	_ = sh.stdin.Close()
}

func (sh *shell) alive() bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return !sh.dead
}

func (sh *shell) dir() string {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.cwd
}

// cd 把 shell 拉回工作目录，不等结果：下一条命令的结束标记在它之后。
func (sh *shell) cd(dir string) {
	if _, err := io.WriteString(sh.stdin, "cd -- "+quote(dir)+"\n"); err != nil {
		sh.markDead()
		return
	}
	sh.mu.Lock()
	sh.cwd = dir
	sh.mu.Unlock()
}

func (sh *shell) close() {
	killGroup(sh.cmd.Process.Pid)
	sh.markDead()
}

// runDetached 是后台命令：单独起一个 bash，跑在 dir 里，不碰会话的长驻 shell。
func runDetached(ctx context.Context, dir, cmdFile, outFile string, env []string) (int, error) {
	out, err := os.OpenFile(outFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return -1, err
	}
	defer out.Close()
	cmd := exec.Command(bashPath(), "--noprofile", "--norc", "-c", envFileLine+"\neval \"$(cat "+quote(cmdFile)+")\"")
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "PWD="+dir), env...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = groupAttr()
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		return 0, err
	case <-ctx.Done():
		killGroup(cmd.Process.Pid)
		<-waited
		return -1, ctx.Err()
	}
}

func newMarker() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "__GLADOS_DONE_" + hex.EncodeToString(b)
}

// quote 用单引号包住，里面的单引号按 shell 的写法转义。
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
