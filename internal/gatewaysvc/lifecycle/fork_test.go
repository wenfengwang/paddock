// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection/projectiontest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/viewstore"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

var forkLog = map[string]bool{"gw_events": true, "gw_agents": true}

var forkCopied = map[string]bool{
	"gw_agent_state": true, "gw_sessions": true, "gw_view_objects": true, "gw_message_ids": true, "gw_agent_lifecycle": true,
	"gw_agent_projects": true, "gw_agent_directory": true, "gw_agent_commits": true, "gw_agent_skills": true, "gw_agent_packs": true,
}

var forkNotCopied = map[string]bool{
	"gw_links": true, "gw_live": true,
	"gw_receipts": true, "gw_fork_ended": true, "gw_session_live": true,
	"gw_agent_harness": true, "gw_inbox_entries": true, "gw_inbox_events": true, "gw_inbox_ids": true,
}

var forkRandom = []string{"position"}

const forkProject = "prj_fork"

type forkSource struct {
	t      *testing.T
	ctx    context.Context
	db     *storetest.DB
	store  *eventstore.Store
	svc    *lifecycle.Service
	client svcv1.SandboxesClient
	agent  string
	target string
	op     string
	at     time.Time
	// forked is the next answers to a fork's first commit; none left is nil.
	forked []error
}

func newForkSource(t *testing.T) *forkSource {
	ctx := context.Background()
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: inbox.MigrationService, FS: inbox.Migrations()},
		storetest.Migrations{Service: public.MigrationService, FS: public.Migrations()},
		storetest.Migrations{Service: livefacts.MigrationService, FS: livefacts.Migrations()},
	)
	store := db.Store(eventstore.Options{}, projection.Apply)
	f := &forkSource{}
	svc := lifecycle.New(lifecycle.Options{Store: store, Pool: db.Pool, Forked: f.commitOfTheFork})
	*f = forkSource{t: t, ctx: ctx, db: db, store: store, svc: svc, client: sandboxesClient(t, svc), agent: ids.New("agt"), target: ids.New("agt"),
		op: "op_" + ids.New("evt"), at: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
	if err := pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
		return projection.SetAgentProject(ctx, tx, f.agent, forkProject)
	}); err != nil {
		t.Fatal(err)
	}
	directorytest.Accept(t, db.Pool, f.agent, &linkv1.Definition{Harness: "claude-code"})
	f.append(f.event("agent.lifecycle.created", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{
		AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{TemplateVersion: ptr(int64(1)), Metadata: &structpb.Struct{}}}}))
	return f
}

func (f *forkSource) commitOfTheFork(_ context.Context, source, agentID string) error {
	if source != f.agent || agentID != f.target || f.pending(f.target) {
		f.t.Errorf("the first commit of %s, a fork of %s, while its log is copied: %v", agentID, source, f.pending(f.target))
	}
	if len(f.forked) == 0 {
		return nil
	}
	err := f.forked[0]
	f.forked = f.forked[1:]
	return err
}

func sandboxesClient(t *testing.T, svc *lifecycle.Service) svcv1.SandboxesClient {
	lis := bufconn.Listen(1 << 20)
	g := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	svc.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	cc, err := grpc.NewClient("passthrough:///gw",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return svcv1.NewSandboxesClient(cc)
}

func reason(err error) string {
	if e, ok := apierror.Of(err); ok {
		return e.Reason
	}
	for _, d := range status.Convert(err).Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}

func (f *forkSource) event(typ string, session, thread, turn *string, d *corev1.EventData) *corev1.Event {
	f.at = f.at.Add(time.Second)
	actor := &corev1.Actor{Kind: "user", Id: ptr("usr_1")}
	if thread != nil {
		actor = &corev1.Actor{Kind: "agent"}
	}
	return &corev1.Event{Id: ids.New("evt"), Type: typ, SessionId: session, ThreadId: thread, TurnId: turn, Actor: actor, OccurredAt: corejson.FormatTime(f.at), Data: d}
}

func (f *forkSource) append(events ...*corev1.Event) {
	f.t.Helper()
	storetest.Append(f.t, f.store.Log(f.agent), events...)
}

func (f *forkSource) appendRaw(events ...*corev1.Event) {
	f.t.Helper()
	storetest.Append(f.t, f.db.Store(eventstore.Options{}).Log(f.agent), events...)
}

func (f *forkSource) session(meta map[string]any, key *string) string {
	f.t.Helper()
	s := ids.New("ses")
	md, err := structpb.NewStruct(meta)
	if err != nil {
		f.t.Fatal(err)
	}
	f.append(f.event("session.lifecycle.created", &s, nil, nil, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{
		SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{Harness: "claude-code", Config: &corev1.LayerConfig{}, Metadata: md, ExternalId: key}}}))
	return s
}

func (f *forkSource) queued(s string) (*corev1.Event, string) {
	m := userText("hi")
	return f.event("message.queued", &s, nil, nil, &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}), m.GetId()
}

// commit makes a version of the session's live, with a pack.
func (f *forkSource) commit(session string) *directory.Version {
	f.t.Helper()
	live, err := directory.Live(f.ctx, f.db.Pool, f.agent)
	if err != nil {
		f.t.Fatal(err)
	}
	v := &directory.Version{CommitID: strings.Repeat("c", 39) + strconv.FormatInt(live.Number, 10), Previous: live.CommitID, Message: "Change", Author: directory.ByAgent,
		SessionID: session, Files: []string{}, AcceptedAt: f.at, Definition: &linkv1.Definition{Harness: "claude-code"}, Digests: map[string]string{}, Answer: &linkv1.PushCommitResponse{Live: true}}
	if err := pgx.BeginFunc(f.ctx, f.db.Pool, func(tx pgx.Tx) error {
		return directory.Accept(f.ctx, tx, f.agent, directory.Next{Version: v, Left: directory.StatusReplaced, Packs: []*directory.Pack{{Data: []byte(v.CommitID)}}})
	}); err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *forkSource) startTurn(s, turn string, message string) {
	f.t.Helper()
	main := projection.MainThread
	f.append(
		f.event("session.turn.started", &s, &main, &turn, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}),
		f.event("message.accepted", &s, &main, &turn, &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: message}}}),
	)
}

func (f *forkSource) begin() {
	f.t.Helper()
	if _, err := f.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: f.agent, AgentId: f.target, OpId: f.op, ProjectId: forkProject}); err != nil {
		f.t.Fatalf("begin fork: %v", err)
	}
}

func (f *forkSource) stop() string {
	f.t.Helper()
	e := f.event("agent.sandbox.rebooted", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "cold_boot"}}})
	f.append(e)
	return e.Id
}

func (f *forkSource) copyLog(stop string) (map[string]string, error) {
	r, err := f.client.CopyLog(f.ctx, &svcv1.CopyLogRequest{SourceAgentId: f.agent, AgentId: f.target, OpId: f.op, StopEventId: stop})
	return r.GetSessions(), err
}

func (f *forkSource) read(agent string) []*corev1.Event {
	f.t.Helper()
	evs, _, err := f.store.Log(agent).Read(f.ctx, eventstore.ReadOptions{Limit: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

func (f *forkSource) pending(agent string) bool {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM gw_agents WHERE agent_id = $1 AND pending`, agent) == 1
}

func (f *forkSource) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.Pool.QueryRow(f.ctx, query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestCopyLogEqualsAReplayOfTheCopy(t *testing.T) {
	f := newForkSource(t)
	ctx, db, store := f.ctx, f.db, f.store
	target := f.target
	foreign := ids.New("evt")
	main := projection.MainThread

	s1 := f.session(map[string]any{"team": "a"}, ptr("k1"))
	f.append(f.event("session.thread.started", &s1, &main, nil, &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{
		SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "main", HarnessSessionId: ptr("hs-1")}}}))
	q1, m1 := f.queued(s1)
	f.append(q1)
	f.startTurn(s1, "trn_1", m1)
	f.append(f.event("message.created", &s1, &main, ptr("trn_1"), &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{
		Message: &corev1.Message{Id: ids.New("msg"), Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{
			Text: "see " + q1.Id + " and " + s1}}, Metadata: &structpb.Struct{}}, State: "complete"}}}))
	child, childTurn := "thr_child", "trn_child"
	f.append(
		f.event("session.thread.started", &s1, &child, ptr("trn_1"), &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{
			SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: &main}}}),
		f.event("session.turn.started", &s1, &child, &childTurn, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{}}}),
	)
	data := func(typ string, session, thread, turn *string, raw string) *corev1.Event {
		return f.event(typ, session, thread, turn, storetest.Data(typ, raw))
	}
	search, result := ids.New("msg"), ids.New("msg")
	f.append(
		data("message.created", &s1, &child, &childTurn, `{"state":"complete","message":{"id":"`+search+`","kind":"assistant.tool_call","tool":"web_search","rawName":"web_search","input":{}},"modelMessageId":"m1","blockIndex":0}`),
		data("message.created", &s1, &child, &childTurn, `{"state":"complete","message":{"id":"`+result+`","kind":"assistant.tool_result","tool":"web_search","output":"found","replyTo":{"turnId":"`+childTurn+`","messageId":"`+search+`"}},"modelMessageId":"m1","blockIndex":1}`),
		data("session.model_message.stopped", &s1, &child, &childTurn, `{"modelMessageId":"m1","stopReason":"end_turn"}`),
	)
	ask := func(thread, turn string) *corev1.Event {
		return f.event("session.question.asked", &s1, &thread, &turn, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
			SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{Id: "q", Prompt: "which?", FreeText: true}}}}})
	}
	childAsk := ask(child, childTurn)
	mainAsk := ask(main, "trn_1")
	f.append(childAsk, mainAsk)
	answer := f.event("session.question.answered", &s1, &main, ptr("trn_1"), &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{
		SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{QuestionId: mainAsk.Id, By: "user"}}})
	answer.Cause = &mainAsk.Id
	f.append(answer)
	killed := f.event("session.thread.killed", &s1, &child, &childTurn, &corev1.EventData{Data: &corev1.EventData_SessionThreadKilled{
		SessionThreadKilled: &corev1.SessionThreadKilledData{Reason: "not_running"}}})
	killed.Actor = &corev1.Actor{Kind: "agent"}
	f.append(killed)
	f.append(f.event("session.turn.ended", &s1, &main, ptr("trn_1"), &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}}))
	q2, m2 := f.queued(s1)
	f.append(q2)
	f.startTurn(s1, "trn_2", m2)

	s2 := f.session(map[string]any{"from": s1, "foreign": foreign, "note": "about " + s1}, nil)
	q3, m3 := f.queued(s2)
	q4, m4 := f.queued(s2)
	f.append(q3, q4)
	f.append(f.event("message.cancelled", &s2, nil, nil, &corev1.EventData{Data: &corev1.EventData_MessageCancelled{MessageCancelled: &corev1.MessageCancelledData{MessageId: m4, Reason: "stopped"}}}))

	s3 := f.session(map[string]any{}, nil)
	q5, _ := f.queued(s3)
	f.append(q5)
	f.append(f.event("session.lifecycle.deleted", &s3, nil, nil, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleDeleted{SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}}))

	s4 := f.session(map[string]any{}, nil)
	q6, m6 := f.queued(s4)
	f.append(q6)
	f.startTurn(s4, "trn_4", m6)
	call, sub, subTurn := ids.New("msg"), "thr_sub", "trn_sub"
	f.append(data("message.created", &s4, &main, ptr("trn_4"), `{"state":"complete","message":{"id":"`+call+`","kind":"assistant.tool_call","tool":"agent","rawName":"Task","input":{},"replyTo":null,"metadata":{}}}`))
	f.append(data("message.created", &s4, &main, ptr("trn_4"), `{"state":"complete","message":{"id":"`+ids.New("msg")+`","kind":"assistant.tool_result","output":"ok","isError":false,"replyTo":{"turnId":"trn_4","messageId":"`+call+`"},"metadata":{}}}`))
	f.append(
		data("session.thread.started", &s4, &sub, ptr("trn_4"), `{"kind":"subagent","parentThreadId":"main","spawnedBy":{"turnId":"trn_4","messageId":"`+call+`"},"background":false}`),
		data("session.turn.started", &s4, &sub, &subTurn, `{"triggers":[]}`),
	)
	f.append(data("session.context.compacted", &s4, &main, ptr("trn_4"), `{"trigger":"auto"}`))
	f.append(data("session.run.ended", &s4, &main, ptr("trn_4"), `{"subtype":"success"}`))
	f.append(data("session.error.raised", &s4, &main, ptr("trn_4"), `{"type":"overloaded","message":"busy","retrying":false}`))
	f.append(data("session.task.started", &s4, &main, ptr("trn_4"), `{"taskId":"bash_1","kind":"bash"}`))
	upgrade := data("agent.daemon.upgraded", nil, nil, nil, `{"from":"1","to":"2"}`)
	f.append(upgrade)
	interrupted := data("session.turn.ended", &s4, &main, ptr("trn_4"), `{"outcome":"interrupted","reason":"daemon_update","error":{"type":"overloaded","message":"busy","httpStatus":null}}`)
	interrupted.Cause = &upgrade.Id
	f.append(interrupted)
	f.commit(s1)

	f.begin()
	stop := f.stop()
	f.append(f.event("agent.sandbox.slept", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentSandboxSlept{AgentSandboxSlept: &corev1.AgentSandboxSleptData{}}}))

	sourceHead, err := store.Log(f.agent).Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	sessions, err := f.copyLog(stop)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 4 || sessions[s1] == "" || sessions[s2] == "" || sessions[s3] == "" || sessions[s4] == "" {
		t.Fatalf("sessions: %v", sessions)
	}
	if h, err := store.Log(f.agent).Head(ctx); err != nil || h.Offset != sourceHead.Offset {
		t.Fatalf("the source's head moved: %+v %v", h, err)
	}
	if f.pending(target) {
		t.Fatal("the copy left the log pending")
	}

	copied := f.read(target)
	source := f.read(f.agent)
	newID := map[string]string{}
	for i, e := range source {
		c := copied[i]
		if c.Seq != e.Seq || c.Type != e.Type || c.Id == e.Id || c.AgentId != target {
			t.Fatalf("event %d: %+v from %+v", i, c, e)
		}
		if c.RecordedAt != e.RecordedAt {
			t.Fatalf("event %d recorded at %s, the source's at %s", i, c.RecordedAt, e.RecordedAt)
		}
		if (e.SessionId == nil) != (c.SessionId == nil) || (e.SessionId != nil && *c.SessionId != sessions[*e.SessionId]) {
			t.Fatalf("event %d's session: %v from %v", i, c.SessionId, e.SessionId)
		}
		if (e.TurnId == nil) != (c.TurnId == nil) || (e.TurnId != nil && *c.TurnId != *e.TurnId) {
			t.Fatalf("event %d's turn: %v from %v", i, c.TurnId, e.TurnId)
		}
		newID[e.Id] = c.Id
	}
	byID := map[string]*corev1.Event{}
	for _, c := range copied {
		byID[c.Id] = c
	}
	answered := byID[newID[answer.Id]]
	if *answered.Cause != newID[mainAsk.Id] || !strings.Contains(storetest.JSON(answered.Data), `"`+newID[mainAsk.Id]+`"`) {
		t.Fatalf("the copied answer: cause %v data %s", *answered.Cause, answered.Data)
	}
	var text string
	for _, c := range copied {
		if c.Type == "message.created" && strings.Contains(storetest.JSON(c.Data), "assistant.text") {
			text = storetest.JSON(c.Data)
		}
	}
	if !strings.Contains(text, "see "+q1.Id+" and "+s1) {
		t.Fatalf("an id inside a longer string was rewritten: %s", text)
	}
	var meta, sourceMeta string
	if err := db.Pool.QueryRow(ctx, `SELECT (SELECT metadata::text FROM gw_sessions WHERE session_id = $1), (SELECT metadata::text FROM gw_sessions WHERE session_id = $2)`,
		sessions[s2], s2).Scan(&meta, &sourceMeta); err != nil {
		t.Fatal(err)
	}
	if meta != sourceMeta || !strings.Contains(meta, `"`+s1+`"`) {
		t.Fatalf("the copied session metadata %s, the source's %s", meta, sourceMeta)
	}

	closes := copied[len(source):]
	if len(closes) != 2 || closes[0].Type != "message.cancelled" || *closes[0].SessionId != sessions[s2] || !strings.Contains(storetest.JSON(closes[0].Data), m3) ||
		closes[1].Type != "session.turn.ended" || *closes[1].SessionId != sessions[s1] || *closes[1].TurnId != "trn_2" || !strings.Contains(storetest.JSON(closes[1].Data), `"stopped"`) {
		t.Fatalf("the closes: %+v", closes)
	}
	for _, c := range closes {
		if c.RecordedAt < corejson.FormatTime(before) {
			t.Fatalf("a close recorded at %s, before the copy at %s", c.RecordedAt, before)
		}
	}
	var lastRecorded time.Time
	if err := db.Pool.QueryRow(ctx, `SELECT last_recorded_at FROM gw_agents WHERE agent_id = $1`, target).Scan(&lastRecorded); err != nil ||
		corejson.FormatTime(lastRecorded) != closes[len(closes)-1].RecordedAt {
		t.Fatalf("the fork's last_recorded_at %s, its last close's %s: %v", lastRecorded, closes[len(closes)-1].RecordedAt, err)
	}
	views := viewstore.New(store, db.Pool, viewstore.Options{})
	viewOf := func(agent, session string) viewstore.Session {
		t.Helper()
		var created int64
		if err := db.Pool.QueryRow(ctx, `SELECT created_seq FROM gw_sessions WHERE session_id = $1`, session).Scan(&created); err != nil {
			t.Fatal(err)
		}
		return viewstore.Session{AgentID: agent, ID: session, CreatedSeq: created}
	}
	summaryOf := func(agent, session string) *publicv1.SessionSummary {
		t.Helper()
		sums, err := views.Summaries(ctx, db.Pool, []viewstore.Session{viewOf(agent, session)})
		if err != nil {
			t.Fatal(err)
		}
		return sums[session]
	}
	for old, s := range sessions {
		a, b := summaryOf(f.agent, old), summaryOf(target, s)
		if old != s1 && old != s2 && a.GetLastActivityAt() != b.GetLastActivityAt() {
			t.Fatalf("the copy of %s was last active at %s, the source at %s", old, b.GetLastActivityAt(), a.GetLastActivityAt())
		}
		if old != s1 && (a.GetTurns() != b.GetTurns() || a.GetTurnsDurationMs() != b.GetTurnsDurationMs()) {
			t.Fatalf("the copy of %s: %v, the source: %v", old, b, a)
		}
		if old == s4 && a.GetTurns() != 1 {
			t.Fatalf("the source %s ended %d turns, want its interrupted one", old, a.GetTurns())
		}
		if old == s1 && (a.GetTurns() != 1 || b.GetTurns() != 2 || b.GetTurnsDurationMs() < a.GetTurnsDurationMs()) {
			t.Fatalf("the copy of %s: %v, the source: %v; the copy also stops the open turn", old, b, a)
		}
	}
	snapshotOf := func(agent, session string) string {
		t.Helper()
		var out []byte
		if err := views.View(ctx, viewOf(agent, session), false, func(fold *view.Fold) error {
			snap, _ := fold.Snapshot(50)
			var err error
			out, err = corejson.Marshal(snap)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	mapped := snapshotOf(f.agent, s4)
	for old, id := range newID {
		mapped = strings.ReplaceAll(mapped, old, id)
	}
	for old, id := range sessions {
		mapped = strings.ReplaceAll(mapped, old, id)
	}
	if got := snapshotOf(target, sessions[s4]); strings.ReplaceAll(mapped, f.agent, target) != got {
		t.Fatalf("the copy's snapshot of %s\n%s\nthe source's\n%s", s4, got, mapped)
	}
	childTurnOf := func(agent, session string) *publicv1.Turn {
		t.Helper()
		var tr *publicv1.Turn
		if err := views.View(ctx, viewOf(agent, session), false, func(fold *view.Fold) error {
			tr, _ = fold.Turn(childTurn)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if tr.GetModelMessageStops()["m1"] != "end_turn" || len(tr.GetItems()) != 2 {
			t.Fatalf("%s: model stop or tool call missing: %v", session, tr)
		}
		c := tr.Items[0]
		r := c.GetResult()
		if c.GetId() != search || c.GetModelMessageId() != "m1" || c.BlockIndex == nil || c.GetBlockIndex() != 0 ||
			r.GetMessage().GetId() != result || r.GetModelMessageId() != "m1" || r.GetBlockIndex() != 1 || r.GetMessage().GetToolResult().GetOutput().GetStringValue() != "found" {
			t.Fatalf("%s: tool blocks: %v", session, c)
		}
		return tr
	}
	if src, cp := childTurnOf(f.agent, s1), childTurnOf(target, sessions[s1]); src.GetState() != "killed" || src.GetReason() != "not_running" ||
		cp.GetState() != src.GetState() || cp.GetReason() != src.GetReason() || src.GetEndedAt().GetOccurredAt() == "" ||
		cp.GetEndedAt().GetOccurredAt() != src.GetEndedAt().GetOccurredAt() || cp.GetEndedAt().GetRecordedAt() != src.GetEndedAt().GetRecordedAt() {
		t.Fatalf("the fork's killed child turn %v, the source's %v", cp, src)
	}
	if st, err := projection.SessionState(ctx, db.Pool, sessions[s1], 0); err != nil || st.MainTurn.End.GetOutcome() != "stopped" {
		t.Fatalf("the fork's open turn: %v, %v", st, err)
	}
	if cut, err := projection.ReadForkCut(ctx, db.Pool, target); err != nil || len(cut.Queued) != 0 {
		t.Fatalf("the fork has the queued messages %v, %v", cut.Queued, err)
	}
	if busy, asks, err := projection.Busy(ctx, db.Pool, target); err != nil || asks || len(busy) != 0 {
		t.Fatalf("the fork has an open question: %v, open work in %v: %v", asks, busy, err)
	}
	if jobs := f.count(`SELECT count(*) FROM river_job WHERE args->>'agentId' = $1 AND kind = 'question_timeout'`, target); jobs != 0 {
		t.Fatalf("the fork has %d timeouts", jobs)
	}

	if v, err := directory.Live(ctx, db.Pool, target); err != nil || v.SessionID != sessions[s1] || v.Number != 2 {
		t.Fatalf("the fork's live version %+v, %v", v, err)
	}

	if n := f.count(`SELECT count(*) FROM gw_sessions WHERE agent_id = $1 AND project_id = $2`, target, forkProject); n != 4 {
		t.Fatalf("the fork's project indexes %d sessions", n)
	}

	rows, err := db.Pool.Query(ctx, `SELECT table_name, bool_or(column_name = 'agent_id') FROM information_schema.columns
WHERE table_schema = current_schema() AND table_name LIKE 'gw\_%' AND column_name IN ('agent_id', 'session_id') GROUP BY table_name ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	type table struct {
		Name    string
		ByAgent bool
	}
	tables, err := pgx.CollectRows(rows, pgx.RowToStructByPos[table])
	if err != nil {
		t.Fatal(err)
	}
	for _, tb := range tables {
		if !forkLog[tb.Name] && !forkCopied[tb.Name] && !forkNotCopied[tb.Name] {
			t.Errorf("%s holds agent or session rows and is not classified as copied or not copied by a fork", tb.Name)
		}
	}
	dump := func(q forkQuerier) map[string]string {
		out := map[string]string{}
		for _, tb := range tables {
			if forkLog[tb.Name] {
				continue
			}
			where := `agent_id = $1`
			if !tb.ByAgent {
				where = `session_id IN (SELECT session_id FROM gw_sessions WHERE agent_id = $1)`
			}
			var s string
			if err := q.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(t) - $2::text[] ORDER BY (to_jsonb(t) - $2::text[])::text), '[]')::text FROM `+tb.Name+` t WHERE `+where,
				target, forkRandom).Scan(&s); err != nil {
				t.Fatalf("dump %s: %v", tb.Name, err)
			}
			out[tb.Name] = s
		}
		return out
	}
	stored := dump(db.Pool)
	for table := range forkNotCopied {
		if s, ok := stored[table]; ok && s != "[]" {
			t.Errorf("the fork copied %s: %s", table, s)
		}
	}
	differs := func(fork, replay map[string]string) []string {
		var out []string
		for _, tb := range tables {
			if forkCopied[tb.Name] && fork[tb.Name] != replay[tb.Name] {
				out = append(out, tb.Name)
			}
		}
		return out
	}
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := projectiontest.Replay(ctx, tx, target); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	rebuilt := dump(tx)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range differs(stored, rebuilt) {
		t.Errorf("%s differs from a replay of the copy:\nfork   %s\nreplay %s", name, stored[name], rebuilt[name])
	}
	for _, tb := range tables {
		if !forkCopied[tb.Name] || !tb.ByAgent || rebuilt[tb.Name] == "[]" {
			continue
		}
		broken, err := db.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := broken.Exec(ctx, `DELETE FROM `+tb.Name+` WHERE agent_id = $1`, target); err != nil {
			t.Fatalf("drop the copy of %s: %v", tb.Name, err)
		}
		got := differs(dump(broken), rebuilt)
		if err := broken.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(got, tb.Name) {
			t.Errorf("a fork that does not copy %s passes the comparison: %v", tb.Name, got)
		}
	}
}

type forkQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func TestCopyLogRewritesOnlyTypedIDs(t *testing.T) {
	f := newForkSource(t)
	s1 := f.session(map[string]any{}, nil)
	main := projection.MainThread
	later := ids.New("evt")
	forward := f.event("message.created", &s1, &main, ptr("trn_1"), &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{
		Message: &corev1.Message{Id: ids.New("msg"), Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: s1}}, Metadata: &structpb.Struct{}}}}})
	forward.Cause = &later
	asText := f.event("message.created", &s1, &main, ptr("trn_1"), &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{
		Message: &corev1.Message{Id: ids.New("msg"), Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: forward.Id}}, Metadata: &structpb.Struct{}}}}})
	f.appendRaw(forward, asText)
	received := f.event("agent.inbox.received", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentInboxReceived{AgentInboxReceived: &corev1.AgentInboxReceivedData{
		Name: s1, Number: 1, Bytes: 2, Kind: "request"}}})
	received.Id = later
	handled := f.event("agent.inbox.handled", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentInboxHandled{AgentInboxHandled: &corev1.AgentInboxHandledData{
		Name: s1, Number: 1, Run: 1, SessionIds: []string{s1}}}})
	noted := f.event("agent.metadata.updated", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{
		Changes: map[string]*corev1.FieldChange{"seen": {From: structpb.NewNullValue(), To: structpb.NewStringValue(forward.Id)}}}}})
	f.appendRaw(received)
	f.appendRaw(handled, noted)
	f.begin()
	sessions, err := f.copyLog(f.stop())
	if err != nil {
		t.Fatal(err)
	}

	source, copied := f.read(f.agent), f.read(f.target)
	if len(copied) != len(source) {
		t.Fatalf("the fork appended %d closes", len(copied)-len(source))
	}
	var lastRecorded time.Time
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT last_recorded_at FROM gw_agents WHERE agent_id = $1`, f.target).Scan(&lastRecorded); err != nil ||
		corejson.FormatTime(lastRecorded) != source[len(source)-1].RecordedAt {
		t.Fatalf("a fork with no closes has last_recorded_at %s, the source's last event %s: %v", lastRecorded, source[len(source)-1].RecordedAt, err)
	}
	newID := map[string]string{}
	for i, e := range source {
		newID[e.Id] = copied[i].Id
	}
	at := func(id string) (*corev1.Event, *corev1.Event) {
		for i, e := range source {
			if e.Id == id {
				return e, copied[i]
			}
		}
		t.Fatalf("no event %s", id)
		return nil, nil
	}
	if _, c := at(forward.Id); *c.Cause != newID[later] {
		t.Fatalf("the forward cause is %s, want %s", *c.Cause, newID[later])
	}
	for _, id := range []string{forward.Id, asText.Id, received.Id, noted.Id} {
		if s, c := at(id); !proto.Equal(s.Data, c.Data) {
			t.Errorf("%s's data changed:\nsource %s\ncopy   %s", s.Type, s.Data, c.Data)
		}
	}
	_, c := at(handled.Id)
	if d := c.GetData().GetAgentInboxHandled(); d.GetName() != s1 || !slices.Equal(d.GetSessionIds(), []string{sessions[s1]}) {
		t.Fatalf("the copied result of the run: %s", c.Data)
	}
}

func TestCopyLogIsRepeatedUntilTheForkHasItsFirstCommit(t *testing.T) {
	f := newForkSource(t)
	s1 := f.session(map[string]any{}, nil)
	f.begin()
	stop := f.stop()
	f.forked = []error{errors.New("no connection"), status.Error(codes.NotFound, "the agent is deleted")}
	for _, want := range []codes.Code{codes.Unavailable, codes.NotFound} {
		if _, err := f.copyLog(stop); status.Code(err) != want {
			t.Fatalf("without the first commit: %v, want %s", err, want)
		}
	}
	copied := len(f.read(f.target))
	sessions, err := f.copyLog(stop)
	if err != nil || sessions[s1] == "" || len(f.read(f.target)) != copied {
		t.Fatalf("the repeated copy: %v, %v, with %d events, want %d", sessions, err, len(f.read(f.target)), copied)
	}
}

func TestCopyLogTakesTheSnapshotAfterTheStop(t *testing.T) {
	f := newForkSource(t)
	s1 := f.session(map[string]any{}, nil)
	f.begin()
	stop := f.stop()
	q, m := f.queued(s1)
	f.append(q)
	md := f.event("agent.metadata.updated", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{
		Changes: map[string]*corev1.FieldChange{"team": {From: structpb.NewNullValue(), To: structpb.NewStringValue("b")}}}}})
	f.append(md)

	_, err := f.copyLog(ids.New("evt"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a copy without its stop: %v", err)
	}
	if !f.pending(f.target) || len(f.read(f.target)) != 0 {
		t.Fatal("the refused copy wrote the log")
	}
	other := *f
	other.op = "op_other"
	if _, err := other.copyLog(stop); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a copy by an operation without the hold: %v", err)
	}

	sessions, err := f.copyLog(stop)
	if err != nil {
		t.Fatal(err)
	}
	source, copied := f.read(f.agent), f.read(f.target)
	if len(copied) != len(source)+1 {
		t.Fatalf("copied %d events of %d", len(copied), len(source))
	}
	if copied[len(source)-2].Type != "message.queued" || copied[len(source)-1].Type != "agent.metadata.updated" {
		t.Fatalf("the appends after the stop: %v", types(copied))
	}
	last := copied[len(source)]
	if last.Type != "message.cancelled" || *last.SessionId != sessions[s1] || !strings.Contains(storetest.JSON(last.Data), m) {
		t.Fatalf("the close of the queued message: %+v", last)
	}
	var meta, sourceMeta string
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT (SELECT metadata::text FROM gw_agent_state WHERE agent_id = $1), (SELECT metadata::text FROM gw_agent_state WHERE agent_id = $2)`,
		f.target, f.agent).Scan(&meta, &sourceMeta); err != nil {
		t.Fatal(err)
	}
	if meta != sourceMeta || !strings.Contains(meta, `"b"`) {
		t.Fatalf("the fork's metadata %s, the source's %s", meta, sourceMeta)
	}

	again, err := f.copyLog(stop)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != len(sessions) || again[s1] != sessions[s1] {
		t.Fatalf("a repeat answered %v, the copy %v", again, sessions)
	}
	if n := len(f.read(f.target)); n != len(copied) {
		t.Fatalf("a repeat wrote %d events", n-len(copied))
	}
}

func TestForkHoldsBelongToTheOperation(t *testing.T) {
	f := newForkSource(t)
	if _, err := f.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: f.agent, AgentId: f.target, OpId: "op_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: f.agent, AgentId: f.target, OpId: "op_1"}); err != nil {
		t.Fatalf("a repeat: %v", err)
	}
	second := ids.New("agt")
	for _, r := range []*svcv1.BeginForkRequest{
		{SourceAgentId: f.agent, AgentId: second, OpId: "op_2"},
		{SourceAgentId: f.target, AgentId: second, OpId: "op_2"},
	} {
		_, err := f.client.BeginFork(f.ctx, r)
		if status.Code(err) != codes.Unavailable || reason(err) != "busy" {
			t.Fatalf("fork of %s by another operation: %v", r.GetSourceAgentId(), err)
		}
	}
	if a, err := projection.ReadAgent(f.ctx, f.db.Pool, second); err != nil || a.Live() {
		t.Fatalf("a busy fork created its agent: %+v %v", a, err)
	}
	for _, agent := range []string{f.agent, f.target} {
		if _, err := f.client.EndFork(f.ctx, &svcv1.EndForkRequest{AgentId: agent, OpId: "op_2"}); err != nil {
			t.Fatal(err)
		}
		if f.hold(agent) != "op_1" {
			t.Fatalf("another operation's EndFork cleared %s's hold", agent)
		}
	}
	if _, err := f.client.EndFork(f.ctx, &svcv1.EndForkRequest{AgentId: f.agent, OpId: "op_1"}); err != nil {
		t.Fatal(err)
	}
	if f.hold(f.agent) != "" || f.hold(f.target) != "op_1" {
		t.Fatalf("holds after the source's release: %q %q", f.hold(f.agent), f.hold(f.target))
	}
	if _, err := f.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: f.agent, AgentId: second, OpId: "op_3"}); err != nil {
		t.Fatalf("a fork after the release: %v", err)
	}

	var config, sourceConfig string
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT (SELECT metadata::text || live_commit FROM gw_agent_state JOIN gw_agent_directory USING (agent_id) WHERE agent_id = $1),
  (SELECT metadata::text || live_commit FROM gw_agent_state JOIN gw_agent_directory USING (agent_id) WHERE agent_id = $2)`,
		f.target, f.agent).Scan(&config, &sourceConfig); err != nil {
		t.Fatal(err)
	}
	if config != sourceConfig {
		t.Fatalf("the new agent's state %s, the source's %s", config, sourceConfig)
	}
	if !f.pending(f.target) || len(f.read(f.target)) != 0 {
		t.Fatal("the new agent's log is not pending and empty")
	}
}

func (f *forkSource) endFork(op string, agents ...string) {
	f.t.Helper()
	for _, agent := range agents {
		if _, err := f.client.EndFork(f.ctx, &svcv1.EndForkRequest{AgentId: agent, OpId: op}); err != nil {
			f.t.Fatalf("end the fork of %s: %v", agent, err)
		}
	}
}

func (f *forkSource) rows(agent string) map[string]int {
	f.t.Helper()
	out := f.db.Rows(f.t, agent)
	delete(out, "gw_fork_ended")
	return out
}

func (f *forkSource) hold(agent string) string {
	f.t.Helper()
	a, err := projection.ReadAgent(f.ctx, f.db.Pool, agent)
	if err != nil {
		f.t.Fatal(err)
	}
	if a == nil {
		return ""
	}
	return a.ForkingOp
}

func TestEndForkDropsAnUnusedFork(t *testing.T) {
	f := newForkSource(t)
	f.begin()
	if len(f.rows(f.target)) == 0 {
		t.Fatal("BeginFork created no rows")
	}
	f.endFork(f.op, f.target, f.agent)
	if left := f.rows(f.target); len(left) != 0 {
		t.Fatalf("the undone fork left %v", left)
	}
	f.op = "op_" + ids.New("evt")
	f.begin()
	if !f.pending(f.target) || len(f.read(f.target)) != 0 || f.hold(f.target) != f.op || f.hold(f.agent) != f.op {
		t.Fatal("a fork after the undo is not pending, empty and held")
	}
	if _, err := f.copyLog(f.stop()); err != nil {
		t.Fatal(err)
	}
	f.endFork(f.op, f.target, f.agent)
	if a, err := projection.ReadAgent(f.ctx, f.db.Pool, f.target); err != nil || !a.Live() || f.pending(f.target) || len(f.read(f.target)) == 0 || f.hold(f.target) != "" {
		t.Fatalf("EndFork after the copy: live %v %v, rows %v", a.Live(), err, f.rows(f.target))
	}
}

func TestBeginForkAgainAfterAnUndo(t *testing.T) {
	f := newForkSource(t)
	f.begin()
	f.begin()
	if f.hold(f.agent) != f.op || f.hold(f.target) != f.op || !f.pending(f.target) || len(f.read(f.target)) != 0 {
		t.Fatal("the same operation did not hold the pending fork again")
	}
	second := *f
	second.op = "op_" + ids.New("evt")
	if _, err := second.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: f.agent, AgentId: f.target, OpId: second.op}); status.Code(err) != codes.Unavailable || reason(err) != "busy" {
		t.Fatalf("another operation while the fork is held: %v", err)
	}
	f.endFork(f.op, f.target, f.agent)
	second.begin()
	if f.hold(f.target) != second.op || !f.pending(f.target) || len(f.read(f.target)) != 0 {
		t.Fatal("a fork after the undo is not pending, empty and held")
	}
	f.endFork(second.op, f.agent)

	other := *f
	other.agent = ids.New("agt")
	other.append(other.event("agent.lifecycle.created", nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{
		AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{Metadata: &structpb.Struct{}}}}))
	other.op = "op_" + ids.New("evt")
	if _, err := other.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: other.agent, AgentId: f.target, OpId: other.op}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a fork of another source into the pending agent: %v", err)
	}

	sandboxEvent := &svcv1.SandboxEvent{EventId: ids.New("evt"), Type: "agent.sandbox.lost", OccurredAt: corejson.FormatTime(f.at),
		Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "the fork's copy failed"}}}}
	if _, err := f.client.AppendSandboxEvent(f.ctx, &svcv1.AppendSandboxEventRequest{AgentId: f.target, Event: sandboxEvent}); err != nil {
		t.Fatal(err)
	}
	f.endFork(second.op, f.target)
	third := *f
	third.op = "op_" + ids.New("evt")
	if _, err := third.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: f.agent, AgentId: f.target, OpId: third.op}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a fork into an agent that is no longer pending: %v", err)
	}
	if f.hold(f.agent) != "" {
		t.Fatalf("the refused fork holds the source: %q", f.hold(f.agent))
	}
}

func TestLostOnAPendingLog(t *testing.T) {
	f := newForkSource(t)
	f.begin()
	sandboxEvent := func(typ string, d *corev1.EventData) *svcv1.SandboxEvent {
		return &svcv1.SandboxEvent{EventId: ids.New("evt"), Type: typ, Data: d, OccurredAt: corejson.FormatTime(f.at)}
	}
	_, err := f.client.AppendSandboxEvent(f.ctx, &svcv1.AppendSandboxEventRequest{AgentId: f.target, Event: sandboxEvent("agent.sandbox.rebooted",
		&corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "cold_boot"}}})})
	if status.Code(err) != codes.Unavailable || reason(err) != "forking" {
		t.Fatalf("a reboot on the pending log: %v", err)
	}
	if _, err := f.client.AppendSandboxEvent(f.ctx, &svcv1.AppendSandboxEventRequest{AgentId: f.target, Event: sandboxEvent("agent.sandbox.lost",
		&corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "the fork's copy failed"}}})}); err != nil {
		t.Fatal(err)
	}
	if f.pending(f.target) {
		t.Fatal("lost left the log pending")
	}
	if got := types(f.read(f.target)); len(got) != 1 || got[0] != "agent.sandbox.lost" {
		t.Fatalf("the log: %v", got)
	}
	if _, err := f.copyLog(f.stop()); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a copy after lost: %v", err)
	}
	f.endFork(f.op, f.target, f.agent)
	if a, err := projection.ReadAgent(f.ctx, f.db.Pool, f.target); err != nil || !a.Live() || len(f.read(f.target)) != 1 {
		t.Fatalf("EndFork after lost: live %v %v, rows %v", a.Live(), err, f.rows(f.target))
	}
}

func TestForkHasTheVersionsOfItsSource(t *testing.T) {
	f := newForkSource(t)
	check := func(when string, want *directory.Version, session string) {
		t.Helper()
		v, err := directory.Live(f.ctx, f.db.Pool, f.target)
		if err != nil || v.CommitID != want.CommitID || v.Number != want.Number || v.SessionID != session {
			t.Fatalf("%s: the fork's live version %+v %v, want %s", when, v, err, want.CommitID)
		}
	}
	s := f.session(map[string]any{}, nil)
	first := f.commit(s)
	f.begin()
	check("after the claim", first, "")
	second := f.commit(s)
	sessions, err := f.copyLog(f.stop())
	if err != nil {
		t.Fatal(err)
	}
	check("after the log copy", second, sessions[s])
	if err := f.svc.EndFork(f.ctx, f.target, f.op); err != nil {
		t.Fatal(err)
	}
	check("after the fork", second, sessions[s])
	third := f.commit(s)
	if v, err := directory.Live(f.ctx, f.db.Pool, f.agent); err != nil || v.CommitID != third.CommitID {
		t.Fatalf("the source's live version %+v %v", v, err)
	}
	check("after a commit of the source", second, sessions[s])
}

func TestEndForkAndCopyLogTogether(t *testing.T) {
	f := newForkSource(t)
	for i := range 20 {
		f.target, f.op = ids.New("agt"), "op_"+ids.New("evt")
		f.begin()
		stop := f.stop()
		copied, ended := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := f.copyLog(stop)
			copied <- err
		}()
		go func() {
			_, err := f.client.EndFork(f.ctx, &svcv1.EndForkRequest{AgentId: f.target, OpId: f.op})
			ended <- err
		}()
		cerr, eerr := <-copied, <-ended
		if eerr != nil {
			t.Fatalf("%d: EndFork: %v", i, eerr)
		}
		switch {
		case cerr == nil:
			if f.pending(f.target) || len(f.read(f.target)) == 0 || f.hold(f.target) != "" {
				t.Fatalf("%d: copied, then rows %v hold %q", i, f.rows(f.target), f.hold(f.target))
			}
		case status.Code(cerr) == codes.FailedPrecondition:
			if left := f.rows(f.target); len(left) != 0 {
				t.Fatalf("%d: dropped, then %v", i, left)
			}
		default:
			t.Fatalf("%d: CopyLog: %v", i, cerr)
		}
		f.endFork(f.op, f.agent)
	}
}

func TestEndedForkOpIsNeverBegunAgain(t *testing.T) {
	f := newForkSource(t)
	f.begin()
	f.endFork(f.op, f.target, f.agent)
	again := func(source, agent string) error {
		_, err := f.client.BeginFork(f.ctx, &svcv1.BeginForkRequest{SourceAgentId: source, AgentId: agent, OpId: f.op, ProjectId: forkProject})
		return err
	}
	if err := again(f.agent, f.target); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("a late BeginFork after the end: %v", err)
	}
	if f.hold(f.agent) != "" || f.hold(f.target) != "" || len(f.rows(f.target)) != 0 {
		t.Fatalf("the refused BeginFork left holds %q %q, rows %v", f.hold(f.agent), f.hold(f.target), f.rows(f.target))
	}

	late := ids.New("agt")
	if _, err := f.client.EndFork(f.ctx, &svcv1.EndForkRequest{AgentId: late, OpId: f.op}); err != nil {
		t.Fatal(err)
	}
	if err := again(f.agent, late); status.Code(err) != codes.FailedPrecondition || len(f.rows(late)) != 0 || f.hold(f.agent) != "" {
		t.Fatalf("a BeginFork that commits after its undo: %v, rows %v, source hold %q", err, f.rows(late), f.hold(f.agent))
	}

	next := *f
	next.op = "op_" + ids.New("evt")
	next.begin()
	if f.hold(f.target) != next.op || f.hold(f.agent) != next.op || !f.pending(f.target) {
		t.Fatal("another operation on the same agents was refused")
	}
}
