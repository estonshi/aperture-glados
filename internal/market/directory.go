package market

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/estonshi/aperture-glados/internal/config"
)

// directoryURL 是 CC 用的在线插件目录，免登录、分页；没有公开文档，格式变了就只能跟着改。
const directoryURL = "https://api.anthropic.com/api/directory/plugins"

// dirPlugin 是在线目录里一个能在 Claude Code 里用、给了仓库的插件。
type dirPlugin struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url"`
	Path        string `json:"path,omitempty"`
	Commit      string `json:"commit"`
	Tier        string `json:"tier,omitempty"`
	Homepage    string `json:"homepage,omitempty"`
	added       string
	owner       string
}

type dirCache struct {
	FetchedAt string      `json:"fetchedAt"`
	Plugins   []dirPlugin `json:"plugins"`
}

func directoryFile(cfg *config.Config) string {
	return filepath.Join(pluginsDir(cfg), "directory.json")
}

func readDirectory(path string) (dirCache, error) {
	var c dirCache
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("%s has no local copy; run glados plugin marketplace update %s", DirectoryName, DirectoryName)
	}
	return c, json.Unmarshal(raw, &c)
}

// refreshDirectory 翻完所有页再一次写缓存，中途失败就留着旧的。
func refreshDirectory(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var list []dirPlugin
	page := ""
	for {
		u := directoryURL + "?limit=1000" // 默认一页 100 条，要翻四十多次
		if page != "" {
			u += "&page=" + url.QueryEscape(page)
		}
		next, got, err := fetchDirectoryPage(ctx, u)
		if err != nil {
			return err
		}
		list = append(list, got...)
		if next == "" || next == page {
			break
		}
		page = next
	}
	nameDirectory(list)
	return writeJSON(path, dirCache{FetchedAt: now(), Plugins: list})
}

func fetchDirectoryPage(ctx context.Context, u string) (string, []dirPlugin, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("fetch %s: %v", DirectoryName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("fetch %s: %s", DirectoryName, resp.Status)
	}
	var doc struct {
		Data []struct {
			ID           string   `json:"id"`
			Name         string   `json:"name"`
			Slug         string   `json:"slug"`
			Summary      string   `json:"summary"`
			Surfaces     []string `json:"surfaces"`
			VerifiedTier string   `json:"verified_tier"`
			AddedTime    string   `json:"added_time"`
			Links        struct {
				Homepage string `json:"homepage"`
			} `json:"links"`
			Source struct {
				Repository *struct {
					URL            string `json:"url"`
					Path           string `json:"path"`
					ReviewedCommit string `json:"reviewed_commit"`
				} `json:"repository"`
			} `json:"source"`
		} `json:"data"`
		NextPage string `json:"next_page"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", nil, fmt.Errorf("fetch %s: %v", DirectoryName, err)
	}
	var out []dirPlugin
	for _, d := range doc.Data {
		r := d.Source.Repository
		if r == nil || r.URL == "" || r.ReviewedCommit == "" || !slices.Contains(d.Surfaces, "claude_code") {
			continue // 连接器、桌面扩展这类不是插件仓库的跳过
		}
		owner, _, _ := strings.Cut(d.Slug, "/")
		out = append(out, dirPlugin{ID: d.ID, DisplayName: d.Name, Description: d.Summary, URL: r.URL, Path: r.Path, Commit: r.ReviewedCommit,
			Tier: d.VerifiedTier, Homepage: d.Links.Homepage, added: d.AddedTime, owner: strings.ToLower(owner)})
	}
	return doc.NextPage, out, nil
}

var tierRank = map[string]int{"anthropic": 0, "partner": 1}

// nameDirectory 给每个插件一个装的时候用的短名：展示名转小写连字符，重名时审核级别高、收录早的留原名，其余加作者。
func nameDirectory(list []dirPlugin) {
	sort.SliceStable(list, func(i, j int) bool {
		ri, ok := tierRank[list[i].Tier]
		if !ok {
			ri = 2
		}
		rj, ok := tierRank[list[j].Tier]
		if !ok {
			rj = 2
		}
		if ri != rj {
			return ri < rj
		}
		if list[i].added != list[j].added {
			return list[i].added < list[j].added
		}
		return list[i].ID < list[j].ID
	})
	taken := map[string]bool{}
	for i := range list {
		base := slugName(list[i].DisplayName)
		name := base
		if taken[name] || name == "" {
			name = strings.Trim(base+"-"+slugName(list[i].owner), "-")
		}
		for n := 2; taken[name]; n++ {
			name = fmt.Sprintf("%s-%d", strings.Trim(base+"-"+slugName(list[i].owner), "-"), n)
		}
		taken[name], list[i].Name = true, name
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Name < list[j].Name })
}

func slugName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '\t':
			b.WriteByte('-')
		}
	}
	out := b.String()
	if len(out) > 64 {
		out = out[:64]
	}
	return strings.Trim(out, "-.")
}
