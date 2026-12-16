package fs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/estonshi/aperture-potatos/kernel"
)

// 快照存在 <sessions_dir>/<session_id>.files/<message_uuid>/，跟着会话文件一起清理（dev-docs/05-tools.md §5.7）。

type snapshotIndex struct {
	Files []snapshotEntry `json:"files"`
}

type snapshotEntry struct {
	Path    string `json:"path"`           // 绝对路径，额外目录里的文件也记得清
	Existed bool   `json:"existed"`        // false 表示改之前文件不存在，回滚时删掉
	Blob    string `json:"blob,omitempty"` // 同目录下存原内容的文件名
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

func (w *Workspace) groupDir(sessionID, group string) string {
	return filepath.Join(w.sessionsDir, unsafeName.ReplaceAllString(sessionID, "_")+".files", unsafeName.ReplaceAllString(group, "_"))
}

// snapshot 在改 loc 之前调用；同一条消息里同一文件只留第一次改之前的版本，找不到消息 uuid 时不记。
func (w *Workspace) snapshot(root *os.Root, tc *kernel.ToolContext, loc Loc) error {
	sessionID, group := w.snapshotTarget(tc)
	if group == "" || w.sessionsDir == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	dir := w.groupDir(sessionID, group)
	idx, err := readIndex(dir)
	if err != nil {
		return err
	}
	for _, e := range idx.Files {
		if e.Path == loc.Abs() {
			return nil
		}
	}
	e := snapshotEntry{Path: loc.Abs()}
	data, err := root.ReadFile(loc.Rel)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		e.Existed, e.Blob = true, strconv.Itoa(len(idx.Files))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if e.Existed {
		if err := os.WriteFile(filepath.Join(dir, e.Blob), data, 0o600); err != nil {
			return err
		}
	}
	idx.Files = append(idx.Files, e)
	b, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "index.json"), b, 0o600)
}

func readIndex(dir string) (snapshotIndex, error) {
	var idx snapshotIndex
	b, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil {
		return idx, err
	}
	return idx, json.Unmarshal(b, &idx)
}

// RevertReport 是 App 的 rewind 要的 files / insertions / deletions。
type RevertReport struct {
	Files      []string `json:"files"`
	Insertions int      `json:"insertions"`
	Deletions  int      `json:"deletions"`
}

// Revert 把文件退回到 groups[0] 那条消息之前；groups 是要退掉的消息，按时间先后排。Bash 改的文件不在快照里。
func (w *Workspace) Revert(sessionID string, groups []string, dryRun bool) (RevertReport, error) {
	var rep RevertReport
	type target struct {
		entry snapshotEntry
		dir   string
	}
	var order []string
	targets := map[string]target{}
	for _, g := range groups {
		dir := w.groupDir(sessionID, g)
		idx, err := readIndex(dir)
		if err != nil {
			return rep, fmt.Errorf("snapshot %s: %w", g, err)
		}
		for _, e := range idx.Files {
			if _, seen := targets[e.Path]; !seen {
				targets[e.Path] = target{e, dir}
				order = append(order, e.Path)
			}
		}
	}

	for _, abs := range order {
		if err := w.revertOne(sessionID, abs, targets[abs].entry, targets[abs].dir, dryRun, &rep); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// revertOne 把一个文件退回快照里的样子；路径重新过一遍 ResolveFile，工作区外问过人改的文件也一起退回。
func (w *Workspace) revertOne(sessionID, abs string, e snapshotEntry, dir string, dryRun bool, rep *RevertReport) error {
	loc, err := w.ResolveFile(abs)
	if err != nil {
		return err
	}
	root, err := loc.Root()
	if err != nil {
		return err
	}
	defer root.Close()
	var want []byte
	if e.Existed {
		if want, err = os.ReadFile(filepath.Join(dir, e.Blob)); err != nil {
			return err
		}
	}
	cur, err := root.ReadFile(loc.Rel)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if exists == e.Existed && string(cur) == string(want) {
		return nil
	}
	ins, del := lineChanges(string(cur), string(want))
	rep.Files = append(rep.Files, w.Display(abs))
	rep.Insertions += ins
	rep.Deletions += del
	if dryRun {
		return nil
	}
	if e.Existed {
		if err := root.MkdirAll(filepath.Dir(loc.Rel), 0o755); err != nil {
			return err
		}
		if err := root.WriteFile(loc.Rel, want, 0o644); err != nil {
			return err
		}
	} else if exists {
		if err := root.Remove(loc.Rel); err != nil {
			return err
		}
	}
	w.forget(sessionID, abs)
	return nil
}

// lineChanges 按行的多重集合计数，行被挪动时会多算，给回滚提示用够了。
// countChange 记下一次写文件的增删行数。
func (w *Workspace) countChange(from, to string) {
	ins, del := lineChanges(from, to)
	w.mu.Lock()
	w.added, w.removed = w.added+ins, w.removed+del
	w.mu.Unlock()
}

// CodeChanges 是这个进程里 Edit、Write 累计增加和删除的行数。
func (w *Workspace) CodeChanges() (added, removed int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.added, w.removed
}

func lineChanges(from, to string) (ins, del int) {
	count := map[string]int{}
	for _, l := range splitLines(from) {
		count[l]--
	}
	for _, l := range splitLines(to) {
		count[l]++
	}
	for _, n := range count {
		if n > 0 {
			ins += n
		} else {
			del -= n
		}
	}
	return ins, del
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}
