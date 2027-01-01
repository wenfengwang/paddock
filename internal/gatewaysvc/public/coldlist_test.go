// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func TestANeverActiveSessionShowsItsCreationsRecordedAt(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	e.clock.add(-time.Hour)
	s := e.session(`{}`)
	created := e.last(s, "session.lifecycle.created")
	if created.OccurredAt == created.RecordedAt {
		t.Fatal("the creation occurred when it was recorded; the test cannot tell the two apart")
	}
	want := created.RecordedAt
	if got := e.listed()[s]["lastActivityAt"]; got != want {
		t.Fatalf("the list's lastActivityAt %v, want the creation's recordedAt %s", got, want)
	}
	r := e.do("GET", "/v1/sessions/"+s, "")
	e.want(r, 200, "")
	if got := r.body["summary"].(map[string]any)["lastActivityAt"]; got != want {
		t.Fatalf("the session's lastActivityAt %v, want the creation's recordedAt %s", got, want)
	}
}

func TestAListWithoutStatisticsReadsItsSummariesFromAFewRows(t *testing.T) {
	n := envInt("PADDOCK_COLDLIST_EVENTS", 50000)
	e := newEnv(t)
	if _, err := e.db.Pool.Exec(e.ctx, `ALTER TABLE gw_events SET (autovacuum_enabled = false)`); err != nil {
		t.Fatal(err)
	}
	e.createAgent(true)
	busy := e.sessionOf(e.agent)
	quiet := []string{e.sessionOf(e.agent), e.sessionOf(e.agent)}
	ids := append([]string{busy}, quiet...)
	for range 8 {
		if _, err := projection.ListViews(e.ctx, e.db.Pool, ids, e.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i += 1000 {
		turn := fmt.Sprintf("trn_busy_%06d", i/1000)
		e.startTurn(busy, turn)
		e.seedMessages(busy, "main", turn, min(1000, n-i), 200)
		e.endTurn(busy, turn)
	}
	e.startTurn(quiet[0], "trn_quiet")
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/sessions?order=lastActivityAt", ""), 200, "")
	for range 8 {
		before := e.logRowsRead()
		if _, err := projection.ListViews(e.ctx, e.db.Pool, ids, e.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if read := e.logRowsRead() - before; read > 1000 {
			t.Fatalf("the summaries of 3 sessions read %d rows of a log of %d events without statistics", read, n)
		}
	}
	cached := 0
	for _, c := range e.db.Pool.AcquireAllIdle(e.ctx) {
		var name string
		err := c.QueryRow(e.ctx, `SELECT name FROM pg_prepared_statements WHERE statement LIKE 'WITH s AS (SELECT agent_id, last_seq AS seq%'`,
			pgx.QueryExecModeSimpleProtocol).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			c.Release()
			continue
		}
		if err != nil {
			c.Release()
			t.Fatal(err)
		}
		cached++
		rows, err := c.Query(e.ctx, `EXPLAIN EXECUTE `+name+`('{`+strings.Join(ids, ",")+`}', true, '{agent.sandbox.slept}', 9223372036854775807, '{agent.sandbox.lost}')`, pgx.QueryExecModeSimpleProtocol)
		if err != nil {
			c.Release()
			t.Fatal(err)
		}
		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		c.Release()
		if err != nil {
			t.Fatal(err)
		}
		if text := strings.Join(plan, "\n"); strings.Contains(text, "Seq Scan on gw_events") {
			t.Fatalf("a pooled connection reads summaries with a plan that scans the event log:\n%s", text)
		}
	}
	if cached == 0 {
		t.Fatal("no pooled connection holds the summaries' prepared statement; the test reads nothing")
	}
}

func (e *env) logRowsRead() int64 { return e.rowsRead("gw_events") }

// rowsRead are the rows of some tables that the database has read since it began.
func (e *env) rowsRead(tables ...string) int64 {
	e.t.Helper()
	for _, c := range append(e.db.Pool.AcquireAllIdle(e.ctx), e.opts.Pool.AcquireAllIdle(e.ctx)...) {
		_, err := c.Exec(e.ctx, `SELECT pg_stat_force_next_flush()`)
		c.Release()
		if err != nil {
			e.t.Fatal(err)
		}
	}
	var n int64
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT sum(coalesce(idx_tup_fetch, 0) + coalesce(seq_tup_read, 0))::bigint FROM pg_stat_user_tables WHERE relname = ANY($1)`, tables).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestAListBesideABusySessionLeavesItsEventsAlone(t *testing.T) {
	n := envInt("PADDOCK_COLDLIST_BUSY_EVENTS", 50000)
	e := newEnv(t)
	if _, err := e.db.Pool.Exec(e.ctx, `ALTER TABLE gw_events SET (autovacuum_enabled = false)`); err != nil {
		t.Fatal(err)
	}
	e.createAgent(true)
	busy := e.sessionOf(e.agent)
	var quiet []string
	for range 6 {
		quiet = append(quiet, e.sessionOf(e.agent))
	}
	for i := 0; i < n; i += 1000 {
		turn := fmt.Sprintf("trn_busy_%06d", i/1000)
		e.startTurn(busy, turn)
		e.seedMessages(busy, "main", turn, min(1000, n-i), 200)
		e.endTurn(busy, turn)
	}
	list := func() int64 {
		before := e.logRowsRead()
		r := e.do("GET", "/v1/agents/"+e.agent+"/sessions?order=lastActivityAt", "")
		e.want(r, 200, "")
		return e.logRowsRead() - before
	}
	round := func(stats string, i int, quiet string) {
		e.startTurn(quiet, "trn_quiet")
		e.cold()
		first, later := list(), list()
		t.Logf("%s, round %d beside %d events: the first list read %d rows of the log, the next one %d", stats, i+1, n, first, later)
		if first > 1000 || later > 1000 {
			t.Fatalf("%s, round %d: a list read %d and then %d rows of a log of %d events", stats, i+1, first, later, n)
		}
	}
	for i := range 3 {
		round("without statistics", i, quiet[i])
	}
	if _, err := e.db.Pool.Exec(e.ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		round("with statistics", i, quiet[3+i])
	}
}

func TestAReadTakesNoMoreOfALongSessionThanItShows(t *testing.T) {
	e := newEnv(t)
	e.exec(`ALTER TABLE gw_events SET (autovacuum_enabled = false)`)
	e.exec(`ALTER TABLE gw_view_objects SET (autovacuum_enabled = false)`)
	e.createAgent(true)
	long, quiet := e.sessionOf(e.agent), e.sessionOf(e.agent)
	e.startTurn(quiet, "trn_quiet")
	for i := range 50 {
		var turns []*corev1.Event
		for j := range 100 {
			turn := fmt.Sprintf("trn_%d_%d", i, j)
			turns = append(turns, e.eventOn(long, "main", &turn, "session.turn.started", `{"origin":"user"}`),
				e.eventOn(long, "main", &turn, "session.turn.ended", `{"outcome":"completed"}`))
		}
		e.append(turns...)
	}
	e.seedMessages(quiet, "main", "trn_quiet", 3, 20)
	get := func(path string) func() {
		return func() { e.want(e.do("GET", "/v1/"+path, ""), 200, "") }
	}
	touch := func(session string) func() {
		return func() { e.childEvent(session, "main", nil, "session.metadata.updated", `{"changes":{}}`) }
	}
	reads := map[string]func(){
		"a list":                      get("agents/" + e.agent + "/sessions"),
		"a page of the quiet session": get("sessions/" + quiet + "/history"),
		"a page of the long one":      get("sessions/" + long + "/history?limit=5"),
		"an append":                   touch(quiet),
		"an append to the long one":   touch(long),
		"what changed since": func() {
			if got, err := projection.AgentSessionChanges(e.ctx, e.opts.Pool, e.agent, "", 5, nil, e.clock.Now()); err != nil || len(got.Sessions) != 2 {
				t.Fatalf("the sessions that changed are %+v, %v", got, err)
			}
		},
		"a hello": func() {
			turns, err := projection.OpenMainTurns(e.ctx, e.opts.Pool, e.agent)
			if err != nil || len(turns) != 1 {
				t.Fatalf("the open turns are %v, %v", turns, err)
			}
			if _, err := projection.SessionState(e.ctx, e.opts.Pool, quiet, 0); err != nil {
				t.Fatal(err)
			}
		},
		"a fold of the log": func() {
			e.exec(`UPDATE gw_sessions SET fold = 0 WHERE session_id = $1`, quiet)
			get("sessions/" + quiet)()
		},
		"an answer to nothing": func() {
			e.want(e.do("POST", "/v1/sessions/"+quiet+"/questions/"+ids.New("evt")+"/answer", `{"dismiss":true}`), 404, "not_found")
		},
	}
	for _, statistics := range []struct{ what, take string }{
		{"without statistics", `SELECT 1`},
		{"with statistics", `ANALYZE gw_events, gw_view_objects`},
		{"with those taken beside the log's write", `UPDATE pg_class SET reltuples = 44, relpages = pg_relation_size('gw_events') / 8192 WHERE relname = 'gw_events'`},
	} {
		e.exec(statistics.take)
		for what, read := range reads {
			before := e.rowsRead("gw_events", "gw_view_objects")
			read()
			if n := e.rowsRead("gw_events", "gw_view_objects") - before; n > 200 {
				t.Errorf("%s, %s read %d rows", statistics.what, what, n)
			}
		}
	}
}
