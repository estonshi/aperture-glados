package glados

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// uuidMap 按发送先后记内核 input id 和 App 消息 uuid 的对应，存在会话旁的 <id>.uuids.json：Metadata 不进会话文件，Resume 后回滚、分叉靠它（§8.6）。
type uuidMap struct {
	mu      sync.Mutex
	path    string
	entries []uuidEntry
}

type uuidEntry struct {
	Input   string `json:"input"`
	UUID    string `json:"uuid"`
	Dropped bool   `json:"dropped,omitempty"` // 没进对话（比如被 UserPromptSubmit hook 拦下），回滚、分叉时对话里没有它
}

// loadUUIDs 读会话自己的对应表；fork 出来的新会话还没有，先沿用源会话的，复制过来的输入 id 不变。
func loadUUIDs(dir, sessionID, from string) (*uuidMap, error) {
	m := &uuidMap{path: filepath.Join(dir, sessionID+".uuids.json")}
	paths := []string{m.path}
	if from != "" {
		paths = append(paths, filepath.Join(dir, from+".uuids.json"))
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &m.entries); err != nil {
			return nil, err
		}
		break
	}
	return m, nil
}

func (m *uuidMap) add(inputID, uuid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, uuidEntry{Input: inputID, UUID: uuid})
	return m.save()
}

// drop 记下这条输入没进对话。
func (m *uuidMap) drop(inputID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.entries, func(e uuidEntry) bool { return e.Input == inputID })
	if i < 0 {
		return nil
	}
	m.entries[i].Dropped = true
	return m.save()
}

func (m *uuidMap) save() error {
	b, err := json.Marshal(m.entries)
	if err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

func (m *uuidMap) uuid(inputID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.Input == inputID {
			return e.UUID, true
		}
	}
	return "", false
}

// find 找到对话该截在哪条输入，以及这条消息和它之后发的所有消息的 uuid（回滚要连这些消息改的文件一起退）；
// 这条没进对话就往后找第一条进了的，后面都没进时 inputID 为空，对话不用动。
func (m *uuidMap) find(uuid string) (inputID string, from []string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.entries, func(e uuidEntry) bool { return e.UUID == uuid })
	if i < 0 {
		return "", nil, false
	}
	for _, e := range m.entries[i:] {
		from = append(from, e.UUID)
		if inputID == "" && !e.Dropped {
			inputID = e.Input
		}
	}
	return inputID, from, true
}

// cut 丢掉这条消息和它之后的记录：对话退回去了，它们不会再出现。
func (m *uuidMap) cut(uuid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.entries, func(e uuidEntry) bool { return e.UUID == uuid })
	if i < 0 {
		return nil
	}
	m.entries = m.entries[:i]
	return m.save()
}

// next 是 uuid 后面那条消息的 uuid，uuid 为 nil 时是第一条；后面没有消息时回空串，找不到 uuid 时 ok 为 false。
func (m *uuidMap) next(uuid *string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := 0
	if uuid != nil {
		if i = slices.IndexFunc(m.entries, func(e uuidEntry) bool { return e.UUID == *uuid }); i < 0 {
			return "", false
		}
		i++
	}
	if i >= len(m.entries) {
		return "", true
	}
	return m.entries[i].UUID, true
}
