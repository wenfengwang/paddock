// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection/projectiontest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const publicURL = "https://paddock.example.com"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type lifecycle struct {
	mu    sync.Mutex
	woken []string
	asked int
}

func (l *lifecycle) Wake(_ context.Context, _, trigger, cause string) {
	l.mu.Lock()
	l.woken = append(l.woken, trigger+" "+cause)
	l.mu.Unlock()
}

func (l *lifecycle) EventWaits(context.Context, string) {
	l.mu.Lock()
	l.asked++
	l.mu.Unlock()
}

type env struct {
	t     *testing.T
	ctx   context.Context
	db    *storetest.DB
	store *eventstore.Store
	ctl   *control.Service
	svc   *inbox.Service
	life  *lifecycle
	clock *clock
	agent string
	opts  inbox.Options

	commits int
	live    string
}

func newEnv(t *testing.T) *env {
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: inbox.MigrationService, FS: inbox.Migrations()},
	)
	clk := &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
	store := db.Store(eventstore.Options{Now: clk.Now}, projection.Apply)
	e := &env{t: t, ctx: context.Background(), db: db, store: store, agent: ids.New("agt"),
		clock: clk,
		life:  &lifecycle{},
	}
	e.ctl = control.New(control.Options{Store: store, Pool: db.Pool})
	e.opts = inbox.Options{Store: store, Pool: db.Pool, Lifecycle: e.life, PublicURL: publicURL, Now: e.clock.Now}
	e.svc = inbox.New(e.opts)
	t.Cleanup(e.checkRebuild)
	return e
}

var user = control.Requester{
	Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1"), Name: ptr("ada")},
}

func ptr[T any](v T) *T { return &v }

func evt() string { return ids.New("evt") }

func (e *env) createAgent() {
	e.t.Helper()
	if _, err := e.ctl.CreateAgent(e.ctx, control.CreateAgent{AgentID: e.agent, EventID: evt(), Requester: user,
		Commit: directorytest.Create(&linkv1.Definition{Harness: "claude-code"})}); err != nil {
		e.t.Fatalf("create agent: %v", err)
	}
}

func (e *env) createSession(key *string) string {
	e.t.Helper()
	id := ids.New("ses")
	if _, err := e.ctl.CreateSession(e.ctx, control.CreateSession{AgentID: e.agent, SessionID: id, EventID: evt(), Harness: "claude-code", ExternalID: key, Requester: user}); err != nil {
		e.t.Fatalf("create session: %v", err)
	}
	return id
}

func (e *env) events() []*corev1.Event {
	e.t.Helper()
	evs, _, err := e.store.Log(e.agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

func (e *env) since(seq int64) []*corev1.Event {
	e.t.Helper()
	evs, _, err := e.store.Log(e.agent).Read(e.ctx, eventstore.ReadOptions{After: seq, Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

func (e *env) head() int64 {
	e.t.Helper()
	h, err := e.store.Log(e.agent).Head(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return h.Offset
}

func (e *env) row(query string, args ...any) string {
	e.t.Helper()
	var s string
	if err := e.db.Pool.QueryRow(e.ctx, query, args...).Scan(&s); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
	return s
}

func types(evs []*corev1.Event) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = ev.Type
	}
	return out
}

var projectionTables = []struct{ name, order string }{
	{"gw_agent_state", "agent_id"},
	{"gw_sessions", "session_id"},
	{"gw_view_objects", "session_id, kind, id"},
	{"gw_message_ids", "message_id"},
}

func (e *env) queued(session string) int {
	e.t.Helper()
	st, err := projection.SessionState(e.ctx, e.db.Pool, session, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(st.Queued)
}

// checkRebuild checks that the projection rebuilt from the log equals the
// stored one.
func (e *env) checkRebuild() {
	t := e.t
	var n int
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT count(*) FROM gw_agent_state WHERE agent_id = $1`, e.agent).Scan(&n); err != nil || n == 0 {
		return
	}
	tx, err := e.db.Pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	dump := func() map[string]string {
		out := map[string]string{}
		for _, tb := range projectionTables {
			var s string
			if err := tx.QueryRow(e.ctx, `SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY `+tb.order+`), '[]')::text FROM `+tb.name+` t WHERE agent_id = $1`, e.agent).Scan(&s); err != nil {
				t.Fatalf("dump %s: %v", tb.name, err)
			}
			out[tb.name] = s
		}
		return out
	}
	stored := dump()
	if err := projectiontest.Replay(e.ctx, tx, e.agent); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	rebuilt := dump()
	for _, tb := range projectionTables {
		if stored[tb.name] != rebuilt[tb.name] {
			t.Errorf("%s rebuilt from the log differs:\nstored  %s\nrebuilt %s", tb.name, stored[tb.name], rebuilt[tb.name])
		}
	}
}
