//go:build !unix

package shell

import "syscall"

// supported 为 false 时 Bash 直接报不支持；Windows 要换成 Git Bash 加 Job Object 杀进程树，见 dev-docs/reminders.md。
const supported = false

func groupAttr() *syscall.SysProcAttr { return nil }

func killGroup(int) {}
