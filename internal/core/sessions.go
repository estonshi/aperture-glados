package core

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/store"
	"github.com/estonshi/aperture-potatos/store/jsonl"

	"github.com/estonshi/aperture-glados/internal/config"
	"github.com/estonshi/aperture-glados/internal/perm"
)

// 会话标签：--continue 和 --resume 的列表靠它们找当前目录用过的会话，agent 记着恢复时要按哪个主 agent 装配。
const (
	labelCwd     = "cwd"
	labelTitle   = "title"
	labelUpdated = "updated"
	labelAgent   = "agent"
)

// sessionAgent 在装配前读要恢复的会话的 agent 标签：没有 agent 的会话（老会话、默认的）回空串。
func sessionAgent(cfg *config.Config, id string) string {
	ls, ok := jsonl.New(cfg.SessionsDir()).(store.LabelStore)
	if !ok {
		return ""
	}
	rec, found, err := ls.LoadLabels(context.Background(), id)
	if err != nil || !found {
		return ""
	}
	return rec.Labels[labelAgent]
}

// SessionSummary 是 --resume 列表里的一行。
type SessionSummary struct {
	ID      string
	Title   string
	Updated time.Time
}

// sessionOptions 给根会话记标题和最近使用时间；子 agent 的会话不进列表，不用记。
func sessionOptions(cfg *config.Config, st store.SessionStore) ([]kernel.Option, error) {
	opts := []kernel.Option{
		kernel.WithHook(kernel.UserPromptSubmit, "session_labels", func(ctx context.Context, in kernel.UserPromptSubmitInput) (kernel.UserPromptSubmitOutput, error) {
			if len(in.Path) > 0 || in.Session == nil || in.Session.Info().Labels[labelTitle] != "" {
				return kernel.UserPromptSubmitOutput{}, nil
			}
			for _, p := range in.Inputs {
				if p.Origin.Kind == message.OriginHuman && strings.TrimSpace(p.Text) != "" {
					return kernel.UserPromptSubmitOutput{}, in.Session.SetLabels(ctx, map[string]string{labelTitle: title(p.Text)})
				}
			}
			return kernel.UserPromptSubmitOutput{}, nil
		}),
		kernel.WithHook(kernel.TurnEnd, "session_labels", func(ctx context.Context, in kernel.TurnEndInput) (kernel.TurnEndOutput, error) {
			if len(in.Path) > 0 || in.Session == nil {
				return kernel.TurnEndOutput{}, nil
			}
			return kernel.TurnEndOutput{}, in.Session.SetLabels(ctx, map[string]string{labelUpdated: time.Now().UTC().Format(time.RFC3339Nano)})
		}),
	}
	if cfg.SessionID == "" {
		return opts, nil
	}
	lines, err := st.Load(context.Background(), cfg.SessionID)
	if err != nil {
		return nil, fmt.Errorf("session id %q: %w", cfg.SessionID, err)
	}
	if len(lines) > 0 {
		return nil, fmt.Errorf("session id %s is already in use", cfg.SessionID) // Claude Code 也不让重用
	}
	return append(opts, kernel.WithIDGenerator(&firstSessionID{id: cfg.SessionID, IDGenerator: kernel.RandomIDs()})), nil
}

// firstSessionID 让第一个新建的会话（新会话或 fork 出来的）用 --session-id 给的 id，子 agent 的会话照常生成。
type firstSessionID struct {
	kernel.IDGenerator
	id   string
	used atomic.Bool
}

func (g *firstSessionID) NewID(prefix string) string {
	if prefix == "ses" && g.used.CompareAndSwap(false, true) {
		return g.id
	}
	return g.IDGenerator.NewID(prefix)
}

func title(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if utf8.RuneCountInString(s) > 80 {
		s = string([]rune(s)[:79]) + "…"
	}
	return s
}

// Resume 重开存过的会话，和 NewSession 一样装上权限模式和它记下的「始终允许」，历史里碰过的文件算读过。
// 标签不改：内核恢复时沿用会话里记下的系统提示词，所以这个会话永远属于它创建时的那个 agent（dev-docs/17-main-agent.md）。
func (a *Agent) Resume(ctx context.Context, id string) (*kernel.Session, error) {
	sess, err := a.Agent.Resume(ctx, id, SessionOptions(a.cfg)...)
	if err != nil {
		return nil, err
	}
	a.ws.RestoreReads(id, sess.Messages())
	return a.attach(ctx, sess)
}

// ResumeFork 把存过的会话复制成一个新会话（--fork-session），标签、「始终允许」和读过的文件也跟过去，原会话不动。
// 原会话不装权限就复制：fork 会继承会话级规则，继承来的模式规则以后切模式时撤不掉。
// at 非空时只复制到这条输入之前（input id）。
func (a *Agent) ResumeFork(ctx context.Context, id, at string) (sess *kernel.Session, err error) {
	src, err := a.Agent.Resume(ctx, id, SessionOptions(a.cfg)...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := src.Close(ctx); cerr != nil && err == nil {
			err = cerr
		}
	}()
	var opts []kernel.ForkOption
	if at != "" {
		opts = append(opts, kernel.ForkAt(at))
	}
	sess, err = src.Fork(ctx, opts...)
	if err != nil {
		return nil, err
	}
	from := src.Info()
	labels := map[string]string{labelCwd: a.cfg.Workdir, labelTitle: from.Labels[labelTitle], labelUpdated: from.Labels[labelUpdated]}
	if g := from.Labels[labelAgent]; g != "" {
		labels[labelAgent] = g // 分叉出来的会话照旧按原来的主 agent 装配（它的系统提示词也是从原会话复制的）
	}
	if err := sess.SetLabels(ctx, labels); err != nil {
		_ = sess.Close(ctx)
		return nil, err
	}
	if err := perm.CopyAllow(a.cfg.SessionsDir(), from.SessionID, sess.Info().SessionID); err != nil {
		_ = sess.Close(ctx)
		return nil, err
	}
	a.ws.RestoreReads(sess.Info().SessionID, sess.Messages())
	return a.attach(ctx, sess)
}

// Sessions 列出在当前工作目录说过话的会话，最近用过的在前。
func (a *Agent) Sessions(ctx context.Context) ([]SessionSummary, error) {
	found, err := a.FindSessions(ctx, map[string]string{labelCwd: a.cfg.Workdir})
	if err != nil {
		return nil, err
	}
	return summarize(found), nil
}

// StoredSessions 不装配 agent 就读出会话列表：--continue / --resume 要在选主 agent 之前知道恢复哪个会话（dev-docs/17-main-agent.md）。
func StoredSessions(cfg *config.Config) ([]SessionSummary, error) {
	ls, ok := jsonl.New(cfg.SessionsDir()).(store.LabelStore)
	if !ok {
		return nil, nil
	}
	recs, err := ls.FindLabels(context.Background(), map[string]string{labelCwd: cfg.Workdir})
	if err != nil {
		return nil, err
	}
	var found []kernel.SessionLabels
	for _, r := range recs {
		if r.ParentSessionID == "" { // 子 agent 和旁路会话不进列表
			found = append(found, kernel.SessionLabels{SessionID: r.SessionID, Labels: r.Labels})
		}
	}
	return summarize(found), nil
}

// summarize 把存过的会话排成 --resume 列表：没说过话的不要，最近用过的在前。
func summarize(found []kernel.SessionLabels) []SessionSummary {
	var out []SessionSummary
	for _, s := range found {
		if s.Labels[labelTitle] == "" {
			continue // 没说过话的会话恢复了也没用
		}
		t, _ := time.Parse(time.RFC3339Nano, s.Labels[labelUpdated])
		out = append(out, SessionSummary{ID: s.SessionID, Title: s.Labels[labelTitle], Updated: t})
	}
	slices.SortStableFunc(out, func(x, y SessionSummary) int {
		return cmp.Or(y.Updated.Compare(x.Updated), strings.Compare(y.ID, x.ID))
	})
	return out
}
