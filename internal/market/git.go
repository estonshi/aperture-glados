package market

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// git 跑一条 git 命令；关掉交互式登录，私有仓库要的凭据由用户自己的 git 配置给。
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(out.String()); msg != "" {
			lines := strings.Split(msg, "\n")
			return "", fmt.Errorf("git %s: %s", args[0], lines[len(lines)-1])
		}
		return "", fmt.Errorf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(out.String()), nil
}

var (
	refName   = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	commitSHA = regexp.MustCompile(`^[0-9a-fA-F]{40,64}$`)
)

// checkRef 把 ref 和 sha 当纯值：git 的选项和参数可以混排，市场条目里的名字不能有机会
// 变成 --upload-pack=… 这类参数。ref 只认普通分支/标签名，sha 只认完整的提交号。
func checkRef(ref, sha string) error {
	if ref != "" && (!refName.MatchString(ref) || strings.HasPrefix(ref, "-")) {
		return errf("invalid", "%q is not a usable git ref", ref)
	}
	if sha != "" && !commitSHA.MatchString(sha) {
		return errf("invalid", "%q is not a full commit sha", sha)
	}
	return nil
}

// fetchRepo 把仓库的一个提交拉到 dir：有 sha 就锁到那个提交，否则取 ref 或默认分支；返回拿到的提交。
func fetchRepo(ctx context.Context, dir, url, ref, sha string) (string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", errf("no_git", "git is not installed; it is needed to fetch marketplaces and plugins")
	}
	if err := checkRef(ref, sha); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if _, err := git(ctx, dir, "init", "-q"); err != nil {
		return "", err
	}
	if _, err := git(ctx, dir, "remote", "add", "origin", url); err != nil {
		return "", err
	}
	want := orHead(ref)
	if sha != "" {
		want = sha
	}
	if _, err := git(ctx, dir, "fetch", "-q", "--depth", "1", "origin", want); err != nil {
		if sha == "" {
			return "", err
		}
		// 有的服务器不让按 sha 浅拉，退回拉整个分支再找那个提交
		if _, err2 := git(ctx, dir, "fetch", "-q", "origin", orHead(ref)); err2 != nil {
			return "", err
		}
		want = sha
	} else {
		want = "FETCH_HEAD"
	}
	if _, err := git(ctx, dir, "checkout", "-q", want); err != nil {
		return "", err
	}
	return git(ctx, dir, "rev-parse", "HEAD")
}

// copyTree 把 src 复制到 dst，跳过 .git；符号链接照原样建。
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.Name() == ".git" && p != src {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		to := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(to, 0o755)
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, to)
		case info.Mode().IsRegular():
			return copyFile(p, to, info.Mode().Perm())
		}
		return nil
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
