// SPDX-License-Identifier: AGPL-3.0-only

package control_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection/projectiontest"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

type env struct {
	t     *testing.T
	ctx   context.Context
	db    *storetest.DB
	store *eventstore.Store
	svc   *control.Service
	agent string
	life  *lifecycle
	now   time.Time
}

type facts struct{}

func (facts) SandboxStates(_ context.Context, agentIDs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range agentIDs {
		out[id] = "sleeping"
	}
	return out, nil
}

func (facts) Holds(context.Context, string) *corev1.StringList { return nil }

type lifecycle struct {
	mu    sync.Mutex
	wakes []string
}

func (l *lifecycle) Wake(_ context.Context, _, _, cause string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wakes = append(l.wakes, cause)
}

func (l *lifecycle) woken() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.wakes...)
}

// newEnv opens a database with the log, the projection and the link
// registry, and checks after the test that the projection rebuilt from
// every agent's log equals the stored one.
func newEnv(t *testing.T) *env {
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
	)
	now := time.Now().UTC()
	store := db.Store(eventstore.Options{Now: func() time.Time { return now }}, projection.Apply)
	e := &env{t: t, ctx: context.Background(), db: db, store: store, agent: ids.New("agt"),
		life: &lifecycle{}, now: now}
	e.svc = control.New(control.Options{Store: store, Pool: db.Pool, Facts: facts{}, Lifecycle: e.life})
	t.Cleanup(e.checkRebuild)
	return e
}

var user = control.Requester{
	Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1"), Name: ptr("ada")},
}

var asUser = &svcv1.Requester{Actor: user.Actor}

func ptr[T any](v T) *T { return &v }

func refused(err error, status int) bool {
	e, ok := apierror.Of(err)
	return ok && e.Status == status
}

func evt() string { return ids.New("evt") }

func msg() string { return ids.New("msg") }

func (e *env) creation(d *linkv1.Definition) control.CreateAgent {
	return control.CreateAgent{AgentID: e.agent, EventID: evt(), Requester: user, Commit: directorytest.Create(d)}
}

func (e *env) createAgent() {
	e.t.Helper()
	if _, err := e.svc.CreateAgent(e.ctx, e.creation(&linkv1.Definition{Harness: "claude-code", Config: &corev1.Config{Model: ptr("claude-sonnet-5-5")}})); err != nil {
		e.t.Fatalf("create agent: %v", err)
	}
}

func (e *env) live(d *linkv1.Definition) {
	e.t.Helper()
	directorytest.Accept(e.t, e.db.Pool, e.agent, d)
}

func (e *env) createSession(opts ...func(*control.CreateSession)) string {
	e.t.Helper()
	r := control.CreateSession{AgentID: e.agent, SessionID: ids.New("ses"), EventID: evt(), Harness: "claude-code", Requester: user}
	for _, o := range opts {
		o(&r)
	}
	if _, err := e.svc.CreateSession(e.ctx, r); err != nil {
		e.t.Fatalf("create session: %v", err)
	}
	return r.SessionID
}

func (e *env) events(agent string) []*corev1.Event {
	e.t.Helper()
	evs, _, err := e.store.Log(agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

func (e *env) last() *corev1.Event {
	e.t.Helper()
	evs := e.events(e.agent)
	return evs[len(evs)-1]
}

// update changes a session's own config, and clears what it has at the path of a null.
func (e *env) settings(session string) *corev1.LayerConfig {
	e.t.Helper()
	st, err := projection.SessionState(e.ctx, e.db.Pool, session, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return st.GetConfig()
}

func (e *env) state() *svcv1.AgentState {
	e.t.Helper()
	sts, err := e.client().GetAgentStates(e.ctx, &svcv1.GetAgentStatesRequest{AgentIds: []string{e.agent}, Holds: true})
	if err != nil || sts.GetStates()[e.agent] == nil {
		e.t.Fatal(sts, err)
	}
	return sts.GetStates()[e.agent]
}

func (e *env) row(query string, args ...any) string {
	e.t.Helper()
	var s string
	if err := e.db.Pool.QueryRow(e.ctx, query, args...).Scan(&s); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
	return s
}

func val(t *testing.T, v any) *structpb.Value {
	t.Helper()
	pv, err := structpb.NewValue(v)
	if err != nil {
		t.Fatal(err)
	}
	return pv
}

var projectionTables = []struct{ name, order string }{
	{"gw_agent_state", "agent_id"},
	{"gw_sessions", "session_id"},
	{"gw_view_objects", "session_id, kind, id"},
	{"gw_message_ids", "message_id"},
}

func dump(ctx context.Context, t *testing.T, tx pgx.Tx, agentID string) map[string]string {
	out := map[string]string{}
	for _, tb := range projectionTables {
		var s string
		if err := tx.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY `+tb.order+`), '[]')::text FROM `+tb.name+` t WHERE agent_id = $1`, agentID).Scan(&s); err != nil {
			t.Fatalf("dump %s: %v", tb.name, err)
		}
		out[tb.name] = s
	}
	return out
}

func (e *env) checkRebuild() {
	t := e.t
	rows, err := e.db.Pool.Query(e.ctx, `SELECT agent_id FROM gw_agent_state`)
	if err != nil {
		t.Fatal(err)
	}
	agents, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range agents {
		tx, err := e.db.Pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		stored := dump(e.ctx, t, tx, agent)
		if err := projectiontest.Replay(e.ctx, tx, agent); err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		rebuilt := dump(e.ctx, t, tx, agent)
		for _, tb := range projectionTables {
			if stored[tb.name] != rebuilt[tb.name] {
				t.Errorf("%s of %s rebuilt from the log differs:\nstored  %s\nrebuilt %s", tb.name, agent, stored[tb.name], rebuilt[tb.name])
			}
		}
		tx.Rollback(e.ctx)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func jsonChanges(in map[string]*string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range in {
		if v == nil {
			out[k] = nil
			continue
		}
		b, _ := json.Marshal(*v)
		out[k] = b
	}
	return out
}
