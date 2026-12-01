package perm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/estonshi/aperture-potatos/kernel"
)

// 测试只用合成的规则形状，不放公司策略原文（dev-docs/09-milestones-testing.md §10.2）。
const xmlPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>permissions</key><dict>
    <key>deny</key><array><string>Bash(sudo *)</string><string>Read(~/.aws/**)</string><string>Read(**/.env)</string><string>Bogus(x</string></array>
    <key>defaultMode</key><string>acceptEdits</string>
    <key>disableBypassPermissionsMode</key><string>disable</string>
  </dict>
  <key>env</key><dict><key>HTTPS_PROXY</key><string></string><key>DISABLE_TELEMETRY</key><string>1</string></dict>
  <key>hooks</key><dict><key>PreToolUse</key><array><dict><key>matcher</key><string>*</string></dict></array></dict>
  <key>companyAnnouncements</key><array><string>Be careful with secrets.</string></array>
</dict></plist>`

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// images 也是先读到的优先，整条采用。
func TestLoadPolicyImages(t *testing.T) {
	dir := t.TempDir()
	p, err := LoadPolicy([]string{
		writeFile(t, dir, "m1.json", `{"images":{"maxSide":100,"onExceed":"compress"}}`),
		writeFile(t, dir, "m2.json", `{"images":{"maxSide":200,"onExceed":"split"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Images.MaxSide != 100 || p.Images.OnExceed != "compress" {
		t.Errorf("got %+v, want the first file's 100/compress", p.Images)
	}
}

// 托管策略里的 images 读不懂就不启动：不能静默丢掉公司设的图片限制，回退成不限制。
func TestLoadPolicyBadImages(t *testing.T) {
	for _, body := range []string{
		`{"images":{"maxSide":"3k"}}`,
		`{"images":{"maxSide":-1}}`,
		`{"images":true}`,
	} {
		if _, err := LoadPolicy([]string{writeFile(t, t.TempDir(), "m.json", body)}); err == nil {
			t.Errorf("%s: want an error", body)
		}
	}
}

func TestLoadPolicy(t *testing.T) {
	dir := t.TempDir()
	plistPath := writeFile(t, dir, "managed.plist", xmlPlist)
	jsonPath := writeFile(t, dir, "managed.json", `{"permissions":{"deny":["Bash(git push --force *)"],"allow":["Bash(make test)"],"defaultMode":"plan"},
		"allowManagedPermissionRulesOnly":true,"env":{"HTTPS_PROXY":"http://ignored","EXTRA":"x"}}`)
	empty := writeFile(t, dir, "remote.json", "  \n")
	p, err := LoadPolicy([]string{plistPath, filepath.Join(dir, "missing.json"), jsonPath, empty})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Sources) != 2 || !p.DisableBypass || p.DefaultMode != "acceptEdits" || !p.ManagedRulesOnly {
		t.Errorf("merged flags: %+v", p)
	}
	if p.Env["HTTPS_PROXY"] != "" || p.Env["DISABLE_TELEMETRY"] != "1" || p.Env["EXTRA"] != "x" {
		t.Errorf("env: the first source wins, and an empty proxy is kept: %v", p.Env)
	}
	if len(p.Hooks["PreToolUse"]) != 1 || len(p.Announcements) != 1 {
		t.Errorf("hooks %v announcements %v", p.Hooks, p.Announcements)
	}

	rules, warnings := p.ApprovalRules(Base{Cwd: "/repo", Home: "/home/u"})
	if len(warnings) != 1 || !strings.Contains(warnings[0], "Bogus(x") {
		t.Errorf("warnings: %v", warnings)
	}
	byID := map[string]kernel.ApprovalRule{}
	for _, r := range rules {
		byID[r.ID] = r
	}
	if r := byID["agent:managed:deny:3"]; r.Tool != "Bogus" || r.Match != nil || r.Reason != policyReason {
		t.Errorf("an unreadable deny rule should deny the whole tool: %+v", r)
	}
	if r := byID["agent:managed:allow:5"]; r.Action != kernel.RuleAllow || r.Reason != "" {
		t.Errorf("allow rule: %+v", r)
	}
	if got := decide(rules, "Bash", `{"command":"ls && sudo rm x"}`); got != "deny" {
		t.Errorf("sudo in a compound command: %s", got)
	}

	hidden := ReadBlocked(rules)
	for path, want := range map[string]bool{"/repo/web/.env": true, "/home/u/.aws/credentials": true, "/repo/main.go": false} {
		if hidden(path) != want {
			t.Errorf("ReadBlocked(%s) = %v", path, !want)
		}
	}
}

func TestPolicyFailsClosed(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ name, body string }{{"bad.json", "{not json"}, {"bad.plist", "<plist><dict><key>x</key>"}} {
		if _, err := LoadPolicy([]string{writeFile(t, dir, c.name, c.body)}); err == nil {
			t.Errorf("%s: an unreadable policy must stop startup", c.name)
		}
	}
	unreadable := writeFile(t, dir, "locked.json", "{}")
	if err := os.Chmod(unreadable, 0); err == nil && os.Getuid() != 0 {
		if _, err := LoadPolicy([]string{unreadable}); err == nil {
			t.Error("a policy file that exists but cannot be read must stop startup")
		}
	}
}
