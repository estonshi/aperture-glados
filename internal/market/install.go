package market

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/core"
	"github.com/estonshi/aperture-glados/internal/perm"
)

// Result 是装、卸、更新一个插件的结果。
type Result struct {
	ID          string `json:"id"`
	Scope       string `json:"scope"`
	Version     string `json:"version,omitempty"`
	Commit      string `json:"gitCommitSha,omitempty"`
	InstallPath string `json:"installPath,omitempty"`
	Settings    string `json:"settings,omitempty"`
	Previous    string `json:"previousVersion,omitempty"`
	Unchanged   bool   `json:"unchanged,omitempty"` // 已经装了这一版，什么都没做
}

// installedDoc 是 installed_plugins.json v2；条目用 map 存，认不得的字段原样留着。
type installedDoc struct {
	Version int                         `json:"version"`
	Plugins map[string][]map[string]any `json:"plugins"`
}

func installedFile(cfg *config.Config) string {
	return filepath.Join(pluginsDir(cfg), "installed_plugins.json")
}

func readInstalled(cfg *config.Config) (installedDoc, error) {
	doc := installedDoc{Version: 2, Plugins: map[string][]map[string]any{}}
	raw, err := os.ReadFile(installedFile(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return doc, err
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return doc, fmt.Errorf("%s: %v", installedFile(cfg), err)
	}
	if doc.Plugins == nil {
		doc.Plugins = map[string][]map[string]any{}
	}
	doc.Version = 2
	return doc, nil
}

func str(rec map[string]any, key string) string { s, _ := rec[key].(string); return s }

// here 看一条安装记录是不是对当前项目生效：用户级的都算，项目级和本地级的要装给这个项目。
func here(cfg *config.Config, rec map[string]any) bool {
	switch str(rec, "scope") {
	case "project", "local":
		p := filepath.Clean(str(rec, "projectPath"))
		return p == cfg.ProjectRoot() || p == cfg.Workdir
	}
	return true
}

// pick 找 id 在当前项目里生效的安装记录；scope 为空时只有一条才算找到。
func pick(cfg *config.Config, doc installedDoc, id, scope string) (int, error) {
	var hits []int
	for i, rec := range doc.Plugins[id] {
		if here(cfg, rec) && (scope == "" || cmp.Or(str(rec, "scope"), "user") == scope) {
			hits = append(hits, i)
		}
	}
	switch len(hits) {
	case 0:
		if scope != "" {
			return -1, errf("not_found", "plugin %s is not installed at %s scope", id, scope)
		}
		return -1, errf("not_found", "plugin %s is not installed", id)
	case 1:
		return hits[0], nil
	}
	return -1, errf("ambiguous", "plugin %s is installed at more than one scope; pick one with -s", id)
}

func checkScope(scope string) error {
	switch scope {
	case "user", "project", "local":
		return nil
	}
	return errf("invalid", "unknown scope %q (want user, project or local)", scope)
}

// locate 把「名字」或「名字@市场」落到一个市场上；不写市场时要恰好一个市场里有这个名字。
func locate(cfg *config.Config, ref string) (string, Marketplace, plan, error) {
	name, mk, _ := strings.Cut(ref, "@")
	if !safeName.MatchString(name) {
		return "", Marketplace{}, plan{}, errf("invalid", "%q is not a plugin name", name)
	}
	markets, err := ListMarketplaces(cfg)
	if err != nil {
		return "", Marketplace{}, plan{}, err
	}
	var hits []Marketplace
	var plans []plan
	for _, m := range markets {
		if mk != "" && m.Name != mk {
			continue
		}
		p, err := find(m, name)
		if Code(err) == "not_found" {
			continue
		}
		if err != nil && mk != "" {
			return name, m, p, err
		}
		if err == nil {
			hits, plans = append(hits, m), append(plans, p)
		}
	}
	switch {
	case len(hits) == 1:
		return name, hits[0], plans[0], nil
	case len(hits) > 1:
		var ids []string
		for _, m := range hits {
			ids = append(ids, name+"@"+m.Name)
		}
		return name, Marketplace{}, plan{}, errf("ambiguous", "plugin %s is in more than one marketplace: %s", name, strings.Join(ids, ", "))
	case mk != "" && !hasMarket(markets, mk):
		return name, Marketplace{}, plan{}, errf("not_found", "marketplace %s is not added; add it with glados plugin marketplace add", mk)
	case mk != "":
		return name, Marketplace{}, plan{}, errf("not_found", "plugin %s is not in marketplace %s", name, mk)
	}
	return name, Marketplace{}, plan{}, errf("not_found", "no added marketplace has a plugin named %s", name)
}

func hasMarket(list []Marketplace, name string) bool {
	for _, m := range list {
		if m.Name == name {
			return true
		}
	}
	return false
}

// Install 从市场装一个插件到 scope（默认 user），并在那个范围的 settings 里打开；同一版已经装了就什么都不做。
func Install(ctx context.Context, cfg *config.Config, ref, scope string) (Result, error) {
	scope = cmp.Or(scope, "user")
	if err := checkScope(scope); err != nil {
		return Result{}, err
	}
	name, m, p, err := locate(cfg, ref)
	if err != nil {
		return Result{}, err
	}
	return install(ctx, cfg, name, m, p, scope)
}

func install(ctx context.Context, cfg *config.Config, name string, m Marketplace, p plan, scope string) (Result, error) {
	id := name + "@" + m.Name
	res := Result{ID: id, Scope: scope}
	cache := filepath.Join(pluginsDir(cfg), "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return res, err
	}
	stage, err := os.MkdirTemp(cache, ".install-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(stage)
	out := filepath.Join(stage, "plugin")
	if p.local != "" {
		if err := copyTree(p.local, out); err != nil {
			return res, err
		}
		if m.Source.Source != "directory" {
			res.Commit, _ = git(ctx, m.InstallLocation, "rev-parse", "HEAD")
		}
	} else {
		src := filepath.Join(stage, "src")
		if res.Commit, err = fetchRepo(ctx, src, p.url, p.ref, p.sha); err != nil {
			return res, err
		}
		dir := filepath.Join(src, filepath.FromSlash(p.sub))
		if r, err := filepath.Rel(src, dir); err != nil || strings.HasPrefix(r, "..") {
			return res, errf("invalid", "plugin %s points outside its repository", id)
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return res, errf("invalid", "plugin %s: %s is not in the repository", id, p.sub)
		}
		if err := copyTree(dir, out); err != nil {
			return res, err
		}
	}
	manifest := filepath.Join(out, ".claude-plugin", "plugin.json")
	if _, err := os.Stat(manifest); err != nil && p.manifest != nil {
		if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
			return res, err
		}
		if err := os.WriteFile(manifest, p.manifest, 0o644); err != nil {
			return res, err
		}
	}
	res.Version = cmp.Or(manifestVersion(manifest), p.version, short(res.Commit), "unknown")

	doc, err := readInstalled(cfg)
	if err != nil {
		return res, err
	}
	rec := map[string]any{"scope": scope}
	old := ""
	if i, err := pick(cfg, doc, id, scope); err == nil {
		rec = doc.Plugins[id][i]
		old, res.Previous = str(rec, "installPath"), str(rec, "version")
		if res.Previous == res.Version && str(rec, "gitCommitSha") == res.Commit && inCache(cache, old) && isDir(old) {
			res.InstallPath, res.Unchanged = old, true
			res.Settings, err = enable(cfg, id, scope)
			return res, err
		}
		doc.Plugins[id] = append(doc.Plugins[id][:i], doc.Plugins[id][i+1:]...)
	}
	res.InstallPath = filepath.Join(cache, m.Name, name, versionDir.ReplaceAllString(res.Version, "-"))
	if !inCache(cache, res.InstallPath) {
		return res, errf("invalid", "plugin %s would install outside the plugin cache", id)
	}
	if err := os.MkdirAll(filepath.Dir(res.InstallPath), 0o755); err != nil {
		return res, err
	}
	if err := os.RemoveAll(res.InstallPath); err != nil {
		return res, err
	}
	if err := os.Rename(out, res.InstallPath); err != nil {
		return res, err
	}
	stamp := now()
	rec["scope"], rec["installPath"], rec["version"], rec["lastUpdated"] = scope, res.InstallPath, res.Version, stamp
	if str(rec, "installedAt") == "" {
		rec["installedAt"] = stamp
	}
	setOrDrop(rec, "gitCommitSha", res.Commit)
	setOrDrop(rec, "directoryId", p.directory)
	if scope != "user" {
		rec["projectPath"] = cfg.ProjectRoot()
	}
	doc.Plugins[id] = append(doc.Plugins[id], rec)
	if err := writeJSON(installedFile(cfg), doc); err != nil {
		return res, err
	}
	if old != "" && old != res.InstallPath {
		dropCache(cfg, doc, old)
	}
	res.Settings, err = enable(cfg, id, scope)
	return res, err
}

var versionDir = regexp.MustCompile(`[^A-Za-z0-9._+-]`)

func manifestVersion(path string) string {
	var m struct {
		Version string `json:"version"`
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &m) != nil {
		return ""
	}
	return m.Version
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// inCache 报 p 是不是在插件缓存目录里：installed_plugins.json 是外部数据，里面的路径
// 不能指到缓存外面去装插件。
func inCache(cache, p string) bool {
	r, err := filepath.Rel(cache, p)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}

func setOrDrop(rec map[string]any, key, val string) {
	if val == "" {
		delete(rec, key)
		return
	}
	rec[key] = val
}

func enable(cfg *config.Config, id, scope string) (string, error) {
	path, err := core.SettingsFile(cfg, scope)
	if err != nil {
		return "", err
	}
	return path, perm.SetEnabledPlugin(path, id, true)
}

// dropCache 删掉没有记录再指向的缓存目录；只删 cache/ 下面的，别处的路径不碰。
func dropCache(cfg *config.Config, doc installedDoc, path string) {
	cache := filepath.Join(pluginsDir(cfg), "cache") + string(filepath.Separator)
	if !strings.HasPrefix(path, cache) {
		return
	}
	for _, recs := range doc.Plugins {
		for _, rec := range recs {
			if str(rec, "installPath") == path {
				return
			}
		}
	}
	_ = os.RemoveAll(path)
	for dir := filepath.Dir(path); strings.HasPrefix(dir, cache); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil { // 只删空了的 <市场>/<插件> 目录
			break
		}
	}
}

// Uninstall 卸掉 id 在当前项目里的一条安装记录，去掉对应 settings 里的开关；都卸完了才删插件数据，keepData 时留着。
func Uninstall(cfg *config.Config, id, scope string, keepData bool) (Result, error) {
	if scope != "" {
		if err := checkScope(scope); err != nil {
			return Result{}, err
		}
	}
	doc, err := readInstalled(cfg)
	if err != nil {
		return Result{}, err
	}
	i, err := pick(cfg, doc, id, scope)
	if err != nil {
		return Result{ID: id, Scope: scope}, err
	}
	rec := doc.Plugins[id][i]
	res := Result{ID: id, Scope: cmp.Or(str(rec, "scope"), "user"), Version: str(rec, "version"), InstallPath: str(rec, "installPath")}
	if err := drop(cfg, &doc, id, i, keepData); err != nil {
		return res, err
	}
	res.Settings, _ = settingsFor(cfg, rec)
	return res, nil
}

// drop 去掉一条安装记录和它的开关、没人用的缓存，最后一条去掉时连插件数据一起删。
func drop(cfg *config.Config, doc *installedDoc, id string, i int, keepData bool) error {
	rec := doc.Plugins[id][i]
	doc.Plugins[id] = append(doc.Plugins[id][:i], doc.Plugins[id][i+1:]...)
	if len(doc.Plugins[id]) == 0 {
		delete(doc.Plugins, id)
	}
	if err := writeJSON(installedFile(cfg), doc); err != nil {
		return err
	}
	if path, err := settingsFor(cfg, rec); err == nil {
		if err := perm.RemoveEnabledPlugin(path, id); err != nil {
			return err
		}
	}
	dropCache(cfg, *doc, str(rec, "installPath"))
	if _, left := doc.Plugins[id]; !left && !keepData {
		return os.RemoveAll(cfg.PluginDataDir(id))
	}
	return nil
}

// settingsFor 是一条安装记录的开关写在哪：装给别的项目的，按那个项目的路径算。
func settingsFor(cfg *config.Config, rec map[string]any) (string, error) {
	scope := cmp.Or(str(rec, "scope"), "user")
	if scope == "user" || here(cfg, rec) {
		return core.SettingsFile(cfg, scope)
	}
	name := map[string]string{"project": "settings.json", "local": "settings.local.json"}[scope]
	if name == "" {
		return "", errf("invalid", "unknown scope %q", scope)
	}
	return filepath.Join(str(rec, "projectPath"), ".glados", name), nil
}

// uninstallMarket 卸掉从一个市场装的所有插件，各项目的都算。
func uninstallMarket(cfg *config.Config, market string) ([]string, error) {
	doc, err := readInstalled(cfg)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id := range doc.Plugins {
		if strings.HasSuffix(id, "@"+market) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		for len(doc.Plugins[id]) > 0 {
			if err := drop(cfg, &doc, id, 0, false); err != nil {
				return ids, err
			}
		}
	}
	return ids, nil
}

// Update 把装好的插件更新到市场里的最新版：先更新它的市场，再按原来的范围重装。
func Update(ctx context.Context, cfg *config.Config, id, scope string) (Result, error) {
	if scope != "" {
		if err := checkScope(scope); err != nil {
			return Result{}, err
		}
	}
	doc, err := readInstalled(cfg)
	if err != nil {
		return Result{}, err
	}
	i, err := pick(cfg, doc, id, scope)
	if err != nil {
		return Result{ID: id}, err
	}
	scope = cmp.Or(str(doc.Plugins[id][i], "scope"), "user")
	name, mk, _ := strings.Cut(id, "@")
	if _, err := UpdateMarketplace(ctx, cfg, mk); err != nil {
		return Result{ID: id, Scope: scope}, err
	}
	_, m, p, err := locate(cfg, name+"@"+mk)
	if err != nil {
		return Result{ID: id, Scope: scope}, err
	}
	return install(ctx, cfg, name, m, p, scope)
}
