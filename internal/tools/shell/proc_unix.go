//go:build unix

package shell

import (
	"syscall"
	"time"
)

const supported = true

// groupAttr 让 shell 自成进程组，超时和打断时能连它起的子进程一起杀掉。
func groupAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

// killGroup 先 SIGINT 让命令有机会收尾，宽限期后 SIGKILL。
func killGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGINT)
	go func() {
		time.Sleep(killGrace)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}()
}
