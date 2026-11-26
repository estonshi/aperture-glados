// Package market 是插件市场和插件安装：glados plugin marketplace / install / uninstall / update 用的（dev-docs/07-cli.md §7.4）。
// 目录和文件的样子照 CC（known_marketplaces.json、marketplaces/、cache/、installed_plugins.json v2），装完由 config.PluginRefs 照常读。
package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
)

// DirectoryName 是 Anthropic 在线插件目录当作市场时的名字，和 CC 的叫法一样。
const DirectoryName = "anthropic-plugin-directory"

// Error 带一个给 App 判断用的错误码。
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func errf(code, format string, args ...any) error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Code 取错误码，不是 *Error 的算 error。
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return "error"
}

// Source 是市场从哪来：github（Repo）、git（URL）、directory（本地 Path）、plugin-directory（在线目录）。
type Source struct {
	Source string `json:"source"`
	Repo   string `json:"repo,omitempty"`
	URL    string `json:"url,omitempty"`
	Path   string `json:"path,omitempty"`
	Ref    string `json:"ref,omitempty"`
}

// Marketplace 是 known_marketplaces.json 里的一条。
type Marketplace struct {
	Name            string `json:"name"`
	Source          Source `json:"source"`
	InstallLocation string `json:"installLocation"`
	LastUpdated     string `json:"lastUpdated,omitempty"`
}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func pluginsDir(cfg *config.Config) string { return filepath.Join(cfg.ConfigDir, "plugins") }

func knownFile(cfg *config.Config) string {
	return filepath.Join(pluginsDir(cfg), "known_marketplaces.json")
}

func readKnown(cfg *config.Config) (map[string]Marketplace, error) {
	out := map[string]Marketplace{}
	raw, err := os.ReadFile(knownFile(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%s: %v", knownFile(cfg), err)
	}
	for n, m := range out {
		m.Name = n
		out[n] = m
	}
	return out, nil
}

func writeKnown(cfg *config.Config, known map[string]Marketplace) error {
	doc := map[string]any{}
	for n, m := range known {
		doc[n] = map[string]any{"source": m.Source, "installLocation": m.InstallLocation, "lastUpdated": m.LastUpdated}
	}
	return writeJSON(knownFile(cfg), doc)
}

// ListMarketplaces 列出加过的市场，按名字排。
func ListMarketplaces(cfg *config.Config) ([]Marketplace, error) {
	known, err := readKnown(cfg)
	if err != nil {
		return nil, err
	}
	out := make([]Marketplace, 0, len(known))
	for _, m := range known {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// parseSource 认 owner/repo、git 地址、本地目录和 anthropic-plugin-directory；git 的可以用 #ref 指定分支或标签。
// 地址只收 https://、ssh:// 和 file://（用户自己机器上的仓库）：明文 http:// 会被中间人换掉市场内容，和插件源一样不收。
func parseSource(s string) (Source, error) {
	if s == DirectoryName {
		return Source{Source: "plugin-directory", URL: directoryURL}, nil
	}
	if st, err := os.Stat(s); err == nil {
		if !st.IsDir() {
			return Source{}, errf("unsupported_source", "%s is a file; give the marketplace's directory", s)
		}
		abs, err := filepath.Abs(s)
		return Source{Source: "directory", Path: abs}, err
	}
	src, ref, _ := strings.Cut(s, "#")
	if err := checkRef(ref, ""); err != nil {
		return Source{}, err
	}
	switch {
	case isOwnerRepo(src):
		return Source{Source: "github", Repo: src, Ref: ref}, nil
	case strings.HasSuffix(src, ".json"):
		return Source{}, errf("unsupported_source", "a marketplace.json URL is not supported; give the git repository that holds it")
	case strings.HasPrefix(src, "http://"):
		return Source{}, errf("unsupported_source", "%s uses plain http://, which anyone on the way can rewrite; use https:// or a local directory", src)
	case strings.HasPrefix(src, "https://"), strings.HasPrefix(src, "ssh://"), strings.HasPrefix(src, "git@"), strings.HasPrefix(src, "file://"):
		return Source{Source: "git", URL: src, Ref: ref}, nil
	}
	return Source{}, errf("unsupported_source", "cannot tell what %q is: use owner/repo, a git URL, a local directory or %s", s, DirectoryName)
}

func (s Source) gitURL() string {
	if s.Source == "github" {
		return "https://github.com/" + s.Repo + ".git"
	}
	return s.URL
}

func sameSource(a, b Source) bool {
	norm := func(s Source) string {
		if s.Source == "directory" {
			return s.Path
		}
		u := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(s.gitURL(), "/"), ".git"))
		return strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://") + "#" + s.Ref
	}
	return norm(a) == norm(b)
}

// AddMarketplace 加一个市场：git 的浅克隆到 marketplaces/<名字>，本地目录只记路径，在线目录拉一份缓存；名字取 marketplace.json 的 name。
func AddMarketplace(ctx context.Context, cfg *config.Config, spec string) (Marketplace, error) {
	src, err := parseSource(spec)
	if err != nil {
		return Marketplace{}, err
	}
	known, err := readKnown(cfg)
	if err != nil {
		return Marketplace{}, err
	}
	m := Marketplace{Source: src, LastUpdated: now()}
	switch src.Source {
	case "plugin-directory":
		m.Name, m.InstallLocation = DirectoryName, directoryFile(cfg)
		if old, ok := known[m.Name]; ok {
			return old, errf("already_added", "marketplace %s is already added", m.Name)
		}
		if err := refreshDirectory(ctx, m.InstallLocation); err != nil {
			return m, err
		}
	case "directory":
		cat, err := readCatalog(src.Path)
		if err != nil {
			return m, err
		}
		m.Name, m.InstallLocation = cat.Name, src.Path
		if err := checkNew(known, m); err != nil {
			return known[m.Name], err
		}
	default:
		base := filepath.Join(pluginsDir(cfg), "marketplaces")
		if err := os.MkdirAll(base, 0o755); err != nil {
			return m, err
		}
		tmp, err := os.MkdirTemp(base, ".add-")
		if err != nil {
			return m, err
		}
		defer os.RemoveAll(tmp)
		repo := filepath.Join(tmp, "repo")
		if _, err := fetchRepo(ctx, repo, src.gitURL(), src.Ref, ""); err != nil {
			return m, err
		}
		cat, err := readCatalog(repo)
		if err != nil {
			return m, err
		}
		m.Name, m.InstallLocation = cat.Name, filepath.Join(base, cat.Name)
		if err := checkNew(known, m); err != nil {
			return known[m.Name], err
		}
		if err := os.RemoveAll(m.InstallLocation); err != nil { // 没登记的残留目录
			return m, err
		}
		if err := os.Rename(repo, m.InstallLocation); err != nil {
			return m, err
		}
	}
	known[m.Name] = m
	return m, writeKnown(cfg, known)
}

func checkNew(known map[string]Marketplace, m Marketplace) error {
	if !safeName.MatchString(m.Name) || m.Name == DirectoryName {
		return errf("invalid", "marketplace name %q in marketplace.json is not usable", m.Name)
	}
	old, ok := known[m.Name]
	switch {
	case !ok:
		return nil
	case sameSource(old.Source, m.Source):
		return errf("already_added", "marketplace %s is already added", m.Name)
	}
	return errf("conflict", "a different marketplace named %s is already added; remove it first", m.Name)
}

// UpdateMarketplace 把市场更新到来源的最新状态，name 为空时更新全部；返回更新了的名字。
func UpdateMarketplace(ctx context.Context, cfg *config.Config, name string) ([]string, error) {
	known, err := readKnown(cfg)
	if err != nil {
		return nil, err
	}
	names := []string{name}
	if name == "" {
		names = names[:0]
		for n := range known {
			names = append(names, n)
		}
		sort.Strings(names)
	}
	var done []string
	var errs []error
	for _, n := range names {
		m, ok := known[n]
		if !ok {
			return done, errf("not_found", "marketplace %s is not added", n)
		}
		if err := updateOne(ctx, m); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
			continue
		}
		m.LastUpdated = now()
		known[n] = m
		done = append(done, n)
	}
	if len(done) > 0 {
		if err := writeKnown(cfg, known); err != nil {
			return done, err
		}
	}
	return done, errors.Join(errs...)
}

func updateOne(ctx context.Context, m Marketplace) error {
	switch m.Source.Source {
	case "plugin-directory":
		return refreshDirectory(ctx, m.InstallLocation)
	case "directory":
		_, err := readCatalog(m.InstallLocation)
		return err
	}
	if err := checkRef(m.Source.Ref, ""); err != nil { // 登记文件是外部数据：add 时校验过，这里也要挡一次，ref 会走进 git 的参数位
		return err
	}
	if _, err := git(ctx, m.InstallLocation, "fetch", "--depth", "1", "origin", orHead(m.Source.Ref)); err != nil {
		return err
	}
	if _, err := git(ctx, m.InstallLocation, "reset", "--hard", "-q", "FETCH_HEAD"); err != nil {
		return err
	}
	_, err := readCatalog(m.InstallLocation)
	return err
}

// RemoveMarketplace 去掉一个市场，从它装的插件一起卸掉（各范围、各项目的都算）；返回卸掉的插件。
func RemoveMarketplace(cfg *config.Config, name string) ([]string, error) {
	known, err := readKnown(cfg)
	if err != nil {
		return nil, err
	}
	m, ok := known[name]
	if !ok {
		return nil, errf("not_found", "marketplace %s is not added", name)
	}
	removed, err := uninstallMarket(cfg, name)
	if err != nil {
		return removed, err
	}
	if m.Source.Source != "directory" { // 本地目录是用户自己的，只去掉登记
		if err := os.RemoveAll(m.InstallLocation); err != nil {
			return removed, err
		}
	}
	delete(known, name)
	return removed, writeKnown(cfg, known)
}

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func orHead(ref string) string {
	if ref == "" {
		return "HEAD"
	}
	return ref
}

// writeJSON 先写临时文件再改名，写到一半断了也不会留下坏文件。
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
