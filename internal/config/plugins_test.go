package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 安装清单里的 installPath 只认 plugins/cache 里的目录：指到缓存外面的（绝对路径或 ../）
// 都不加载，免得一份被改过的清单让会话从任意目录读 hook 和 MCP。
func TestInstalledPluginsStayInCache(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(Flags{Workdir: dir, ConfigDir: dir}, envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	doc := map[string]any{"version": 2, "plugins": map[string]any{
		"ok@m":     []any{map[string]any{"scope": "user", "installPath": filepath.Join(dir, "plugins", "cache", "m", "ok", "1.0.0")}},
		"rel@m":    []any{map[string]any{"scope": "user", "installPath": "cache/m/rel/1.0.0"}},
		"abs@m":    []any{map[string]any{"scope": "user", "installPath": filepath.Join(outside, "evil")}},
		"dotdot@m": []any{map[string]any{"scope": "user", "installPath": "../../outside"}},
	}}
	raw, _ := json.Marshal(doc)
	path := filepath.Join(dir, "plugins", "installed_plugins.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	refs, warnings := cfg.PluginRefs()
	var ids []string
	for _, r := range refs {
		ids = append(ids, r.ID)
	}
	if strings.Join(ids, ",") != "ok@m,rel@m" {
		t.Errorf("refs %v (warnings %v)", ids, warnings)
	}
	if len(warnings) != 2 || !strings.Contains(warnings[0], "abs@m") || !strings.Contains(warnings[1], "dotdot@m") {
		t.Errorf("warnings %v", warnings)
	}
}
