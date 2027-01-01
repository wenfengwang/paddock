// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"fmt"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection/projectiontest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/viewstore"
)

func (e *env) refold() {
	e.t.Helper()
	if err := pgx.BeginFunc(e.ctx, e.db.Pool, func(tx pgx.Tx) error { return projectiontest.Replay(e.ctx, tx, e.agent) }); err != nil {
		e.t.Fatal(err)
	}
}

func (q *historyTrace) measure(t *testing.T, what string, f func()) historyRows {
	t.Helper()
	goruntime.GC()
	before, peak := rss()
	q.take()
	start := time.Now()
	f()
	took := time.Since(start)
	rows := q.take()
	after, high := rss()
	t.Logf("%s: %+v, %s; RSS %d -> %d KiB, peak %d -> %d KiB", what, rows, took, before, after, peak, high)
	if after-before > 256<<10 {
		t.Fatalf("%s grew RSS by %d KiB", what, after-before)
	}
	return rows
}

type largeSession struct {
	big, small string
	turns      []string
	n, per     int
}

func (e *env) seedLargeSession() largeSession {
	n, per := envInt("PADDOCK_LARGE_SESSION_EVENTS", 200000), envInt("PADDOCK_LARGE_SESSION_TURN", 1000)
	e.createAgent(true)
	big, small := e.sessionOf(e.agent), e.sessionOf(e.agent)
	e.sessionOf(e.agent)
	start := time.Now()
	var turns []string
	for i := 0; i < n; i += per {
		turn := fmt.Sprintf("trn_big_%06d", i/per)
		turns = append(turns, turn)
		e.startTurn(big, turn)
		e.seedMessages(big, "main", turn, min(per, n-i), envInt("PADDOCK_LARGE_SESSION_TEXT", 200))
		e.endTurn(big, turn)
	}
	e.t.Logf("seeded %d message.created events in %s", n, time.Since(start))
	start = time.Now()
	e.refold()
	e.t.Logf("built the view of %d events in %s", n, time.Since(start))
	return largeSession{big, small, turns, n, per}
}

func (e *env) watchStart(path string) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, path)
	if f := next(e.t, ch); f.event != "snapshot" {
		e.t.Fatalf("the first frame: %s", f.event)
	}
	for next(e.t, ch).event != "synced" {
	}
}

func TestALargeSessionIsServedFromStoredRows(t *testing.T) {
	var trace historyTrace
	e := newEnvWith(t, envOptions{tracer: &trace})
	t.Cleanup(public.SetTimings(200*time.Millisecond, time.Hour))
	s := e.seedLargeSession()
	trace.synced = e.head()
	base := "/v1/sessions/" + s.big
	t.Run("a cold open reads stored turns", func(t *testing.T) {
		e.cold()
		t.Cleanup(e.srv.Close)
		read := func(what string, f func()) {
			t.Helper()
			if rows := trace.measure(t, what, f); !rows.storedPage(s.per) {
				t.Fatalf("%s: want a bounded page of stored turns and items without replay, got %+v", what, rows)
			}
		}
		var view resp
		read("a cold view", func() { view = e.do("GET", base+"/view", "") })
		e.want(view, 200, "")
		got := view.body["turns"].([]any)
		if len(got) < 1 || len(got) > 20 {
			t.Fatalf("the view holds %d turns", len(got))
		}
		last := got[len(got)-1].(map[string]any)
		if last["id"] != s.turns[len(s.turns)-1] || len(last["items"].([]any)) != s.n-(len(s.turns)-1)*s.per {
			t.Fatalf("last turn %v has %d items", last["id"], len(last["items"].([]any)))
		}
		var page resp
		read("the newest history page", func() { page = e.do("GET", base+"/history", "") })
		e.want(page, 200, "")
		cursor := page.body["nextCursor"].(string)
		newest := len(page.body["turns"].([]any))
		read("the page before it", func() { page = e.do("GET", base+"/history?cursor="+cursor, "") })
		e.want(page, 200, "")
		older := page.body["turns"].([]any)
		if end := older[len(older)-1].(map[string]any)["id"]; end != s.turns[len(s.turns)-newest-1] {
			t.Fatalf("the second page ends at %v", end)
		}
		read("a watch's start", func() { e.watchStart(base + "/watch") })
	})

	t.Run("a cold list reads stored summaries", func(t *testing.T) {
		e.startTurn(s.small, "trn_small")
		e.cold()
		t.Cleanup(e.srv.Close)
		var r resp
		reads := trace.measure(t, "a cold list", func() {
			r = e.do("GET", "/v1/agents/"+e.agent+"/sessions?order=lastActivityAt", "")
		})
		e.want(r, 200, "")
		if reads.heads < 3 || reads.objects > 4 || reads.events > 1 {
			t.Fatalf("want three stored summaries and at most the new turn start, got %+v", reads)
		}
		rows := r.list()
		if len(rows) != 3 {
			t.Fatalf("listed %d sessions, want 3", len(rows))
		}
		byID := map[string]map[string]any{}
		for _, row := range rows {
			session := row.(map[string]any)
			byID[session["id"].(string)] = session["summary"].(map[string]any)
		}
		sum := byID[s.big]
		lt, _ := sum["lastTurn"].(map[string]any)
		if sum["running"] != false || lt["id"] != s.turns[len(s.turns)-1] || lt["state"] != "completed" || sum["lastActivityAt"] != e.last(s.big).RecordedAt {
			t.Fatalf("the large session's summary %v", sum)
		}
		if running := byID[s.small]; running["running"] != true || running["lastTurn"].(map[string]any)["id"] != "trn_small" {
			t.Fatalf("a running session's summary %v", running)
		}
	})

	t.Run("an append reads what is open", func(t *testing.T) {
		e.startTurn(s.big, "trn_next")
		e.seedMessages(s.big, "main", "trn_next", 1000, 20)
		row := `SELECT octet_length(data)::text FROM gw_view_objects WHERE session_id = $1 AND id = 'trn_next'`
		small := e.row(row, s.big)
		var facts []*corev1.Event
		for i := range 1000 {
			facts = append(facts, e.eventOn(s.big, "main", ptr("trn_next"), "session.model_message.stopped", fmt.Sprintf(`{"modelMessageId":"mm_%d","stopReason":"tool_use"}`, i)),
				e.eventOn(s.big, "main", ptr("trn_next"), "session.run.ended", `{"subtype":"success","isError":false,"text":"done"}`),
				e.eventOn(s.big, "main", ptr("trn_next"), "session.error.raised", `{"type":"rate_limited","message":"again","retrying":true}`))
		}
		e.append(facts...)
		reads := trace.measure(t, "an append", func() {
			e.childEvent(s.big, "main", ptr("trn_next"), "message.created", `{"state":"complete","message":{"id":"msg_next","kind":"assistant.text","text":"hi","replyTo":null,"metadata":{}}}`)
		})
		if reads != (historyRows{heads: 1, objects: 2}) {
			t.Fatalf("want the session's state, its main thread and its open turn, got %+v", reads)
		}
		if size := e.row(`SELECT (octet_length(state) < 1000)::text FROM gw_sessions WHERE session_id = $1`, s.big); size != "true" {
			t.Fatal("the state grew with the session")
		}
		if large := e.row(row, s.big); len(large) > len("1000") || large > "1000" && len(large) == 4 {
			t.Fatalf("the turn grew with its events, from %s to %s bytes", small, large)
		}
	})
}

func TestAWatchReadsAnOpenChildTurnWithoutItsItems(t *testing.T) {
	var trace historyTrace
	e := newEnvWith(t, envOptions{tracer: &trace})
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "sub_1", ptr("trn_m"), "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":false}`)
	e.childEvent(s, "sub_1", ptr("trn_s"), "session.turn.started", `{"triggers":[]}`)
	e.seedMessages(s, "sub_1", "trn_s", 1000, 20)
	e.childEvent(s, "sub_1", ptr("trn_s"), "session.model_message.stopped", `{"modelMessageId":"mm_1","stopReason":"tool_use"}`)
	e.childEvent(s, "sub_1", ptr("trn_s"), "session.run.ended", `{"subtype":"success","isError":false,"text":"done"}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	var ch <-chan sseFrame
	reads := trace.measure(t, "a watch beside an open child turn", func() {
		ch, _ = e.stream(ctx, "/v1/sessions/"+s+"/watch")
		for next(t, ch).event != "synced" {
		}
	})
	if reads.events > 10 {
		t.Fatalf("the watch read the child turn's items: %+v", reads)
	}
	e.agentEvent("agent.sandbox.slept", `{}`)
	for {
		f := next(t, ch)
		if turn, ok := f.data["turn"].(map[string]any); ok && turn["id"] == "trn_s" {
			if turn["state"] != "unknown" || len(turn["results"].([]any)) != 1 || turn["modelMessageStops"].(map[string]any)["mm_1"] != "tool_use" {
				t.Fatalf("the turn's frame when the sandbox slept: %v", turn)
			}
			return
		}
	}
}

// seedSleeps has the agent sleep and wake n times.
func (e *env) seedSleeps(n int) {
	e.t.Helper()
	var evs []*corev1.Event
	for range n {
		evs = append(evs, &corev1.Event{Data: storetest.Data("agent.sandbox.slept", `{}`)}, &corev1.Event{Data: storetest.Data("agent.sandbox.woke", `{"trigger":"message"}`)})
	}
	e.seed(evs...)
	e.exec(`UPDATE gw_agent_state SET slept_seq = $2 WHERE agent_id = $1`, e.agent, e.head()-1)
}

func TestAnIdleSessionCostsTheSameHoweverOftenItsAgentSlept(t *testing.T) {
	var trace historyTrace
	e := newEnvWith(t, envOptions{tracer: &trace})
	e.createAgent(true)
	var idle []string
	for range 40 {
		idle = append(idle, e.sessionOf(e.agent))
	}
	e.startTurn(idle[0], "trn_serve")
	e.task(idle[0], "trn_serve", "task_serve", false)
	e.endTurn(idle[0], "trn_serve")
	views := viewstore.New(e.store, e.opts.Pool, viewstore.Options{})
	sess := viewstore.Session{AgentID: e.agent, ID: idle[0], CreatedSeq: e.last(idle[0], "session.lifecycle.created").Seq}
	left := e.head()
	reads := func(sleeps int) (rows [6]historyRows, fetched [6]int64) {
		w := views.Watch(sess)
		shows := func(state, reason string) viewstore.Apply {
			return func(f *view.Fold, _ int64, _ []view.Change, _ bool) error {
				if tk, ok := f.Task("task_serve"); !ok || tk.State != state || tk.GetReason() != reason {
					return fmt.Errorf("after %d sleeps the open task is %v, want %s %s", sleeps, tk, state, reason)
				}
				return nil
			}
		}
		if err := w.Start(e.ctx, -1, shows("running", "")); err != nil {
			t.Fatal(err)
		}
		e.agentEvent("agent.sandbox.slept", `{}`)
		quiet := idle[len(idle)-1]
		idle = idle[:len(idle)-1]
		for i, read := range []func() error{
			func() error { return w.Refresh(e.ctx, shows("unknown", "sandbox_asleep")) },
			func() error {
				_, _, err := projection.Welcome(e.ctx, e.opts.Pool, &projection.Agent{ID: e.agent}, "instance")
				return err
			},
			func() error { e.listed(); return nil },
			func() error {
				e.childEvent(quiet, "main", nil, "session.metadata.updated", `{"changes":{}}`)
				return nil
			},
			func() error { e.want(e.do("GET", "/v1/sessions/"+sess.ID+"/view", ""), 200, ""); return nil },
			func() error { return views.Watch(sess).Start(e.ctx, left, shows("unknown", "sandbox_asleep")) },
		} {
			before := e.logRowsRead()
			rows[i] = trace.measure(t, fmt.Sprintf("read %d after %d sleeps", i, sleeps), func() {
				if err := read(); err != nil {
					t.Fatal(err)
				}
			})
			fetched[i] = e.logRowsRead() - before
		}
		return rows, fetched
	}
	e.exec(`ALTER TABLE gw_events SET (autovacuum_enabled = false)`)
	e.seedSleeps(20)
	few, fewFetched := reads(20)
	e.exec(`ANALYZE gw_events`)
	e.seedSleeps(20000)
	// What an ANALYZE beside the write of these leaves: their pages without their rows.
	e.exec(`UPDATE pg_class SET reltuples = 44, relpages = pg_relation_size('gw_events') / 8192 WHERE relname = 'gw_events'`)
	many, manyFetched := reads(20000)
	t.Logf("rows of the log that the database read: %v after 20 sleeps, %v after 20,000", fewFetched, manyFetched)
	if few != many {
		t.Fatalf("a refresh, a hello, a list, an append, a view and a resume read %+v after 20 sleeps, %+v after 20,000", few, many)
	}
	for i, n := range manyFetched {
		if n > fewFetched[i]+100 {
			t.Fatalf("read %d had the database read %d rows of the log after 20 sleeps, %d after 20,000", i, fewFetched[i], n)
		}
	}
}

func BenchmarkLargeSessionReads(b *testing.B) {
	setup := newEnv(b)
	s := setup.seedLargeSession()
	base := "/v1/sessions/" + s.big
	page := setup.do("GET", base+"/history", "")
	setup.want(page, 200, "")
	cursor := page.body["nextCursor"].(string)
	run := func(name string, read func(*env)) {
		b.Run(name, func(b *testing.B) {
			e := *setup
			e.t = b
			defer func() { e.srv.Close() }()
			for b.Loop() {
				b.StopTimer()
				e.cold()
				b.StartTimer()
				read(&e)
			}
			if mean := b.Elapsed() / time.Duration(b.N); mean > 3*time.Second {
				b.Errorf("a cold read averaged %s, want at most 3s", mean)
			}
		})
	}
	get := func(name, path string) {
		run(name, func(e *env) { e.want(e.do("GET", path, ""), 200, "") })
	}
	get("view", base+"/view")
	get("history", base+"/history")
	get("older", base+"/history?cursor="+cursor)
	run("watch", func(e *env) { e.watchStart(base + "/watch") })
	setup.startTurn(s.small, "trn_small")
	get("list", "/v1/agents/"+setup.agent+"/sessions?order=lastActivityAt")
}

func (e *env) decide(session, thread, turn string) {
	e.t.Helper()
	e.kill(session, "session.thread.killed", thread, &turn, `{"reason":"not_running"}`)
}

func killed(f sseFrame, turn string) bool {
	tr, ok := f.data["turn"].(map[string]any)
	return ok && f.event == "turn" && tr["id"] == turn && tr["state"] == "killed" && tr["reason"] == "not_running"
}

func TestAResumedWatchPushesAKillDecidedAfterItsCursor(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "sub_1", ptr("trn_m"), "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":false}`)
	e.childEvent(s, "sub_1", ptr("trn_s"), "session.turn.started", `{"triggers":[]}`)
	ctx, cancel := context.WithCancel(e.ctx)
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	var cursor string
	for f := next(t, ch); ; f = next(t, ch) {
		if f.event == "synced" {
			cursor = f.id
			break
		}
	}
	cancel()
	e.decide(s, "sub_1", "trn_s")
	ctx, cancel = context.WithCancel(e.ctx)
	defer cancel()
	ch, _ = e.stream(ctx, "/v1/sessions/"+s+"/watch?since="+cursor)
	for f := next(t, ch); f.event != "synced"; f = next(t, ch) {
		if killed(f, "trn_s") {
			return
		}
	}
	t.Fatal("the resumed watch never pushed the decided kill")
}

func TestAWatchPushesAKillDecidedElsewhere(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "sub_1", ptr("trn_m"), "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":false}`)
	e.childEvent(s, "sub_1", ptr("trn_s"), "session.turn.started", `{"triggers":[]}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	for next(t, ch).event != "synced" {
	}
	e.decide(s, "sub_1", "trn_s")
	for {
		if killed(next(t, ch), "trn_s") {
			return
		}
	}
}
