package perm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUserRulesAndAddAllow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if allow, deny, ask, err := UserRules(path); allow != nil || deny != nil || ask != nil || err != nil {
		t.Fatalf("missing file: %v %v %v %v", allow, deny, ask, err)
	}
	if err := os.WriteFile(path, []byte(`{"hooks":{"Stop":[]},"permissions":{"allow":["Read"],"deny":["Bash(rm *)"],"ask":["WebFetch"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddAllow(path, []string{"Read", "Edit(./**)"}); err != nil {
		t.Fatal(err)
	}
	allow, deny, ask, err := UserRules(path)
	if err != nil || !slices.Equal(allow, []string{"Read", "Edit(./**)"}) || !slices.Equal(deny, []string{"Bash(rm *)"}) || !slices.Equal(ask, []string{"WebFetch"}) {
		t.Errorf("allow %q deny %q ask %q err %v", allow, deny, ask, err)
	}
	var doc map[string]any
	b, _ := os.ReadFile(path)
	if json.Unmarshal(b, &doc) != nil || doc["hooks"] == nil {
		t.Errorf("other fields were lost: %s", b)
	}

	if err := os.WriteFile(path, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddAllow(path, []string{"Read"}); err == nil {
		t.Error("an unreadable settings file must not be overwritten")
	}
}
