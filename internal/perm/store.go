package perm

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

func readAllow(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rules []string
	return rules, json.Unmarshal(b, &rules)
}

// writeJSON 先写临时文件再改名，写到一半崩了也不会留下半截文件。
func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
