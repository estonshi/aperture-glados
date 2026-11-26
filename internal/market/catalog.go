package market

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/estonshi/aperture-glados/internal/config"
)

// catalog 是一个市场仓库里的 .claude-plugin/marketplace.json。
type catalog struct {
	Name     string `json:"name"`
	Metadata struct {
		PluginRoot string `json:"pluginRoot"`
	} `json:"metadata"`
	Plugins []entry `json:"plugins"`
}

// entry 是市场里的一个插件；raw 留着整条，strict 为 false 时它就是插件清单。
type entry struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Version     string          `json:"version"`
	Category    string          `json:"category"`
	Source      json.RawMessage `json:"source"`
	Strict      *bool           `json:"strict"`
	raw         json.RawMessage
}

func readCatalog(root string) (catalog, error) {
	var c catalog
	path := filepath.Join(root, ".claude-plugin", "marketplace.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, errf("invalid", "%s has no .claude-plugin/marketplace.json", root)
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, errf("invalid", "%s: %v", path, err)
	}
	var raws struct {
		Plugins []json.RawMessage `json:"plugins"`
	}
	_ = json.Unmarshal(raw, &raws)
	for i := range c.Plugins {
		c.Plugins[i].raw = raws.Plugins[i]
	}
	return c, nil
}

// plan 是装一个插件要做的事：从 local 目录复制，或者把 url 拉到 sha / ref 再取 sub 子目录。
type plan struct {
	local     string
	url       string
	ref, sha  string
	sub       string
	version   string
	manifest  json.RawMessage // strict 为 false、插件自己又没有 plugin.json 时写进去
	directory string          // 在线目录里的插件 id
}

var (
	ownerRepo = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	scpRepo   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*@[A-Za-z0-9][A-Za-z0-9.-]*:[A-Za-z0-9._/-]+$`)
	repoHost  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)
)

// isOwnerRepo 报 s 是不是 owner/repo：正则之外再挡掉 . 和 ..，它们拼出来是 github.com/../x.git 这种地址。
func isOwnerRepo(s string) bool {
	owner, repo, ok := strings.Cut(s, "/")
	return ok && ownerRepo.MatchString(s) && owner != "." && owner != ".." && repo != "." && repo != ".."
}

// checkRepoURL 只看市场条目给的 git 地址：https:// 和 ssh://（含 git@host:path 写法）放行，
// file://、ext::、git:// 这些能读本机文件、把参数塞给 ssh、甚至执行命令的传输一律拒绝。
func checkRepoURL(u string) (string, error) {
	if scpRepo.MatchString(u) {
		return u, nil
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "", errf("invalid", "repository %q is not a usable git address", u)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https", "ssh":
		if !repoHost.MatchString(parsed.Hostname()) {
			return "", errf("invalid", "repository %q has no usable host", u)
		}
		return u, nil
	case "":
		return "", errf("unsupported_source", "repository %q is not an https:// or ssh:// address", u)
	}
	return "", errf("unsupported_source", "repository %q uses %s://, which glados will not fetch; use https:// or ssh://", u, parsed.Scheme)
}

// resolve 把市场条目的 source 翻成 plan；npm、pip 这类和市场声明的安装命令不支持。
func (e entry) resolve(m Marketplace) (plan, error) {
	p := plan{version: e.Version}
	if e.Strict != nil && !*e.Strict {
		var doc map[string]any
		if json.Unmarshal(e.raw, &doc) == nil {
			delete(doc, "source")
			delete(doc, "strict")
			p.manifest, _ = json.Marshal(doc)
		}
	}
	var rel string
	if json.Unmarshal(e.Source, &rel) == nil {
		if m.Source.Source == "plugin-directory" {
			return p, errf("unsupported_source", "plugin %s has a relative source in the online directory", e.Name)
		}
		root := m.InstallLocation
		dir := filepath.Join(root, filepath.FromSlash(rel))
		if !strings.HasPrefix(rel, "./") && !strings.HasPrefix(rel, "../") {
			cat, _ := readCatalog(root)
			dir = filepath.Join(root, filepath.FromSlash(cat.Metadata.PluginRoot), filepath.FromSlash(rel))
		}
		if r, err := filepath.Rel(root, dir); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return p, errf("invalid", "plugin %s points outside its marketplace", e.Name)
		}
		p.local = dir
		return p, nil
	}
	var s struct {
		Source string `json:"source"`
		Repo   string `json:"repo"`
		URL    string `json:"url"`
		Path   string `json:"path"`
		Ref    string `json:"ref"`
		SHA    string `json:"sha"`
	}
	if err := json.Unmarshal(e.Source, &s); err != nil {
		return p, errf("invalid", "plugin %s: unreadable source", e.Name)
	}
	p.ref, p.sha = s.Ref, s.SHA
	switch s.Source {
	case "github":
		if !isOwnerRepo(s.Repo) {
			return p, errf("invalid", "plugin %s: %q is not an owner/repo", e.Name, s.Repo)
		}
		p.url = "https://github.com/" + s.Repo + ".git"
	case "url", "git":
		p.url = s.URL
	case "git-subdir":
		p.url, p.sub = s.URL, s.Path
		if isOwnerRepo(s.URL) {
			p.url = "https://github.com/" + s.URL + ".git"
		}
	default:
		return p, errf("unsupported_source", "plugin %s comes from a %q source, which glados cannot install", e.Name, s.Source)
	}
	if p.url == "" {
		return p, errf("invalid", "plugin %s: source has no repository", e.Name)
	}
	u, err := checkRepoURL(p.url)
	if err != nil {
		return p, errf(Code(err), "plugin %s: %v", e.Name, err)
	}
	p.url = u
	return p, nil
}

// Available 是 glados plugin list --available 的一条。
type Available struct {
	PluginID        string `json:"pluginId"`
	Name            string `json:"name"`
	DisplayName     string `json:"displayName,omitempty"`
	Description     string `json:"description"`
	MarketplaceName string `json:"marketplaceName"`
	Version         string `json:"version,omitempty"`
	Category        string `json:"category,omitempty"`
	Tier            string `json:"tier,omitempty"` // 在线目录的审核级别：anthropic / partner / community
	Homepage        string `json:"homepage,omitempty"`
}

// ListAvailable 列出所有市场里能装的插件；读不了的市场记成告警，不影响别的。
func ListAvailable(cfg *config.Config) ([]Available, []string) {
	markets, err := ListMarketplaces(cfg)
	if err != nil {
		return nil, []string{err.Error()}
	}
	var out []Available
	var warnings []string
	for _, m := range markets {
		if m.Source.Source == "plugin-directory" {
			c, err := readDirectory(m.InstallLocation)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			for _, p := range c.Plugins {
				out = append(out, Available{PluginID: p.Name + "@" + m.Name, Name: p.Name, DisplayName: p.DisplayName, Description: p.Description,
					MarketplaceName: m.Name, Tier: p.Tier, Homepage: p.Homepage})
			}
			continue
		}
		cat, err := readCatalog(m.InstallLocation)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("marketplace %s: %v", m.Name, err))
			continue
		}
		for _, e := range cat.Plugins {
			out = append(out, Available{PluginID: e.Name + "@" + m.Name, Name: e.Name, Description: e.Description, MarketplaceName: m.Name, Version: e.Version, Category: e.Category})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].PluginID < out[j].PluginID })
	return out, warnings
}

// find 在市场里找插件，返回条目对应的 plan。
func find(m Marketplace, name string) (plan, error) {
	if m.Source.Source == "plugin-directory" {
		c, err := readDirectory(m.InstallLocation)
		if err != nil {
			return plan{}, err
		}
		for _, p := range c.Plugins {
			if p.Name == name {
				u, err := checkRepoURL(p.URL)
				if err != nil {
					return plan{}, errf(Code(err), "plugin %s@%s: %v", name, m.Name, err)
				}
				return plan{url: u, sha: p.Commit, sub: p.Path, directory: p.ID}, nil
			}
		}
		return plan{}, errf("not_found", "plugin %s is not in %s", name, m.Name)
	}
	cat, err := readCatalog(m.InstallLocation)
	if err != nil {
		return plan{}, err
	}
	for _, e := range cat.Plugins {
		if e.Name == name {
			return e.resolve(m)
		}
	}
	return plan{}, errf("not_found", "plugin %s is not in marketplace %s", name, m.Name)
}
