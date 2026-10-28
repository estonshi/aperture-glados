// Package fs 是 Read / Write / Edit，读写都经 os.Root，越界路径和指向外面的符号链接在这里被挡住（dev-docs/06-permissions.md §6.2.1）。
package fs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Workspace 是工具能碰的目录；--add-dir 的额外目录在 M3 加。
type Workspace struct {
	dir string
}

func NewWorkspace(dir string) (*Workspace, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(abs); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", abs)
	}
	return &Workspace{dir: abs}, nil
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

// Open 每次现开 os.Root，不用管它的生命周期；符号链接指到工作目录外会在这里报错。
func (w *Workspace) Open(rel string) (*os.File, error) {
	return os.OpenInRoot(w.dir, rel)
}
