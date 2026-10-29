package perm

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

// UserRules 读配置目录 settings.json 的 permissions.allow / deny / ask，和 Claude Code 的用户设置一样；文件不在就都是空。
func UserRules(path string) (allow, deny, ask []string, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, nil
	}
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil, nil, err
	}
	s, err := parseSettings(path, raw)
	if err != nil {
		return nil, nil, nil, err
	}
	return s.Permissions.Allow, s.Permissions.Deny, s.Permissions.Ask, nil
}

// AddAllow 把「以后都允许」的规则串并进 settings.json 的 permissions.allow，文件里别的字段原样保留。
func AddAllow(path string, rules []string) error {
	fileMu.Lock()
	defer fileMu.Unlock()
	doc := map[string]any{}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case len(bytes.TrimSpace(raw)) > 0:
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err // 读不懂就不写，免得把用户的文件覆盖掉
		}
	}
	perms, _ := doc["permissions"].(map[string]any)
	if perms == nil {
		perms = map[string]any{}
	}
	allow, _ := perms["allow"].([]any)
	for _, r := range rules {
		if !slices.Contains(allow, any(r)) {
			allow = append(allow, r)
		}
	}
	perms["allow"], doc["permissions"] = allow, perms
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
