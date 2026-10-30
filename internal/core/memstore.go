package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/estonshi/aperture-potatos/ext/memory"
	"github.com/estonshi/aperture-potatos/kernel"

	"github.com/estonshi/aperture-glados/internal/config"
)

// memStore 存长期记忆，一条一个 Markdown 文件，提交进 git 不容易冲突：不带项目标签的在 <配置目录>/memory/，带的在 <项目根>/.glados/memory/（dev-docs/reminders.md 第 17 条）。
type memStore struct {
	mu      sync.Mutex
	global  string
	project string
	tag     string // 项目标签就是项目根路径，模型存记忆时照抄
}

func newMemStore(cfg *config.Config) *memStore {
	return &memStore{
		global:  filepath.Join(cfg.ConfigDir, "memory"),
		project: filepath.Join(cfg.ProjectRoot(), ".glados", "memory"),
		tag:     cfg.ProjectRoot(),
	}
}

// scope 只有项目标签：glados 一个人用，用户标签一直空着。
func (m *memStore) scope(s *kernel.Session) memory.Scope {
	info := s.Info()
	return memory.Scope{Project: m.tag, Agent: info.Agent, Session: info.SessionID}
}

func (m *memStore) List(context.Context, memory.Scope) ([]memory.Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list()
}

func (m *memStore) list() ([]memory.Item, error) {
	var out []memory.Item
	for _, dir := range []string{m.global, m.project} {
		names, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range names {
			id, ok := strings.CutSuffix(e.Name(), ".md")
			if !ok || e.IsDir() {
				continue
			}
			it, err := readMemory(filepath.Join(dir, e.Name()))
			if err != nil {
				continue // 手改坏的一条不拖累别的
			}
			it.ID = id
			if dir == m.project {
				it.Project = m.tag
			}
			out = append(out, it)
		}
	}
	slices.SortStableFunc(out, func(a, b memory.Item) int { return a.Timestamp.Compare(b.Timestamp) })
	return out, nil
}

// Apply 先把所有改动在内存里算好、检查完，再落盘。
func (m *memStore) Apply(_ context.Context, scope memory.Scope, changes []memory.Change) ([]memory.Change, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items, err := m.list()
	if err != nil {
		return nil, err
	}
	byID := map[string]memory.Item{}
	for _, it := range items {
		byID[it.ID] = it
	}
	var writes, removes []memory.Item
	done := slices.Clone(changes)
	for i, c := range done {
		if c.User != nil && *c.User != "" {
			return nil, fmt.Errorf("memory: no user tags here")
		}
		if c.Project != nil && *c.Project != "" && *c.Project != m.tag {
			return nil, fmt.Errorf("memory: project %q is not this project", *c.Project)
		}
		switch c.Op {
		case "add":
			it := memory.Item{ID: newMemoryID(byID), Content: deref(c.Content), Project: deref(c.Project), Author: scope.Session, Timestamp: time.Now().UTC()}
			byID[it.ID] = it
			done[i].ID = it.ID
			writes = append(writes, it)
		case "update":
			old, ok := byID[c.ID]
			if !ok {
				return nil, memory.ErrNotFound
			}
			it := old
			if c.Content != nil {
				it.Content = *c.Content
			}
			if c.Project != nil {
				it.Project = *c.Project
			}
			if it.Project != old.Project {
				removes = append(removes, old)
			}
			byID[c.ID] = it
			writes = append(writes, it)
		case "delete":
			old, ok := byID[c.ID]
			if !ok {
				return nil, memory.ErrNotFound
			}
			delete(byID, c.ID)
			removes = append(removes, old)
		default:
			return nil, fmt.Errorf("memory: unknown op %q", c.Op)
		}
	}
	for _, it := range removes {
		if err := os.Remove(m.path(it)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	for _, it := range writes {
		if cur, kept := byID[it.ID]; kept {
			if err := writeMemory(m.path(cur), cur); err != nil {
				return nil, err
			}
		}
	}
	return done, nil
}

func (m *memStore) path(it memory.Item) string {
	dir := m.global
	if it.Project != "" {
		dir = m.project
	}
	return filepath.Join(dir, it.ID+".md")
}

func newMemoryID(taken map[string]memory.Item) string {
	for {
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		if id := hex.EncodeToString(b); taken[id].ID == "" {
			return id
		}
	}
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// 文件格式：开头一段 created / author，后面是这条记忆的正文。
func writeMemory(path string, it memory.Item) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	body := fmt.Sprintf("---\ncreated: %s\nauthor: %s\n---\n%s\n", it.Timestamp.Format(time.RFC3339), it.Author, strings.TrimSpace(it.Content))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readMemory(path string) (memory.Item, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return memory.Item{}, err
	}
	var it memory.Item
	s := string(b)
	if rest, ok := strings.CutPrefix(s, "---\n"); ok {
		if head, body, ok := strings.Cut(rest, "\n---\n"); ok {
			for _, line := range strings.Split(head, "\n") {
				k, v, _ := strings.Cut(line, ":")
				switch v = strings.TrimSpace(v); k {
				case "created":
					it.Timestamp, _ = time.Parse(time.RFC3339, v)
				case "author":
					it.Author = v
				}
			}
			s = body
		}
	}
	if it.Content = strings.TrimSpace(s); it.Content == "" {
		return it, errors.New("empty memory")
	}
	if it.Timestamp.IsZero() {
		if st, err := os.Stat(path); err == nil {
			it.Timestamp = st.ModTime().UTC()
		}
	}
	return it, nil
}
