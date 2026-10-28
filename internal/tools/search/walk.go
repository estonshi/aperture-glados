// Package search 是 Glob / Grep，纯 Go 实现，不依赖机器上装 ripgrep。
package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/boyter/gocodewalker"

	"github.com/estonshi/aperture-glados/internal/tools/fs"
)

// resolveDir 找出 path 参数落在哪个允许的目录里，空串表示工作目录本身。
func resolveDir(ws *fs.Workspace, p string) (fs.Loc, error) {
	if p == "" {
		return fs.Loc{Dir: ws.Dir(), Rel: "."}, nil
	}
	return ws.Resolve(p)
}

// walk 按 .gitignore / .ignore 列出 loc 下的文件（绝对路径），含隐藏文件但不进版本库目录；fn 返回 false 就停。
func walk(ctx context.Context, loc fs.Loc, fn func(abs string) bool) error {
	queue := make(chan *gocodewalker.File, 256)
	w := gocodewalker.NewFileWalker(loc.Abs(), queue)
	w.IncludeHidden = true
	w.ExcludeDirectory = []string{".git", ".hg", ".svn"}
	done := make(chan error, 1)
	go func() { done <- w.Start() }()

	stopped := false
	for f := range queue {
		if stopped {
			continue // 把队列读空，walker 才能结束
		}
		if ctx.Err() != nil || !fn(f.Location) {
			stopped = true
			w.Terminate()
		}
	}
	err := <-done
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if stopped || errors.Is(err, gocodewalker.ErrTerminateWalk) {
		return nil
	}
	return err
}

func relTo(base, p string) string {
	if rel, err := filepath.Rel(base, p); err == nil {
		return rel
	}
	return p
}

// statDir 取 path 的状态；Glob 要求是目录，Grep 允许是文件，由调用方判断。
func statDir(loc fs.Loc, shown string) (os.FileInfo, error) {
	root, err := loc.Root()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fi, err := root.Stat(loc.Rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("path does not exist: %s", shown)
	}
	return fi, err
}
