package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

// 项目的 .glados/skills 和用户级的都能用，同名时用户级的赢；链接进来的 skill 目录也认；/名字 把正文连同参数当一句话发出去。
func TestSkills(t *testing.T) {
	cfg := testConfig(t)
	writeFiles(t, cfg.Workdir, map[string]string{
		".glados/skills/greet/SKILL.md": "---\nname: greet\ndescription: Project greeting.\n---\nPROJECT-GREET",
		".glados/skills/tidy/SKILL.md":  "---\ndescription: Tidy things up.\n---\nTIDY-BODY $ARGUMENTS",
	})
	writeFiles(t, cfg.ConfigDir, map[string]string{"skills/greet/SKILL.md": "---\nname: greet\ndescription: Say hi.\n---\nUSER-GREET"})
	linked := t.TempDir()
	writeFiles(t, linked, map[string]string{"SKILL.md": "---\nname: linked\ndescription: Linked in.\n---\nLINKED-BODY"})
	if err := os.Symlink(linked, filepath.Join(cfg.ConfigDir, "skills", "linked")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("s1", "skill", `{"name":"greet"}`),
		toolCallSteps("s2", "skill", `{"name":"linked"}`),
		textSteps("done"),
		textSteps("tidied"))
	ag, err := Build(cfg, kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	var names []string
	for _, s := range ag.Skills(ctx) {
		names = append(names, s.Name+":"+s.Source)
	}
	if got := strings.Join(names, " "); got != "greet:userSettings linked:userSettings tidy:projectSettings" {
		t.Errorf("skills %s", got)
	}
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
	}
	res := toolResults(sp.Requests()[2])
	if !strings.Contains(res["s1"], "USER-GREET") || !strings.Contains(res["s2"], "LINKED-BODY") {
		t.Errorf("skill results %v", res)
	}
	r, err := sess.Send(kernel.Text("/tidy the desk"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(sp.Requests()) < 4 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(sp.Requests()) < 4 {
		t.Fatal("/tidy did not start a turn")
	}
	last, _ := json.Marshal(sp.Requests()[3].Messages)
	if !strings.Contains(string(last), "TIDY-BODY the desk") {
		t.Errorf("/tidy sent %s", last)
	}
}
