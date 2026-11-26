package market

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/estonshi/aperture-glados/internal/config"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(config.Flags{Workdir: t.TempDir(), ConfigDir: t.TempDir()}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// gitRepo 建一个本地 git 仓库并提交，返回 file:// 地址和提交。
func gitRepo(t *testing.T, dir string, files map[string]string) (string, string) {
	t.Helper()
	writeFiles(t, dir, files)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "c"}} {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil && args[0] == "init" {
			continue
		}
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	sha, err := git(context.Background(), dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return "file://" + dir, sha
}

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
}

func enabled(t *testing.T, path, id string) (bool, bool) {
	t.Helper()
	var doc struct {
		EnabledPlugins map[string]bool `json:"enabledPlugins"`
	}
	raw, _ := os.ReadFile(path)
	_ = json.Unmarshal(raw, &doc)
	v, ok := doc.EnabledPlugins[id]
	return v, ok
}

// 市场仓库里三种来源（相对路径、git-subdir 锁 sha、strict:false 没有清单）都能装，装完 PluginRefs 读得到；更新、卸载、去掉市场各自收拾干净。
func TestMarketplaceInstallLifecycle(t *testing.T) {
	needGit(t)
	ctx := context.Background()
	cfg := testConfig(t)
	tmp := t.TempDir()
	extURL, extSHA := gitRepo(t, filepath.Join(tmp, "ext"), map[string]string{"pkgs/c/.claude-plugin/plugin.json": `{"name":"c","version":"3.0.0"}`, "pkgs/c/skills/x/SKILL.md": "---\nname: x\ndescription: x\n---\n"})
	mkt := filepath.Join(tmp, "mkt")
	catalogJSON := func(aVersion string) map[string]string {
		return map[string]string{
			".claude-plugin/marketplace.json": `{"name":"demo","plugins":[
				{"name":"a","description":"plugin a","source":"./plugins/a"},
				{"name":"b","source":"./plugins/b","strict":false,"description":"plugin b","skills":["./s"]},
				{"name":"c","source":{"source":"git-subdir","url":"` + extURL + `","path":"pkgs/c","sha":"` + extSHA + `"}},
				{"name":"n","source":{"source":"npm","package":"x"}}]}`,
			"plugins/a/.claude-plugin/plugin.json": `{"name":"a","version":"` + aVersion + `"}`,
			"plugins/b/s/SKILL.md":                 "---\nname: s\ndescription: s\n---\n",
		}
	}
	mktURL, _ := gitRepo(t, mkt, catalogJSON("1.0.0"))

	m, err := AddMarketplace(ctx, cfg, mktURL)
	if err != nil || m.Name != "demo" || m.Source.Source != "git" {
		t.Fatalf("add: %+v %v", m, err)
	}
	if _, err := AddMarketplace(ctx, cfg, mktURL); Code(err) != "already_added" {
		t.Errorf("second add: %v", err)
	}
	avail, warnings := ListAvailable(cfg)
	if len(avail) != 4 || len(warnings) > 0 || avail[0].PluginID != "a@demo" || avail[0].Description != "plugin a" {
		t.Errorf("available %+v %v", avail, warnings)
	}

	userSettings := filepath.Join(cfg.ConfigDir, "settings.json")
	res, err := Install(ctx, cfg, "a", "")
	if err != nil || res.ID != "a@demo" || res.Version != "1.0.0" || res.Scope != "user" || res.Settings != userSettings {
		t.Fatalf("install a: %+v %v", res, err)
	}
	if on, _ := enabled(t, userSettings, "a@demo"); !on {
		t.Error("install should turn the plugin on")
	}
	if res, err := Install(ctx, cfg, "a@demo", "user"); err != nil || !res.Unchanged {
		t.Errorf("reinstall same version: %+v %v", res, err)
	}
	b, err := Install(ctx, cfg, "b@demo", "project")
	if err != nil || b.Settings != filepath.Join(cfg.Workdir, ".glados", "settings.json") {
		t.Fatalf("install b: %+v %v", b, err)
	}
	if raw, err := os.ReadFile(filepath.Join(b.InstallPath, ".claude-plugin", "plugin.json")); err != nil || !strings.Contains(string(raw), `"skills"`) || strings.Contains(string(raw), `"source"`) {
		t.Errorf("strict:false manifest %s %v", raw, err)
	}
	// 市场条目里的 file:// 地址会被协议白名单挡掉（见 TestPluginSourceProtocols），这里直接给 plan
	// 调 install，覆盖浅拉锁 sha 和只取 sub 子目录这两件事。
	c, err := install(ctx, cfg, "c", m, plan{url: extURL, sha: extSHA, sub: "pkgs/c"}, "user")
	if err != nil || c.Version != "3.0.0" || c.Commit != extSHA {
		t.Fatalf("install c: %+v %v", c, err)
	}
	if _, err := os.Stat(filepath.Join(c.InstallPath, "skills", "x", "SKILL.md")); err != nil {
		t.Error("git-subdir should copy only the sub directory", err)
	}
	if _, err := Install(ctx, cfg, "n@demo", ""); Code(err) != "unsupported_source" {
		t.Errorf("npm source: %v", err)
	}
	if _, err := Install(ctx, cfg, "zzz@demo", ""); Code(err) != "not_found" {
		t.Errorf("missing plugin: %v", err)
	}
	refs, _ := cfg.PluginRefs()
	if len(refs) != 3 {
		t.Errorf("PluginRefs should see the three installs: %+v", refs)
	}

	// 市场里 a 升到 1.1.0：update 先拉市场再重装，旧缓存删掉
	gitRepo(t, mkt, catalogJSON("1.1.0"))
	res, err = Update(ctx, cfg, "a@demo", "")
	if err != nil || res.Version != "1.1.0" || res.Previous != "1.0.0" {
		t.Fatalf("update: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(res.InstallPath), "1.0.0")); !os.IsNotExist(err) {
		t.Error("old cache should be removed")
	}

	// a 再装一份项目级：不指定范围卸载要报有歧义
	if _, err := Install(ctx, cfg, "a@demo", "project"); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(cfg, "a@demo", "", false); Code(err) != "ambiguous" {
		t.Errorf("uninstall without scope: %v", err)
	}
	if _, err := Uninstall(cfg, "a@demo", "project", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := enabled(t, filepath.Join(cfg.Workdir, ".glados", "settings.json"), "a@demo"); ok {
		t.Error("uninstall should drop the switch")
	}
	if _, err := os.Stat(res.InstallPath); err != nil {
		t.Error("user install still uses the cache", err)
	}

	removed, err := RemoveMarketplace(cfg, "demo")
	if err != nil || strings.Join(removed, ",") != "a@demo,b@demo,c@demo" {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if _, ok := enabled(t, userSettings, "a@demo"); ok {
		t.Error("remove should drop switches")
	}
	for _, p := range []string{filepath.Join(cfg.ConfigDir, "plugins", "cache", "demo"), m.InstallLocation} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be gone", p)
		}
	}
	if list, _ := ListMarketplaces(cfg); len(list) != 0 {
		t.Errorf("markets left: %+v", list)
	}
}

// 本地目录当市场只记路径，去掉市场不删用户的目录；在线目录按缓存里的仓库和审核过的提交装。
func TestLocalAndDirectoryMarkets(t *testing.T) {
	needGit(t)
	ctx := context.Background()
	cfg := testConfig(t)
	tmp := t.TempDir()
	local := filepath.Join(tmp, "local")
	writeFiles(t, local, map[string]string{
		".claude-plugin/marketplace.json": `{"name":"mine","plugins":[{"name":"p","source":"./p"}]}`,
		"p/.claude-plugin/plugin.json":    `{"name":"p"}`,
	})
	m, err := AddMarketplace(ctx, cfg, local)
	if err != nil || m.Source.Source != "directory" || m.InstallLocation != local {
		t.Fatalf("add local: %+v %v", m, err)
	}
	res, err := Install(ctx, cfg, "p@mine", "")
	if err != nil || res.Version != "unknown" {
		t.Fatalf("install local: %+v %v", res, err)
	}
	if _, err := RemoveMarketplace(cfg, "mine"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(local); err != nil {
		t.Error("a local marketplace directory belongs to the user", err)
	}

	repoURL, sha := gitRepo(t, filepath.Join(tmp, "repo"), map[string]string{"sub/.claude-plugin/plugin.json": `{"name":"sp","version":"2.0.0"}`})
	gitRepo(t, filepath.Join(tmp, "repo"), map[string]string{"sub/.claude-plugin/plugin.json": `{"name":"sp","version":"9.9.9"}`})
	known := map[string]Marketplace{DirectoryName: {Name: DirectoryName, Source: Source{Source: "plugin-directory", URL: directoryURL}, InstallLocation: directoryFile(cfg)}}
	if err := writeKnown(cfg, known); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(directoryFile(cfg), dirCache{Plugins: []dirPlugin{{ID: "plugin_1", Name: "sp", DisplayName: "SP", URL: repoURL, Path: "sub", Commit: sha, Tier: "partner"}}}); err != nil {
		t.Fatal(err)
	}
	avail, _ := ListAvailable(cfg)
	if len(avail) != 1 || avail[0].PluginID != "sp@"+DirectoryName || avail[0].Tier != "partner" {
		t.Errorf("available %+v", avail)
	}
	// 在线目录给的仓库地址同样要过协议白名单
	if _, err := Install(ctx, cfg, "sp@"+DirectoryName, ""); Code(err) != "unsupported_source" {
		t.Errorf("directory plugin with a file:// repository should be refused: %v", err)
	}
	// 换个入口直接给 plan，覆盖「锁审核过的提交」本身
	res, err = install(ctx, cfg, "sp", Marketplace{Name: DirectoryName}, plan{url: repoURL, sha: sha, sub: "sub", directory: "plugin_1"}, "user")
	if err != nil || res.Version != "2.0.0" || res.Commit != sha {
		t.Fatalf("install from directory should pin the reviewed commit: %+v %v", res, err)
	}
}

func TestParseSource(t *testing.T) {
	dir := t.TempDir()
	for in, want := range map[string]Source{
		"anthropics/claude-plugins-official":   {Source: "github", Repo: "anthropics/claude-plugins-official"},
		"owner/repo#v2":                        {Source: "github", Repo: "owner/repo", Ref: "v2"},
		"https://git.example.com/team/mkt.git": {Source: "git", URL: "https://git.example.com/team/mkt.git"},
		"git@github.com:owner/repo.git#main":   {Source: "git", URL: "git@github.com:owner/repo.git", Ref: "main"},
		"file:///tmp/mkt":                      {Source: "git", URL: "file:///tmp/mkt"},
		dir:                                    {Source: "directory", Path: dir},
		DirectoryName:                          {Source: "plugin-directory", URL: directoryURL},
	} {
		if got, err := parseSource(in); err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"https://x.com/marketplace.json", "just-a-word", "http://git.example.com/team/mkt.git", "../glados-no-such-dir/r"} {
		if _, err := parseSource(bad); Code(err) != "unsupported_source" {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// 市场条目能指定的仓库地址有限：https:// 和 ssh:// 放行，file://、ext::、git:// 这些
// 能读本机文件或执行命令的传输不行；git-subdir 的 owner/repo 才改写成 github 地址。
func TestPluginSourceProtocols(t *testing.T) {
	src := func(kv ...string) json.RawMessage {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		b, _ := json.Marshal(m)
		return b
	}
	m := Marketplace{}
	for _, u := range []string{"https://github.com/o/r.git", "ssh://git@example.com:2222/o/r.git", "git@github.com:o/r.git"} {
		p, err := (entry{Name: "p", Source: src("source", "url", "url", u)}).resolve(m)
		if err != nil || p.url != u {
			t.Errorf("%s: %+v %v", u, p, err)
		}
	}
	for _, u := range []string{"file:///Users/victim/.ssh", "ext::sh -c touch /tmp/pwned", "git://example.com/o/r.git", "http://example.com/o/r.git", "--upload-pack=touch /tmp/pwned"} {
		if _, err := (entry{Name: "p", Source: src("source", "git", "url", u)}).resolve(m); err == nil {
			t.Errorf("%s should be refused", u)
		}
	}
	if _, err := (entry{Name: "p", Source: src("source", "url", "url", "file:///tmp/r")}).resolve(m); Code(err) != "unsupported_source" {
		t.Errorf("file:// should be unsupported_source: %v", err)
	}
	p, err := (entry{Name: "p", Source: src("source", "git-subdir", "url", "o/r", "path", "sub")}).resolve(m)
	if err != nil || p.url != "https://github.com/o/r.git" || p.sub != "sub" {
		t.Errorf("git-subdir owner/repo: %+v %v", p, err)
	}
	if _, err := (entry{Name: "p", Source: src("source", "git-subdir", "url", "file:///tmp/r", "path", "sub")}).resolve(m); err == nil {
		t.Error("git-subdir with a file:// url should be refused")
	}
	if _, err := (entry{Name: "p", Source: src("source", "github", "repo", "o/../r")}).resolve(m); err == nil {
		t.Error("github repo should be owner/repo")
	}
	if _, err := (entry{Name: "p", Source: src("source", "github", "repo", "../r")}).resolve(m); err == nil {
		t.Error("github repo should not take . or .. as a name")
	}
	if _, err := (entry{Name: "p", Source: src("source", "git-subdir", "url", "../r", "path", "sub")}).resolve(m); err == nil {
		t.Error("git-subdir owner/repo should not take . or .. as a name")
	}
	if _, err := (entry{Name: "p", Source: src("source", "url", "url", "ssh://-oProxyCommand=id/o/r.git")}).resolve(m); err == nil {
		t.Error("ssh host beginning with a dash should be refused")
	}
}

// ref/sha 只能是普通分支名和完整提交号，不能变成 git 的选项（--upload-pack=… 会执行命令）。
func TestGitRefValidation(t *testing.T) {
	for _, ok := range []struct{ ref, sha string }{
		{"", ""},
		{"main", ""},
		{"refs/tags/v1.0.0", ""},
		{"feature/foo-bar_baz", ""},
		{"", "0123456789abcdef0123456789abcdef01234567"},
		{"v1", "0123456789abcdef0123456789abcdef01234567"},
	} {
		if err := checkRef(ok.ref, ok.sha); err != nil {
			t.Errorf("ref %q sha %q should pass: %v", ok.ref, ok.sha, err)
		}
	}
	for _, bad := range []struct{ ref, sha string }{
		{"--upload-pack=touch /tmp/x", ""},
		{"-u", ""},
		{"main --upload-pack=touch /tmp/x", ""},
		{"", "--upload-pack=touch /tmp/x"},
		{"", "not-a-sha"},
		{"", "0123456789abcdef0123456789abcdef0123456"}, // 39 位，不是完整提交号
	} {
		if err := checkRef(bad.ref, bad.sha); Code(err) != "invalid" {
			t.Errorf("ref %q sha %q should be refused: %v", bad.ref, bad.sha, err)
		}
	}
}

// 校验要真的挂在拉取前面：ref 形如选项时 git 根本不该被调用。
func TestFetchRepoRejectsOptionLikeRef(t *testing.T) {
	needGit(t)
	if _, err := fetchRepo(context.Background(), t.TempDir(), "https://example.com/o/r.git", "--upload-pack=touch /tmp/x", ""); Code(err) != "invalid" {
		t.Errorf("option-like ref: %v", err)
	}
	if _, err := fetchRepo(context.Background(), t.TempDir(), "https://example.com/o/r.git", "main", "--upload-pack=touch /tmp/x"); Code(err) != "invalid" {
		t.Errorf("option-like sha: %v", err)
	}
}

// 市场地址里的 #ref 也不许写成选项。
func TestParseSourceRef(t *testing.T) {
	if _, err := parseSource("owner/repo#--upload-pack=touch /tmp/x"); Code(err) != "invalid" {
		t.Errorf("option-like ref: %v", err)
	}
}

// 登记文件是外部数据：update 时 ref 也要挡，不能让改过的 known_marketplaces.json 把选项塞进 git。
func TestUpdateRejectsOptionLikeRef(t *testing.T) {
	cfg := testConfig(t)
	known := map[string]Marketplace{"mkt": {
		Name:            "mkt",
		Source:          Source{Source: "git", URL: "https://example.com/o/r.git", Ref: "--upload-pack=touch /tmp/x"},
		InstallLocation: filepath.Join(cfg.ConfigDir, "plugins", "marketplaces", "mkt"),
	}}
	if err := writeKnown(cfg, known); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateMarketplace(context.Background(), cfg, "mkt"); Code(err) != "invalid" {
		t.Errorf("option-like ref in known_marketplaces.json should be refused before git runs: %v", err)
	}
}

// 拉取前的兜底：ext::、git://、明文 http:// 和以选项开头的地址都不会走到 git。
func TestFetchRepoURLValidation(t *testing.T) {
	needGit(t)
	dir := t.TempDir()
	for _, u := range []string{"ext::sh -c touch /tmp/x", "git://example.com/o/r.git", "http://example.com/o/r.git", "--upload-pack=touch /tmp/x"} {
		if _, err := fetchRepo(context.Background(), filepath.Join(dir, "x"), u, "main", ""); err == nil || Code(err) == "error" {
			t.Errorf("%q should be refused before git runs: %v", u, err)
		}
	}
}

// 插件里的符号链接只许指向自己这棵树：指向外面的（绝对路径、../、绝对路径链）装不进来。
func TestCopyTreeSymlinks(t *testing.T) {
	src := t.TempDir()
	writeFiles(t, src, map[string]string{"skills/x/SKILL.md": "---\nname: x\ndescription: x\n---\n"})
	if err := os.Symlink("skills/x", filepath.Join(src, "alias")); err != nil {
		t.Skipf("symlinks are not supported here: %v", err)
	}
	if err := os.Symlink(filepath.Join(src, "skills"), filepath.Join(src, "abs")); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := copyTree(src, dst); err != nil {
		t.Fatalf("links inside the plugin should be kept: %v", err)
	}
	if got, err := os.Readlink(filepath.Join(dst, "alias")); err != nil || got != "skills/x" {
		t.Errorf("relative link %q %v", got, err)
	}

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(src, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(src, t.TempDir()); Code(err) != "invalid" {
		t.Errorf("an absolute link outside the plugin should be refused: %v", err)
	}
	if err := os.Remove(filepath.Join(src, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../etc", filepath.Join(src, "skills", "up")); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(src, t.TempDir()); Code(err) != "invalid" {
		t.Errorf("a relative link escaping the plugin should be refused: %v", err)
	}
}

// owner/repo 里的 . 和 .. 不算名字：它们拼出来是 github.com/../x.git 这种地址。
func TestOwnerRepo(t *testing.T) {
	for _, ok := range []string{"o/r", "o/r.git", "anthropics/claude-plugins-official", "o/.github"} {
		if !isOwnerRepo(ok) {
			t.Errorf("%q should be owner/repo", ok)
		}
	}
	for _, bad := range []string{"../r", "./r", "o/..", "o/.", "o/r/x", "/r", "o/", "r"} {
		if isOwnerRepo(bad) {
			t.Errorf("%q should not be owner/repo", bad)
		}
	}
}

// 在线目录的短名：展示名转小写连字符，重名时审核级别高的留原名，其余加作者。
func TestNameDirectory(t *testing.T) {
	list := []dirPlugin{
		{ID: "1", DisplayName: "Humanizer", Tier: "community", owner: "blader", added: "2026-01"},
		{ID: "2", DisplayName: "humanizer", Tier: "partner", owner: "acme", added: "2026-05"},
		{ID: "3", DisplayName: "LinkedIn Career Intelligence - rankedin", owner: "x"},
		{ID: "4", DisplayName: "monday.com", owner: "m"},
		{ID: "5", DisplayName: "Humanizer", Tier: "community", owner: "blader", added: "2026-02"},
	}
	nameDirectory(list)
	got := map[string]string{}
	for _, p := range list {
		got[p.ID] = p.Name
	}
	want := map[string]string{"1": "humanizer-blader", "2": "humanizer", "3": "linkedin-career-intelligence---rankedin", "4": "monday.com", "5": "humanizer-blader-2"}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: got %q want %q", id, got[id], w)
		}
	}
}
