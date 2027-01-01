// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection/projectiontest"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// harness is one agent's log on Postgres, appended with the projection's
// apply hook. When the test ends it checks that the projection rebuilt from
// the log equals the stored one (section 12).
type harness struct {
	t     *testing.T
	ctx   context.Context
	db    *storetest.DB
	log   eventstore.Log
	agent string
	clock time.Time
	gone  bool
}

func newHarness(t *testing.T) *harness {
	db := storetest.Open(t, storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()}, directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: livefacts.MigrationService, FS: livefacts.Migrations()})
	agent := ids.New("agt")
	h := &harness{
		t:     t,
		ctx:   context.Background(),
		db:    db,
		log:   db.Store(eventstore.Options{}, projection.Apply).Log(agent),
		agent: agent,
		clock: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}
	t.Cleanup(h.checkRebuild)
	return h
}

type opt func(*corev1.Event)

func session(s string) opt { return func(e *corev1.Event) { e.SessionId = &s } }
func turn(thread, turn string) opt {
	return func(e *corev1.Event) { e.ThreadId, e.TurnId = &thread, &turn }
}
func cause(id string) opt  { return func(e *corev1.Event) { e.Cause = &id } }
func actor(typ string) opt { return func(e *corev1.Event) { e.Actor = &corev1.Actor{Kind: typ} } }

func (h *harness) ev(typ string, data *corev1.EventData, opts ...opt) *corev1.Event {
	h.t.Helper()
	h.clock = h.clock.Add(time.Second)
	e := &corev1.Event{Id: ids.New("evt"), Type: typ, OccurredAt: corejson.FormatTime(h.clock), Data: data}
	for _, o := range opts {
		o(e)
	}
	return e
}

func (h *harness) tryAppend(events ...*corev1.Event) error {
	return h.log.Change(h.ctx, func(tx *eventstore.Tx) error { return tx.Append(h.ctx, events...) })
}

func (h *harness) append(events ...*corev1.Event) {
	h.t.Helper()
	if err := h.tryAppend(events...); err != nil {
		h.t.Fatalf("append of %d events: %v", len(events), err)
	}
}

// refused appends events that must be refused, and checks that nothing was
// appended.
func (h *harness) refused(events ...*corev1.Event) {
	h.t.Helper()
	before, err := h.log.Head(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.tryAppend(events...); !errors.Is(err, projection.ErrRefused) {
		h.t.Fatalf("append of %d events = %v, want ErrRefused", len(events), err)
	}
	if after, _ := h.log.Head(h.ctx); after != before {
		h.t.Fatalf("a refused append changed the head: %+v to %+v", before, after)
	}
}

var tables = []struct{ name, order string }{
	{"gw_agent_state", "agent_id"},
	{"gw_sessions", "session_id"},
	{"gw_view_objects", "session_id, kind, id"},
	{"gw_message_ids", "message_id"},
}

func dump(ctx context.Context, t *testing.T, tx pgx.Tx, agentID string) map[string]string {
	out := map[string]string{}
	for _, tb := range tables {
		var s string
		if err := tx.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY `+tb.order+`), '[]')::text FROM `+tb.name+` t WHERE agent_id = $1`, agentID).Scan(&s); err != nil {
			t.Fatalf("dump %s: %v", tb.name, err)
		}
		out[tb.name] = s
	}
	return out
}

func (h *harness) checkRebuild() {
	t := h.t
	if h.gone {
		return
	}
	tx, err := h.db.Pool.Begin(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(h.ctx)
	stored := dump(h.ctx, t, tx, h.agent)
	if err := projectiontest.Replay(h.ctx, tx, h.agent); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	rebuilt := dump(h.ctx, t, tx, h.agent)
	for _, tb := range tables {
		if stored[tb.name] != rebuilt[tb.name] {
			t.Errorf("%s rebuilt from the log differs:\nstored  %s\nrebuilt %s", tb.name, stored[tb.name], rebuilt[tb.name])
		}
	}
}

func (h *harness) session(s string) *projection.Session {
	h.t.Helper()
	st, err := projection.ReadSession(h.ctx, h.db.Pool, s)
	if err != nil || st == nil {
		h.t.Fatalf("read session %s: %v, %v", s, st, err)
	}
	return st
}

func (h *harness) state(s string) *linkv1.SessionState {
	h.t.Helper()
	st, err := projection.SessionState(h.ctx, h.db.Pool, s, 0)
	if err != nil {
		h.t.Fatalf("read the state of %s: %v", s, err)
	}
	return st
}

func (h *harness) running(s string) bool {
	h.t.Helper()
	turn := h.state(s).MainTurn
	return turn != nil && turn.End == nil
}

func (h *harness) pending(s string) string {
	h.t.Helper()
	var asked, out []string
	for _, e := range h.stored() {
		if e.GetSessionId() == s && e.GetType() == "session.question.asked" {
			asked = append(asked, e.GetId())
		}
	}
	for _, id := range asked {
		q, err := projection.PendingQuestion(h.ctx, h.db.Pool, s, id)
		if err != nil {
			h.t.Fatal(err)
		}
		if q != nil && !q.Answered {
			out = append(out, q.ID+"@"+q.ThreadID)
		}
	}
	return strings.Join(out, ",")
}

func (h *harness) queuedIDs(s string) string {
	h.t.Helper()
	var out []string
	for _, q := range h.state(s).Queued {
		out = append(out, q.Message.Id)
	}
	return strings.Join(out, ",")
}

func (h *harness) sandboxChange(s string) string {
	h.t.Helper()
	c := h.state(s).SandboxChange
	return fmt.Sprintf("%s %s %v", c.GetEventId(), c.GetReason(), c.GetNoticed())
}

func (h *harness) row(query string, args ...any) string {
	h.t.Helper()
	var s *string
	if err := h.db.Pool.QueryRow(h.ctx, query, args...).Scan(&s); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	if s == nil {
		return "<nil>"
	}
	return *s
}

func ptr[T any](v T) *T { return &v }

// Data builders.

func created(version int64) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{TemplateVersion: &version, Metadata: &structpb.Struct{}}}}
}

func sessionCreated(key *string, model *string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{
		Harness:    "claude-code",
		Config:     &corev1.LayerConfig{Model: model},
		Metadata:   &structpb.Struct{Fields: map[string]*structpb.Value{"title": structpb.NewStringValue("a")}},
		ExternalId: key,
	}}}
}

func empty(typ string) *corev1.EventData {
	d := &corev1.EventData{}
	switch typ {
	case "agent.lifecycle.deleted":
		d.Data = &corev1.EventData_AgentLifecycleDeleted{AgentLifecycleDeleted: &corev1.AgentLifecycleDeletedData{}}
	case "session.lifecycle.deleted":
		d.Data = &corev1.EventData_SessionLifecycleDeleted{SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}
	case "agent.sandbox.recreated":
		d.Data = &corev1.EventData_AgentSandboxRecreated{AgentSandboxRecreated: &corev1.AgentSandboxRecreatedData{}}
	case "agent.sandbox.rolled_back":
		d.Data = &corev1.EventData_AgentSandboxRolledBack{AgentSandboxRolledBack: &corev1.AgentSandboxRolledBackData{SnapshotAt: "2026-12-03T09:15:00.000Z"}}
	}
	return d
}

func queued(m *corev1.Message) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}
}

func userText(id, text string) *corev1.Message {
	return &corev1.Message{Id: id, Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}, Metadata: &structpb.Struct{}}
}

func notice(id, reason string) *corev1.Message {
	return &corev1.Message{Id: id, Kind: "system", Content: &corev1.Message_System{System: &corev1.SystemContent{Text: "notice", Reason: reason}}, Metadata: &structpb.Struct{}}
}

func accepted(id string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: id}}}
}

func turnStarted(origin string, continues *string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: &origin, Triggers: []*corev1.Trigger{}, Continues: continues}}}
}

func child() *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: ptr("main")}}}
}

func turnEnded(outcome string, reason *string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: outcome, Reason: reason}}}
}

func updated(from, to *corev1.LayerConfig) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionConfigUpdated{SessionConfigUpdated: &corev1.SessionConfigUpdatedData{From: from, To: to}}}
}

func applied(config *corev1.Config, refused map[string]string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionConfigApplied{SessionConfigApplied: &corev1.SessionConfigAppliedData{Config: config, Refused: refused}}}
}

func TestScenario(t *testing.T) {
	h := newHarness(t)
	const s1, s2 = "ses_one", "ses_two"

	h.refused(h.ev("agent.daemon.upgraded", &corev1.EventData{Data: &corev1.EventData_AgentDaemonUpgraded{AgentDaemonUpgraded: &corev1.AgentDaemonUpgradedData{From: "1", To: "2"}}}))
	h.append(h.ev("agent.lifecycle.created", created(3), actor("user")))
	h.refused(h.ev("agent.lifecycle.created", created(3)))

	directorytest.Accept(t, h.db.Pool, h.agent, &linkv1.Definition{Config: &corev1.Config{Model: ptr("claude-opus-5-5"),
		McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://x", Enabled: true}}}})

	// A send creates a session in the same append as its first message.
	sc := h.ev("session.lifecycle.created", sessionCreated(ptr("k1"), ptr("claude-sonnet-5-5")), session(s1), actor("user"))
	m1 := h.ev("message.queued", queued(userText("msg_1", "hello\u0000world")), session(s1), actor("user"))
	h.append(sc, m1)
	h.refused(h.ev("session.lifecycle.created", sessionCreated(ptr("k1"), nil), session(s2)))
	noHarness := sessionCreated(nil, nil)
	noHarness.GetSessionLifecycleCreated().Harness = ""
	h.refused(h.ev("session.lifecycle.created", noHarness, session(s2)))
	h.refused(h.ev("message.queued", queued(userText("msg_1", "again")), session(s1)))
	h.refused(h.ev("message.queued", queued(userText("msg_x", "x")), session("ses_unknown")))

	if got := h.row(`SELECT created_seq::text FROM gw_sessions WHERE session_id = $1`, s1); got != "2" {
		t.Fatalf("created_seq = %s, want 2", got)
	}
	if s := h.session(s1); s.Harness != "claude-code" || !proto.Equal(s.Own, &corev1.LayerConfig{Model: ptr("claude-sonnet-5-5")}) {
		t.Fatalf("harness and session layer = %s %v", s.Harness, s.Own)
	}

	own := &corev1.LayerConfig{Model: ptr("claude-sonnet-5-5"), PermissionMode: ptr("auto")}
	h.append(h.ev("session.config.updated", updated(&corev1.LayerConfig{Model: ptr("claude-sonnet-5-5")}, own), session(s1), actor("user")))
	plugin := &corev1.LayerPlugin{Entry: &corev1.LayerPlugin_Full{Full: &corev1.PluginConfig{Name: "fmt"}}}
	h.refused(h.ev("session.config.updated", updated(own, &corev1.LayerConfig{Plugins: []*corev1.LayerPlugin{plugin, plugin}}), session(s1)))
	h.append(h.ev("session.metadata.updated", &corev1.EventData{Data: &corev1.EventData_SessionMetadataUpdated{SessionMetadataUpdated: &corev1.SessionMetadataUpdatedData{
		Changes: map[string]*corev1.FieldChange{
			"title": {From: structpb.NewStringValue("a"), To: structpb.NewStringValue("b")},
			"pin":   {From: structpb.NewNullValue(), To: structpb.NewBoolValue(true)},
		},
	}}}, session(s1), actor("user")))

	h.append(h.ev("session.thread.started", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "main", HarnessSessionId: ptr("hs_1")}}}, session(s1), turn("main", "")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s1), turn("main", "trn_1"), actor("user")))
	h.refused(h.ev("session.turn.started", turnStarted("user", nil), session(s1), turn("main", "trn_x")))
	h.append(h.ev("message.accepted", accepted("msg_1"), session(s1), turn("main", "trn_1"), cause(m1.Id), actor("user")))
	h.refused(h.ev("message.accepted", accepted("msg_1"), session(s1), turn("main", "trn_1")))

	// Child-thread turns are not the main turn.
	h.refused(h.ev("session.turn.started", turnStarted("harness", nil), session(s1), turn("thr_child", "trn_c")))
	h.append(h.ev("session.thread.started", child(), session(s1), turn("thr_child", "trn_1")))
	h.append(h.ev("session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{Triggers: []*corev1.Trigger{}}}}, session(s1), turn("thr_child", "trn_c")))

	st := h.session(s1).Config
	if !h.running(s1) || h.pending(s1) != "" || st.GetModel() != "claude-sonnet-5-5" || st.GetPermissionMode() != "auto" ||
		len(st.GetMcpServers()) != 1 || st.GetMcpServers()[0].GetName() != "github" {
		t.Fatalf("session config = %v, running %v, pending %q", st, h.running(s1), h.pending(s1))
	}
	if got := h.state(s1).MainTurn; got.TurnId != "trn_1" || got.Origin != "user" || h.queuedIDs(s1) != "" {
		t.Fatalf("main turn = %v, queued %s", got, h.queuedIDs(s1))
	}

	refused := map[string]string{"permissionMode": "refused"}
	for _, env := range []map[string]string{{"A": "1", "B": "2"}, {"A": "1", "C": "3"}} {
		h.append(h.ev("session.config.applied", applied(&corev1.Config{Model: ptr("claude-opus-5-5"), Env: env, PermissionMode: ptr("auto")}, refused), session(s1)))
		if got := h.state(s1).LastApplied; !proto.Equal(got, &corev1.Config{Model: ptr("claude-opus-5-5"), Env: env}) {
			t.Fatalf("last_applied = %v", got)
		}
	}

	// A crash end, its continuation notice and the continuation.
	end := h.ev("session.turn.ended", turnEnded("interrupted", ptr("daemon_crash")), session(s1), turn("main", "trn_1"))
	h.refused(h.ev("session.turn.ended", turnEnded("completed", nil), session(s1), turn("main", "trn_other")))
	h.append(end)
	h.refused(h.ev("session.turn.ended", turnEnded("completed", nil), session(s1), turn("main", "trn_1")))
	h.append(h.ev("message.queued", queued(notice("msg_n1", "interrupted")), session(s1), cause(end.Id)))
	if got := h.state(s1).MainTurn; !got.Continued {
		t.Fatalf("not continued: %v", got)
	}
	if h.running(s1) || h.queuedIDs(s1) != "msg_n1" {
		t.Fatalf("session after the end: running %v, queued %s", h.running(s1), h.queuedIDs(s1))
	}
	h.append(h.ev("session.turn.started", turnStarted("system", ptr("trn_1")), session(s1), turn("main", "trn_2")),
		h.ev("message.accepted", accepted("msg_n1"), session(s1), turn("main", "trn_2")))
	if got := h.state(s1).MainTurn.GetContinuesReason(); got != "daemon_crash" {
		t.Fatalf("continues_reason = %s", got)
	}

	// The next version, and the session's own model cleared with it.
	directorytest.Accept(t, h.db.Pool, h.agent, &linkv1.Definition{Config: &corev1.Config{Model: ptr("claude-haiku-5")}})
	h.append(h.ev("session.config.updated", updated(own, &corev1.LayerConfig{PermissionMode: ptr("auto")}), session(s1), actor("user")))
	if s := h.session(s1); s.Config.GetModel() != "claude-haiku-5" || s.Config.GetPermissionMode() != "auto" || len(s.Config.GetMcpServers()) != 0 {
		t.Fatalf("the session runs with %v", s.Config)
	}

	h.append(h.ev("agent.daemon.upgraded", &corev1.EventData{Data: &corev1.EventData_AgentDaemonUpgraded{AgentDaemonUpgraded: &corev1.AgentDaemonUpgradedData{From: "0.1.0", To: "0.1.1"}}}))
	h.append(h.ev("agent.sandbox.rebooted", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "daemon_hung"}}}))

	// A recreated sandbox and its notice.
	rec := h.ev("agent.sandbox.recreated", empty("agent.sandbox.recreated"), actor("user"))
	h.append(rec)
	if st, got := h.state(s1), h.sandboxChange(s1); st.HarnessSessionId != nil || got != rec.Id+" recreated false" {
		t.Fatalf("session after recreate = %v %s", st.HarnessSessionId, got)
	}
	h.append(h.ev("message.queued", queued(notice("msg_n2", "recreated")), session(s1), cause(rec.Id)))
	if got := h.sandboxChange(s1); got != rec.Id+" recreated true" {
		t.Fatalf("noticed = %s", got)
	}

	// A deleted session takes nothing more, and frees its key.
	h.append(h.ev("session.lifecycle.deleted", empty("session.lifecycle.deleted"), session(s1), actor("user")))
	h.refused(h.ev("message.accepted", accepted("msg_n2"), session(s1), turn("main", "trn_2")))
	if !h.session(s1).Deleted {
		t.Fatal("the deleted session reads as live")
	}
	h.append(h.ev("session.lifecycle.created", sessionCreated(ptr("k1"), nil), session(s2), actor("user")))
	if got := h.row(`SELECT created_seq::text FROM gw_sessions WHERE session_id = $1`, s2); got == "<nil>" {
		t.Fatal("no created_seq")
	}

	// A deleted agent's log takes nothing more.
	h.append(h.ev("agent.lifecycle.deleted", empty("agent.lifecycle.deleted"), actor("user")))
	h.refused(h.ev("session.lifecycle.deleted", empty("session.lifecycle.deleted"), session(s2)))
	if a, err := projection.ReadAgent(h.ctx, h.db.Pool, h.agent); err != nil || a.Live() {
		t.Fatalf("a deleted agent reads as live: %+v, %v", a, err)
	}
}

func TestARecreateNotNoticedStaysWhenARollbackFollows(t *testing.T) {
	for _, tc := range []struct {
		name, first, then string
		noticed           bool
		kept              int
	}{
		{"recreated, then rolled back", "recreated", "rolled_back", false, 0},
		{"rolled back, then recreated", "rolled_back", "recreated", false, 1},
		{"rolled back twice", "rolled_back", "rolled_back", false, 1},
		{"recreated and noticed, then rolled back", "recreated", "rolled_back", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			const s1, s2 = "ses_one", "ses_two"
			h.append(h.ev("agent.lifecycle.created", created(1), actor("user")))
			h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s1), actor("user")))
			reasons := []string{tc.first, tc.then}
			first := h.ev("agent.sandbox."+tc.first, empty("agent.sandbox."+tc.first))
			h.append(first)
			if tc.noticed {
				h.append(h.ev("message.queued", queued(notice("msg_n", tc.first)), session(s1), cause(first.Id)))
			}
			h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s2), actor("user")))
			then := h.ev("agent.sandbox."+tc.then, empty("agent.sandbox."+tc.then))
			h.append(then)
			for s, kept := range map[string]int{s1: tc.kept, s2: 1} {
				want := []string{first.Id, then.Id}[kept] + " " + reasons[kept] + " false"
				if got := h.sandboxChange(s); got != want {
					t.Errorf("%s keeps %s, want %s", s, got, want)
				}
			}
		})
	}
}

// TestBatchIsCheckedInOrder checks that a batch's later events see the
// effects of its earlier ones, and that one refused event refuses the whole
// batch.
func TestBatchIsCheckedInOrder(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1)))
	sc := h.ev("session.lifecycle.created", sessionCreated(nil, nil), session("ses_a"))
	q := h.ev("message.queued", queued(userText("msg_1", "x")), session("ses_a"))
	bad := h.ev("message.accepted", accepted("msg_unknown"), session("ses_a"), turn("main", "trn_1"))
	err := h.tryAppend(sc, q, bad)
	var re *projection.RefusedError
	if !errors.As(err, &re) || re.Index != 2 || re.EventID != bad.Id {
		t.Fatalf("append = %v, want event 2 refused", err)
	}
	h.append(sc, q)
	if got := h.queuedIDs("ses_a"); got != "msg_1" {
		t.Fatalf("queued = %s", got)
	}
}

// What follows from an event is written in the transaction that appends it, be it the store's or a caller's own: when that is
// rolled back, none of it was there for anybody.
func TestARolledBackCallerLeavesNothing(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1)),
		h.ev("session.lifecycle.created", sessionCreated(nil, nil), session("ses_a")),
		h.ev("session.turn.started", turnStarted("user", nil), session("ses_a"), turn("main", "trn_1")))
	written := map[string]string{"gw_agents": "agent_id", "gw_events": "agent_id", "river_job": "args->>'agentId'"}
	for _, tb := range tables {
		written[tb.name] = "agent_id"
	}
	read := func(q projection.Querier) map[string]string {
		out := map[string]string{}
		for table, agent := range written {
			var rows string
			if err := q.QueryRow(h.ctx, `SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY to_jsonb(t)), '[]')::text FROM `+table+` t WHERE `+agent+` = $1`, h.agent).Scan(&rows); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			out[table] = rows
		}
		return out
	}
	message := h.ev("message.queued", queued(userText("msg_1", "hi")), session("ses_a"), actor("user"))
	question := h.ev("session.question.asked", asked("a"), session("ses_a"), turn("main", "trn_1"), actor("agent"))
	before, refused := read(h.db.Pool), errors.New("the caller changed its mind")
	for name, change := range map[string]func(do func(tx *eventstore.Tx) error) error{
		"the store's transaction": func(do func(tx *eventstore.Tx) error) error { return h.log.Change(h.ctx, do) },
		"the caller's own transaction": func(do func(tx *eventstore.Tx) error) error {
			return changes.BeginFunc(h.ctx, h.db.Pool, func(tx *changes.Tx) error {
				held, err := h.log.Hold(h.ctx, tx)
				if err != nil {
					return err
				}
				return do(held)
			})
		},
	} {
		if err := change(func(tx *eventstore.Tx) error {
			if err := tx.Append(h.ctx, message, question); err != nil {
				return err
			}
			within, outside := read(tx), read(h.db.Pool)
			for table := range written {
				if within[table] == before[table] {
					t.Errorf("%s: %s does not change with the events", name, table)
				}
				if outside[table] != before[table] {
					t.Errorf("%s: a reader sees %s before the commit", name, table)
				}
			}
			return refused
		}); !errors.Is(err, refused) {
			t.Fatalf("%s: %v", name, err)
		}
		if after := read(h.db.Pool); !maps.Equal(after, before) {
			t.Errorf("%s was rolled back and left something:\nbefore %v\nafter  %v", name, before, after)
		}
	}
	h.append(message, question)
	events, _, err := h.log.Read(h.ctx, eventstore.ReadOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var offsets []int64
	for _, ev := range events {
		offsets = append(offsets, ev.Seq)
	}
	if !slices.Equal(offsets, []int64{1, 2, 3, 4, 5}) {
		t.Fatalf("the offsets are %v: a rolled back append left a gap", offsets)
	}
}

// TestPurge checks that Purge leaves none of an agent's rows.
func TestPurge(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1)))
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session("ses_a")),
		h.ev("message.queued", queued(userText("msg_1", "x")), session("ses_a")),
		h.ev("session.turn.started", turnStarted("user", nil), session("ses_a"), turn("main", "trn_1")))
	tx, err := h.db.Pool.Begin(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(h.ctx)
	if err := projection.Purge(h.ctx, tx, h.agent); err != nil {
		t.Fatal(err)
	}
	for name, rows := range dump(h.ctx, t, tx, h.agent) {
		if rows != "[]" {
			t.Errorf("%s keeps rows after purge: %s", name, rows)
		}
	}
}

// TestNULInTextColumns: a codec-produced event whose
// strings hold NUL must not block the log at the projection's text columns,
// which Postgres refuses NUL in as it does in jsonb. The projection folds
// the data as the log stores it, with U+FFFD in place of each NUL, so the
// rebuild check at the end compares the same values.
func TestNULInTextColumns(t *testing.T) {
	h := newHarness(t)
	const s1 = "ses_a"
	h.append(h.ev("agent.lifecycle.created", created(1)))
	h.append(h.ev("agent.sandbox.rebooted", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "hung\u0000y \\u0000"}}}))
	h.append(h.ev("agent.daemon.upgraded", &corev1.EventData{Data: &corev1.EventData_AgentDaemonUpgraded{AgentDaemonUpgraded: &corev1.AgentDaemonUpgradedData{From: "1", To: "2\u0000"}}}))
	h.append(h.ev("session.lifecycle.created", &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{
		Harness: "codex", Config: &corev1.LayerConfig{}, Metadata: &structpb.Struct{}, ExternalId: ptr("k\u0000"), Cwd: ptr("/w\u0000"),
	}}}, session(s1)))
	h.append(h.ev("session.thread.started", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "main", HarnessSessionId: ptr("hs\u0000")}}}, session(s1), turn("main", "")))
	h.append(h.ev("session.turn.started", turnStarted("user\u0000", nil), session(s1), turn("main", "trn_1")))
	h.append(h.ev("session.turn.ended", turnEnded("interrupted\u0000", ptr("crash\u0000")), session(s1), turn("main", "trn_1")))

	for _, c := range []struct{ query, want string }{
		{`SELECT reboot_reason FROM gw_agent_state WHERE agent_id = $1`, "hung\uFFFDy \\u0000"},
		{`SELECT key || ' ' || cwd FROM gw_sessions WHERE agent_id = $1`, "k\uFFFD /w\uFFFD"},
	} {
		if got := h.row(c.query, h.agent); got != c.want {
			t.Errorf("%s = %q, want %q", c.query, got, c.want)
		}
	}
	st := h.state(s1)
	if got := st.GetHarnessSessionId() + " " + st.MainTurn.Origin + " " + st.MainTurn.End.Outcome + " " + st.MainTurn.End.GetReason(); got != "hs\uFFFD user\uFFFD interrupted\uFFFD crash\uFFFD" {
		t.Errorf("the session's state = %q", got)
	}
}

func TestTurnChecks(t *testing.T) {
	h := newHarness(t)
	const s = "ses_turns"
	h.append(h.ev("agent.lifecycle.created", created(1), actor("user")))
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s), actor("user")))
	msg := func() *corev1.EventData {
		return &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: userText(ids.New("msg"), "x")}}}
	}
	childStarted := func() *corev1.EventData {
		return &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "subagent"}}}
	}

	h.refused(h.ev("message.created", msg(), session(s), turn("main", "trn_none")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("main", "trn_main")))
	h.append(h.ev("message.created", msg(), session(s), turn("main", "trn_main")))

	// A child thread: one open turn at a time, nothing after its end. A
	// new turn replaces an open one that never got its end.
	h.append(h.ev("session.thread.started", childStarted(), session(s), turn("sub_1", "trn_c0")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("sub_1", "trn_c0")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("sub_1", "trn_c1")))
	h.refused(h.ev("message.created", msg(), session(s), turn("sub_1", "trn_c0")))
	h.refused(h.ev("message.created", msg(), session(s), turn("sub_1", "trn_other")))
	h.append(h.ev("message.created", msg(), session(s), turn("sub_1", "trn_c1")))
	h.append(h.ev("session.turn.ended", turnEnded("completed", nil), session(s), turn("sub_1", "trn_c1")))
	h.refused(h.ev("message.created", msg(), session(s), turn("sub_1", "trn_c1")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("sub_1", "trn_c2")))

	// An interrupted main turn takes its session's child turns with it.
	h.append(h.ev("session.turn.ended", turnEnded("interrupted", ptr("daemon_crash")), session(s), turn("main", "trn_main")))
	h.refused(h.ev("message.created", msg(), session(s), turn("main", "trn_main")))
	h.refused(h.ev("message.created", msg(), session(s), turn("sub_1", "trn_c2")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("sub_1", "trn_c3")))

	// A task's end is recorded on its thread after the turn ended.
	h.append(h.ev("session.task.ended", &corev1.EventData{Data: &corev1.EventData_SessionTaskEnded{SessionTaskEnded: &corev1.SessionTaskEndedData{TaskId: "task_1", Outcome: "completed"}}}, session(s), turn("main", "trn_main")))

	h.append(h.ev("session.lifecycle.deleted", empty("session.lifecycle.deleted"), session(s), actor("user")))
	err := h.tryAppend(h.ev("message.created", msg(), session(s)))
	var r *projection.RefusedError
	if !errors.As(err, &r) || r.Reason != projection.ReasonSessionDeleted {
		t.Fatalf("append to a deleted session = %v, want reason %s", err, projection.ReasonSessionDeleted)
	}
}

// A planned restart with no open main turn writes no event, so a child
// thread's turn the restart killed stays recorded open. The harness may
// use the same child thread id again: a new session.thread.started, or a
// turn start on the thread, clears the stale turn, and the reused thread
// is accepted.
func TestReusedChildThread(t *testing.T) {
	h := newHarness(t)
	const s = "ses_reused"
	h.append(h.ev("agent.lifecycle.created", created(1), actor("user")))
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session(s), actor("user")))
	msg := func() *corev1.EventData {
		return &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: userText(ids.New("msg"), "x")}}}
	}
	childStarted := func() *corev1.EventData {
		return &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "subagent"}}}
	}

	// Before the restart: a completed main turn, and two child threads
	// whose turns never got an end.
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("main", "trn_main")))
	for _, th := range []string{"sub_1", "sub_2"} {
		h.append(h.ev("session.thread.started", childStarted(), session(s), turn(th, "trn_"+th+"_old")))
		h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn(th, "trn_"+th+"_old")))
	}
	h.append(h.ev("session.turn.ended", turnEnded("completed", nil), session(s), turn("main", "trn_main")))

	// After it: sub_1 starts again with the same id, sub_2 starts a turn.
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("main", "trn_main2")))
	h.append(h.ev("session.thread.started", childStarted(), session(s), turn("sub_1", "trn_sub_1_new")))
	h.refused(h.ev("message.created", msg(), session(s), turn("sub_1", "trn_sub_1_old")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("sub_1", "trn_sub_1_new")))
	h.append(h.ev("message.created", msg(), session(s), turn("sub_1", "trn_sub_1_new")))

	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("sub_2", "trn_sub_2_new")))
	h.refused(h.ev("message.created", msg(), session(s), turn("sub_2", "trn_sub_2_old")))
	h.append(h.ev("message.created", msg(), session(s), turn("sub_2", "trn_sub_2_new")))

	// A thread with no recorded turn takes a turn start too.
	h.append(h.ev("session.turn.ended", turnEnded("completed", nil), session(s), turn("sub_2", "trn_sub_2_new")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session(s), turn("sub_2", "trn_sub_2_next")))
	h.append(h.ev("message.created", msg(), session(s), turn("sub_2", "trn_sub_2_next")))
}

func (h *harness) publish(key string, opts ...opt) {
	h.t.Helper()
	e := h.ev("message.partial", &corev1.EventData{Data: &corev1.EventData_MessagePartial{MessagePartial: &corev1.MessagePartialData{MessageId: key, Kind: "assistant.text"}}}, opts...)
	if err := h.log.Publish(h.ctx, 0, eventstore.LiveFrame{Key: key, Event: e}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) live() string {
	h.t.Helper()
	return h.row(`SELECT coalesce(string_agg(key, ' ' ORDER BY key), '') FROM gw_live WHERE agent_id = $1`, h.agent)
}

func TestLiveEnds(t *testing.T) {
	h := newHarness(t)
	h.append(h.ev("agent.lifecycle.created", created(1), actor("user")))
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session("ses_1"), actor("user")))
	h.append(h.ev("session.lifecycle.created", sessionCreated(nil, nil), session("ses_2"), actor("user")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session("ses_1"), turn("main", "trn_1")))
	h.append(h.ev("session.turn.started", turnStarted("user", nil), session("ses_2"), turn("main", "trn_2")))
	h.append(h.ev("session.thread.started", child(), session("ses_1"), turn("sub-1", "trn_1")))
	h.append(h.ev("session.turn.started", turnStarted("harness", nil), session("ses_1"), turn("sub-1", "trn_c")))
	h.publish("msg_a", session("ses_1"), turn("main", "trn_1"))
	h.publish("msg_call", session("ses_1"), turn("main", "trn_1"))
	h.publish("msg_b", session("ses_1"), turn("main", "trn_1"))
	h.publish("msg_c", session("ses_1"), turn("sub-1", "trn_c"))
	h.publish("msg_d", session("ses_2"), turn("main", "trn_2"))

	result := &corev1.Message{Id: "msg_a", Kind: "assistant.tool_result", ReplyTo: &corev1.MessageRef{MessageId: "msg_call"}, Metadata: &structpb.Struct{},
		Content: &corev1.Message_ToolResult{ToolResult: &corev1.ToolResultContent{Tool: "shell", Output: structpb.NewStringValue("ok")}}}
	h.append(h.ev("message.created", &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: result}}},
		session("ses_1"), turn("main", "trn_1"), actor("agent")))
	if got := h.live(); got != "msg_b msg_c msg_d" {
		t.Fatalf("after the result: %q, want the message's and the call's frames ended", got)
	}
	h.append(h.ev("session.turn.ended", turnEnded("completed", nil), session("ses_2"), turn("main", "trn_2")))
	if got := h.live(); got != "msg_b msg_c" {
		t.Fatalf("after ses_2's turn ended: %q", got)
	}
	h.append(h.ev("session.turn.ended", turnEnded("interrupted", ptr("sandbox_lost")), session("ses_1"), turn("main", "trn_1")))
	if got := h.live(); got != "" {
		t.Fatalf("after an interrupted main turn: %q, want its child threads' frames ended too", got)
	}

	h.append(h.ev("session.turn.started", turnStarted("user", nil), session("ses_1"), turn("main", "trn_3")))
	h.append(h.ev("session.turn.started", turnStarted("harness", nil), session("ses_1"), turn("sub-1", "trn_e")))
	h.publish("msg_e", session("ses_1"), turn("sub-1", "trn_e"))
	h.publish("msg_f", session("ses_1"), turn("main", "trn_3"))
	h.append(h.ev("session.thread.ended", &corev1.EventData{Data: &corev1.EventData_SessionThreadEnded{SessionThreadEnded: &corev1.SessionThreadEndedData{Outcome: "completed"}}},
		session("ses_1"), turn("sub-1", "trn_e")))
	if got := h.live(); got != "msg_f" {
		t.Fatalf("after the child thread ended: %q", got)
	}
	h.publish("msg_g", session("ses_2"), turn("main", "trn_2"))
	h.append(h.ev("session.lifecycle.deleted", empty("session.lifecycle.deleted"), session("ses_1"), actor("user")))
	if got := h.live(); got != "msg_g" {
		t.Fatalf("after ses_1 was deleted: %q", got)
	}
	h.append(h.ev("agent.sandbox.lost", &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "gone"}}}))
	if got := h.live(); got != "" {
		t.Fatalf("after the sandbox was lost: %q", got)
	}
}
