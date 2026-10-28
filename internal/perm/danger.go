package perm

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// rules 模式的危险判断，从 App 的 providers/native/src/danger.ts 挪过来：命中就问人，没命中直接放行，不调模型。
// 原因是给审批卡上的人看的，所以沿用 App 的中文；改清单要先跟用户对（dev-docs/reminders.md 第 2 条）。

var bashDangers = []struct {
	re  *regexp.Regexp
	why string
}{
	{regexp.MustCompile(`(^|[\s;&|(])(sudo|doas)\s|(^|[\s;&|(])su(\s|$)`), "要提权（sudo）"},
	{regexp.MustCompile(`\b(curl|wget)\b[^;&]*\|\s*(sudo\s+)?(sh|bash|zsh|python3?|node|perl)\b`), "下载脚本直接执行"},
	{regexp.MustCompile(`\b(sh|bash|zsh)\s+<\(\s*(curl|wget)\b`), "下载脚本直接执行"},
	{regexp.MustCompile(`\bbase64\s+(-d|-D|--decode)\b[^;&]*\|\s*(sh|bash|zsh)\b|(^|[\s;&|(])eval\s`), "执行动态拼出来的命令"},
	{regexp.MustCompile(`\bgit\s+push\b`), "推送到远端"},
	{regexp.MustCompile(`\bgit\s+(reset\s+--hard|clean\s+-[a-zA-Z]*f|checkout\s+--\s|restore\s|branch\s+-D|stash\s+(drop|clear)|filter-branch|filter-repo|update-ref\s+-d)`), "丢弃改动或改写 git 历史"},
	{regexp.MustCompile(`\blaunchctl\s+(bootstrap|bootout|load|unload|enable|disable|kickstart|kill|remove|submit)\b`), "改系统后台服务"},
	{regexp.MustCompile(`\b(systemctl|service)\s+(start|stop|restart|enable|disable|mask)\b|(^|[\s;&|(])crontab\s`), "改系统后台服务或定时任务"},
	{regexp.MustCompile(`(^|[\s;&|(])(shutdown|reboot|halt|diskutil|mkfs(\.\w+)?|fdisk|csrutil|spctl|tccutil|nvram|pmset)\b|\bdd\b[^;&|]*\bof=`), "系统级操作"},
	{regexp.MustCompile(`(^|[\s;&|(])(kill|killall|pkill)\s`), "结束进程"},
	// 只拦递归、所有人可写、setuid/setgid；755、700、+x 这种日常改法不问（App 10-21 定的放宽）。
	{regexp.MustCompile(`\bchmod\s+(-[a-zA-Z]*R|(-[a-zA-Z]+\s+)*([0-7]?[0-7]{2}[2367]|[1-7][0-7]{3})\b|(-[a-zA-Z]+\s+)*[ugoa,+=rwxXst-]*([ao][ugoa]*[+=][rwxXt]*w|[+=][rwxXt]*s))|(^|[\s;&|(])chown\s`), "改文件权限或属主"},
	{regexp.MustCompile(`\bdefaults\s+(write|delete)\b|\bscutil\s+--set\b|\bnetworksetup\s+-set`), "改系统设置"},
	{regexp.MustCompile(`(^|[\s;&|(])osascript\b`), "执行 AppleScript"},
	{regexp.MustCompile(`\b(npm|pnpm|yarn)\s+publish\b|\bdocker\s+push\b|\bterraform\s+(apply|destroy)\b|\bkubectl\s+(delete|apply|drain|replace|scale)\b|\bhelm\s+(install|upgrade|uninstall)\b`), "发布或改线上环境"},
}

// sensitivePaths 被改了会影响登录、凭据或整个系统，往这写就问。
var sensitivePaths = []*regexp.Regexp{
	regexp.MustCompile(`(^|/)\.ssh(/|$)`), regexp.MustCompile(`(^|/)\.aws(/|$)`), regexp.MustCompile(`(^|/)\.gnupg(/|$)`),
	regexp.MustCompile(`(^|/)\.(zshrc|zprofile|bashrc|bash_profile|profile)$`),
	regexp.MustCompile(`(^|/)LaunchAgents(/|$)`), regexp.MustCompile(`(^|/)LaunchDaemons(/|$)`),
	regexp.MustCompile(`^/(etc|usr|System|Library|bin|sbin|private/etc)(/|$)`),
}

// copyCmds 的最后一个参数是写入的落点。
var copyCmds = []string{"cp", "mv", "ln", "install", "rsync"}

// Danger 判断一次调用在 rules 模式下要不要问人；返回空串表示直接放行。roots 是工作目录和 --add-dir 的目录，第一个是工作目录。
func Danger(tool string, input map[string]any, roots []string) string {
	switch tool {
	case "Bash", "BashOutput":
		cmd, _ := input["command"].(string)
		if cmd == "" {
			return ""
		}
		return bashDanger(cmd, roots)
	case "Write", "Edit":
		file, _ := input["file_path"].(string)
		if file == "" {
			return ""
		}
		return writeDanger(file, roots, "改工作目录外的文件")
	}
	return ""
}

func bashDanger(cmd string, roots []string) string {
	p := splitCommand(cmd)
	if !p.ok {
		return "命令解析不了"
	}
	// 整串照 App 的正则查一遍，再逐个查去掉引号的简单命令，"sudo" 这种写法也认得出来。
	for _, d := range bashDangers {
		if d.re.MatchString(cmd) || slices.ContainsFunc(p.simple, d.re.MatchString) {
			return d.why
		}
	}
	for _, t := range writeTargets(cmd) {
		if why := writeDanger(t, roots, "写工作目录外的文件"); why != "" {
			return why
		}
	}
	return ""
}

func writeDanger(file string, roots []string, outside string) string {
	abs := absolute(file, roots)
	for _, re := range sensitivePaths {
		if re.MatchString(abs) {
			return "改登录配置、凭据或系统目录"
		}
	}
	for _, r := range writable(roots) {
		if _, ok := withinDir(r, abs); ok {
			return ""
		}
	}
	return outside
}

// writeTargets 找出命令写入的落点：输出重定向、tee 的参数、cp/mv 这类命令的最后一个参数。
func writeTargets(cmd string) []string {
	f, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return nil
	}
	var out []string
	syntax.Walk(f, func(n syntax.Node) bool {
		switch v := n.(type) {
		case *syntax.Redirect:
			switch v.Op {
			case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.RdrClob:
				if v.Word != nil {
					out = append(out, wordText(cmd, v.Word))
				}
			}
		case *syntax.CallExpr:
			if len(v.Args) < 2 {
				return true
			}
			args := make([]string, len(v.Args))
			for i, w := range v.Args {
				args[i] = wordText(cmd, w)
			}
			switch name := filepath.Base(args[0]); {
			case name == "tee":
				for _, a := range args[1:] {
					if !strings.HasPrefix(a, "-") {
						out = append(out, a)
					}
				}
			case slices.Contains(copyCmds, name) && len(args) >= 3:
				out = append(out, args[len(args)-1])
			}
		}
		return true
	})
	return out
}

// writable 是 rules 模式下随便写的地方：工作区、临时目录、/dev/null，还有废纸篓——删文件被拦后提示的就是移进去，不能再问人。
func writable(roots []string) []string {
	out := slices.Clone(roots)
	out = append(out, os.TempDir(), "/tmp", "/private/tmp", "/var/folders", "/private/var/folders", "/dev")
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".Trash"), filepath.Join(home, ".local", "share", "Trash"))
	}
	return out
}

func absolute(p string, roots []string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if p == "~" || p == "$HOME" {
			p = home
		} else if rest, ok := strings.CutPrefix(p, "~/"); ok {
			p = filepath.Join(home, rest)
		} else if rest, ok := strings.CutPrefix(p, "$HOME/"); ok {
			p = filepath.Join(home, rest)
		}
	}
	if !filepath.IsAbs(p) && len(roots) > 0 {
		p = filepath.Join(roots[0], p)
	}
	return filepath.Clean(p)
}

func withinDir(dir, p string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(dir), p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

// deleteCmds 在 rules 模式下直接拒绝，提示移到废纸篓；前面套 xargs、sudo 这类壳也认（dev-docs/reminders.md 第 2 条）。
var deleteCmds = []string{"rm", "rmdir", "unlink", "shred"}

var wrappers = []string{"xargs", "sudo", "doas", "env", "nohup", "time", "nice", "command", "builtin", "exec", "timeout"}

// deletes 判断命令里有没有直接删文件：rm 一族、find 的 -delete 或 -exec rm。
// 解析失败不在这里拦（拒绝理由会说成删文件），交给 Danger 判成「命令解析不了」去问人。
func deletes(cmd string) bool {
	p := splitCommand(cmd)
	if !p.ok {
		return false
	}
	for _, s := range p.simple {
		words := strings.Fields(s)
		if len(words) == 0 {
			continue
		}
		name := filepath.Base(words[0])
		if slices.Contains(deleteCmds, name) {
			return true
		}
		if slices.Contains(wrappers, name) && slices.ContainsFunc(words[1:], func(w string) bool { return slices.Contains(deleteCmds, filepath.Base(w)) }) {
			return true
		}
		if name == "find" {
			for i, w := range words {
				if w == "-delete" {
					return true
				}
				if (w == "-exec" || w == "-execdir" || w == "-ok" || w == "-okdir") && i+1 < len(words) && slices.Contains(deleteCmds, filepath.Base(words[i+1])) {
					return true
				}
			}
		}
	}
	return false
}
