package glados

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// uuidMap 记内核 input id → App 消息 uuid，存在会话旁的 <id>.uuids.json：Metadata 不进会话文件，Resume 后回滚、分叉靠它（§8.6）。
type uuidMap struct {
	mu      sync.Mutex
	path    string
	byInput map[string]string
}

// loadUUIDs 读会话自己的对应表；fork 出来的新会话还没有，先沿用源会话的，复制过来的输入 id 不变。
func loadUUIDs(dir, sessionID, from string) (*uuidMap, error) {
	m := &uuidMap{path: filepath.Join(dir, sessionID+".uuids.json"), byInput: map[string]string{}}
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
		if err := json.Unmarshal(b, &m.byInput); err != nil {
			return nil, err
		}
		break
	}
	return m, nil
}

func (m *uuidMap) add(inputID, uuid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byInput[inputID] = uuid
	b, err := json.Marshal(m.byInput)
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
	u, ok := m.byInput[inputID]
	return u, ok
}
