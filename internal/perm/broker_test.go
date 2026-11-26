package perm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
)

func req(tool, input string) kernel.ApprovalRequest {
	return kernel.ApprovalRequest{ApprovalID: "a1", Call: kernel.ToolCallView{CallID: "c1", Name: tool, Input: json.RawMessage(input)}}
}

func answer(opt string) func(context.Context, Question) (Answer, error) {
	return func(context.Context, Question) (Answer, error) { return Answer{Option: opt}, nil }
}

func TestBrokerDecisions(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		b    *Broker
		req  kernel.ApprovalRequest
		want kernel.Verdict
		why  string
	}{
		{"nobody to ask", &Broker{}, req("Write", `{}`), kernel.VerdictDeny, "No one is available"},
		{"allow once", &Broker{Ask: answer("allow_once")}, req("Write", `{}`), kernel.VerdictApprove, ""},
		{"reject", &Broker{Ask: answer("reject_once")}, req("Write", `{}`), kernel.VerdictDeny, "The user denied"},
		{"reject with message", &Broker{Ask: func(context.Context, Question) (Answer, error) {
			return Answer{Option: "reject_once", Message: "use the staging db"}, nil
		}}, req("Write", `{}`), kernel.VerdictDeny, "use the staging db"},
		{"cancel stops the turn", &Broker{Ask: answer("")}, req("Write", `{}`), kernel.VerdictDenyAndStop, "canceled"},
		{"asker error", &Broker{Ask: func(context.Context, Question) (Answer, error) { return Answer{}, os.ErrClosed }}, req("Write", `{}`), kernel.VerdictDeny, "failed"},
		{"asker panic", &Broker{Ask: func(context.Context, Question) (Answer, error) { panic("boom") }}, req("Write", `{}`), kernel.VerdictDeny, "failed"},
		{"timeout", &Broker{Timeout: 50 * time.Millisecond, Ask: func(ctx context.Context, q Question) (Answer, error) {
			<-ctx.Done()
			return Answer{}, ctx.Err()
		}}, req("Write", `{}`), kernel.VerdictDeny, "in time"},
		{"negative timeout sets no deadline", &Broker{Timeout: -1, Ask: func(ctx context.Context, q Question) (Answer, error) {
			if _, ok := ctx.Deadline(); ok {
				return Answer{}, errors.New("has a deadline")
			}
			return Answer{Option: "allow_once"}, nil
		}}, req("Write", `{}`), kernel.VerdictApprove, ""},
	}
	for _, c := range cases {
		d, err := c.b.Approve(ctx, c.req)
		if err != nil || d.Verdict != c.want || !strings.Contains(d.Reason, c.why) {
			t.Errorf("%s: got %+v %v", c.name, d, err)
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	start := time.Now()
	d, _ := (&Broker{Ask: func(ctx context.Context, q Question) (Answer, error) {
		time.Sleep(time.Second)
		return Answer{Option: "allow_once"}, nil
	}}).Approve(canceled, req("Write", `{}`))
	if d.Verdict != kernel.VerdictDeny || time.Since(start) > 200*time.Millisecond {
		t.Errorf("a canceled ctx must deny at once: %+v after %s", d, time.Since(start))
	}
}

func TestQuestions(t *testing.T) {
	b := &Broker{Base: base}
	cases := []struct {
		tool, input string
		suggestions []string
		options     string
	}{
		{"Bash", `{"command":"npm test --watch && git status"}`, []string{"Bash(npm test:*)", "Bash(git status:*)"}, "allow_once,allow_always,allow_forever,reject_once"},
		{"Bash", `{"command":"ls"}`, []string{"Bash(ls:*)"}, "allow_once,allow_always,allow_forever,reject_once"},
		{"Write", `{"file_path":"src/app/main.go"}`, []string{"Edit(src/app/**)"}, "allow_once,allow_always,allow_forever,reject_once"},
		{"Edit", `{"file_path":"/repo/main.go"}`, []string{"Edit(./**)"}, "allow_once,allow_always,allow_forever,reject_once"},
		{"Edit", `{"file_path":"/tmp/x/y.txt"}`, []string{"Edit(//tmp/x/**)"}, "allow_once,allow_always,allow_forever,reject_once"},
		{"WebFetch", `{"url":"https://docs.go.dev/x"}`, []string{"WebFetch(domain:docs.go.dev)"}, "allow_once,allow_always,allow_forever,reject_once"},
		{"subagent", `{"agent_type":"Explore"}`, []string{"Agent"}, "allow_once,allow_always,allow_forever,reject_once"},
		{"AskUserQuestion", `{}`, nil, "allow_once,reject_once"},
		{"ExitPlanMode", `{}`, nil, "allow_once,reject_once"},
	}
	for _, c := range cases {
		q := b.question(req(c.tool, c.input))
		var ids []string
		for _, o := range q.Options {
			ids = append(ids, o.ID)
		}
		if strings.Join(q.Suggestions, "|") != strings.Join(c.suggestions, "|") || strings.Join(ids, ",") != c.options {
			t.Errorf("%s %s: suggestions %q options %v", c.tool, c.input, q.Suggestions, ids)
		}
		// 建议出来的规则串自己要能解析，否则「始终允许」形同虚设
		for _, s := range q.Suggestions {
			if _, err := ParseRule("sess:x", s, kernel.RuleAllow, base); err != nil {
				t.Errorf("suggestion %q does not parse: %v", s, err)
			}
		}
	}
	q := b.question(req("subagent", `{"agent_type":"Explore","background":true}`))
	if q.Tool != "Agent" || !strings.Contains(string(q.Input), `"subagent_type"`) || !strings.Contains(string(q.Input), `"run_in_background"`) {
		t.Errorf("the host sees Claude Code names: %s %s", q.Tool, q.Input)
	}
}

// 「始终允许」：在根会话上加运行期规则，同类调用不再问；规则串落盘，同一会话再接上时装回来。
func TestAlwaysAllow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var mu sync.Mutex
	var asked []string
	var forever []string
	dir := t.TempDir()
	modes := NewModes()
	b := &Broker{Modes: modes, Base: base, SessionsDir: dir,
		Ask: func(ctx context.Context, q Question) (Answer, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, q.CallID)
			return Answer{Option: "allow_forever"}, nil
		},
		OnForever: func(id string, rules []string) { forever = rules }}
	bashTool := kernel.NewTool(kernel.ToolSpec{Name: "Bash", InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}}}`)},
		func(ctx context.Context, tc *kernel.ToolContext, in struct {
			Command string `json:"command"`
		}) (kernel.ToolResult, error) {
			return kernel.TextResult("ok"), nil
		})
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolSteps("c1", "Bash", `{"command":"npm test --watch"}`), toolSteps("c2", "Bash", `{"command":"npm test"}`),
		toolSteps("c3", "Bash", `{"command":"npm run build"}`), textSteps("done"))
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}), kernel.WithTool(bashTool), kernel.WithApprover(b.Approve))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, err := ag.NewSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := modes.Set(sess, Default); err != nil {
		t.Fatal(err)
	}
	if err := b.Track(sess); err != nil {
		t.Fatal(err)
	}
	for _, err := range sess.Run(ctx, kernel.Text("go")) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(asked, ",") != "c1,c3" {
		t.Errorf("asked %v; npm test should be allowed after the first answer", asked)
	}
	if strings.Join(forever, ",") != "Bash(npm run:*)" {
		t.Errorf("allow_forever reported %v", forever)
	}
	saved, err := loadAllow(dir, sess.Info().SessionID)
	if err != nil || strings.Join(saved, ",") != "Bash(npm test:*),Bash(npm run:*)" {
		t.Errorf("saved %v %v", saved, err)
	}

	// 同一会话再接上（Resume 的情形）：存下的规则串装回来，不用再问。
	b2 := &Broker{Base: base, SessionsDir: dir}
	if err := b2.Track(sess); err != nil {
		t.Fatal(err)
	}
	if !b2.allowed(kernel.ToolCallView{Name: "Bash", Input: json.RawMessage(`{"command":"npm test"}`)}) {
		t.Error("saved rules were not restored")
	}
}

func TestExitPlanApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages)
	ag, err := kernel.New(kernel.WithModel(provider.ModelRef{Provider: sp, Model: "m"}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ag.Close(ctx) }()
	sess, _ := ag.NewSession(ctx)
	modes := NewModes()
	b := &Broker{Modes: modes, Ask: func(context.Context, Question) (Answer, error) {
		return Answer{Option: "allow_once", Answers: map[string]string{"Q?": "A"}}, nil
	}}
	_ = b.Track(sess)
	_ = modes.Set(sess, AcceptEdits)
	_ = modes.Set(sess, Plan)
	r := req("ExitPlanMode", `{"plan":"p"}`)
	r.SessionID = sess.Info().SessionID
	if d, _ := b.Approve(ctx, r); d.Verdict != kernel.VerdictApprove || modes.Get(r.SessionID) != AcceptEdits {
		t.Errorf("approving the plan should leave plan mode: %+v, mode %s", d, modes.Get(r.SessionID))
	}
	ask := req("AskUserQuestion", `{"questions":[]}`)
	if d, _ := b.Approve(ctx, ask); string(d.UpdatedInput) != `{"answers":{"Q?":"A"},"questions":[]}` {
		t.Errorf("answers must reach the tool input: %s", d.UpdatedInput)
	}

	// 宿主改过参数时，回答要合进改过的参数，不能合进原始参数把修正盖掉。
	fix := &Broker{Ask: func(context.Context, Question) (Answer, error) {
		return Answer{Option: "allow_once", UpdatedInput: json.RawMessage(`{"questions":[{"question":"Q2"}]}`), Answers: map[string]string{"Q2": "A"}}, nil
	}}
	if d, _ := fix.Approve(ctx, req("AskUserQuestion", `{"questions":"broken"}`)); string(d.UpdatedInput) != `{"answers":{"Q2":"A"},"questions":[{"question":"Q2"}]}` {
		t.Errorf("answers must be merged into the corrected input: %s", d.UpdatedInput)
	}
}
