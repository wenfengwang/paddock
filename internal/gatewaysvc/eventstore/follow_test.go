// SPDX-License-Identifier: AGPL-3.0-only

package eventstore_test

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

type liveQueries struct{ rows []int64 }
type liveQueryKey struct{}

func (*liveQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "FROM gw_live") {
		return context.WithValue(ctx, liveQueryKey{}, true)
	}
	return ctx
}

func (q *liveQueries) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if ctx.Value(liveQueryKey{}) != nil {
		q.rows = append(q.rows, d.CommandTag.RowsAffected())
	}
}

func TestAFollowerIsToldOfWhatComesAfterItsSignal(t *testing.T) {
	db, agent, ctx := storetest.Open(t), ids.New("agt"), t.Context()
	log := db.Store(eventstore.Options{}).Log(agent)
	signal := log.Signal(ctx)
	f := log.Follow(0, eventstore.Filter{})
	look := func(want int) {
		t.Helper()
		if items, more, err := f.Look(ctx); err != nil || more || len(items) != want {
			t.Fatalf("got %v, more=%v, %v; want %d", items, more, err, want)
		}
	}
	look(0)
	for range 3 {
		storetest.Append(t, log, ev(metadata, ""))
	}
	<-signal
	look(3)
	db.AgentChanged(t, agent)
	<-signal
	look(0)
}

func TestAFollowerIsToldOfACopyAndOfADeletion(t *testing.T) {
	db, source, ctx := storetest.Open(t), ids.New("agt"), ctxT(t)
	s, only := db.Store(eventstore.Options{}), ev(metadata, "")
	add(t, s.Log(source), only)
	log := s.Log(markPending(t, db, source))
	signal := log.Signal(ctx)
	told := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatalf("no follower is told of %s", what)
		}
	}
	told("the copy", log.Fork(ctx, eventstore.ForkOptions{Source: source, Stop: only.Id,
		Rename: func(e *corev1.Event) { e.Id = ids.New("evt") },
		Check:  func(context.Context, pgx.Tx) error { return nil },
		Copied: func(context.Context, *eventstore.Tx) error { return nil }}))
	told("the deletion", log.Delete(ctx, func(*eventstore.Tx) error { return nil }))
}

func TestLiveSubscriptionRows(t *testing.T) {
	db, ctx := storetest.Open(t), ctxT(t)
	cfg := db.Pool.Config()
	var queries liveQueries
	cfg.ConnConfig.Tracer = &queries
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	agent, a, b := ids.New("agt"), ids.New("ses"), ids.New("ses")
	log := eventstore.New(pool, db.Pool, db.Changes, eventstore.Options{}).Log(agent)
	publish := func(key, session, typ string) {
		t.Helper()
		e := ev(typ, session)
		e.OccurredAt = "2026-12-01T08:30:00.123Z"
		publish(t, log, eventstore.LiveFrame{Key: key, Event: e})
	}
	const partial = "message.partial"
	publish("other", b, partial)
	publish("progress", a, "message.progress")
	publish("agent", "", partial)
	publish("first", a, partial)
	publish("second", a, partial)
	sub := func(after int64) *storetest.Reader {
		t.Helper()
		return storetest.Read(ctx, t, log, 0, eventstore.Filter{SessionID: &a, AgentLevelAfter: &after, Types: []string{partial}})
	}
	read := func(s *storetest.Reader, keys ...string) {
		t.Helper()
		queries.rows = nil
		for _, key := range keys {
			it, err := s.Next()
			if err != nil || it.Live == nil || it.Live.Key != key {
				t.Fatalf("want live key %s, got %+v, %v", key, it.Live, err)
			}
		}
		if len(queries.rows) != 1 || queries.rows[0] != int64(len(keys)) {
			t.Errorf("live SQL rows %v, want one query returning %d", queries.rows, len(keys))
		}
	}
	s := sub(0)
	read(s, "agent", "first", "second")
	publish("first", a, partial)
	read(s, "first")
	read(sub(math.MaxInt64), "second", "first")
}

func TestLiveLateCommit(t *testing.T) {
	db, ctx := storetest.Open(t), ctxT(t)
	agent := ids.New("agt")
	log := db.Store(eventstore.Options{}).Log(agent)
	publish := func(key string) {
		t.Helper()
		publish(t, log, liveFrame(key, "ses_1", ""))
	}
	publish("slow")
	sub := storetest.Read(ctx, t, log, 0, eventstore.Filter{})
	next := func(key string) {
		t.Helper()
		it, err := sub.Next()
		if err != nil || it.Live == nil || it.Live.Key != key {
			t.Fatalf("want %s, got %+v, %v", key, it.Live, err)
		}
	}
	next("slow")
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	tag, err := tx.Exec(ctx, `UPDATE gw_live SET pos=nextval('gw_live_pos'),published_at=clock_timestamp()-interval '5 seconds'
 WHERE agent_id=$1 AND key='slow'`, agent)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("updating slow frame: %v, %v", tag, err)
	}
	publish("fast")
	next("fast")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	publish("wake")
	next("slow")
	next("wake")
}
