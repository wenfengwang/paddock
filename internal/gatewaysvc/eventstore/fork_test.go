// SPDX-License-Identifier: AGPL-3.0-only

package eventstore_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func markPending(t *testing.T, db *storetest.DB, source string) string {
	t.Helper()
	agent := ids.New("agt")
	if err := pgx.BeginFunc(ctxT(t), db.Pool, func(tx pgx.Tx) error { return eventstore.MarkPending(ctxT(t), tx, agent, source) }); err != nil {
		t.Fatal(err)
	}
	return agent
}

func stored(t *testing.T, db *storetest.DB, agent string) (n int) {
	t.Helper()
	if err := db.Pool.QueryRow(ctxT(t), `SELECT count(*) FROM gw_events WHERE agent_id = $1`, agent).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAForkHasTheSourceAsItIsWithTheLastPage(t *testing.T) {
	t.Parallel()
	ctx, db, source := ctxT(t), storetest.Open(t), ids.New("agt")
	s, agent := db.Store(eventstore.Options{PageSize: 2}), markPending(t, db, source)
	events := evs(5)
	add(t, s.Log(source), events...)
	var seen []int
	opts := eventstore.ForkOptions{Source: source, Stop: events[4].Id,
		Rename: func(e *corev1.Event) { e.Id = ids.In(agent, e.Id) },
		Check: func(context.Context, pgx.Tx) error {
			if seen = append(seen, len(readAll(t, s.Log(agent), eventstore.Filter{}))); len(seen) != 2 {
				return nil
			}
			add(t, s.Log(source), evs(2)...)
			return nil
		},
		Copied: func(ctx context.Context, tx *eventstore.Tx) error {
			if tx.Head != 7 {
				t.Errorf("the copy ends at %d, want the source's 7", tx.Head)
			}
			return tx.Append(ctx, evs(1)...)
		}}
	for range 2 {
		if err := s.Log(agent).Fork(ctx, opts); err != nil {
			t.Fatal(err)
		}
	}
	if want := []int{0, 0, 0, 0, 8}; !slices.Equal(seen, want) {
		t.Errorf("before each page, and before a repeat, a reader sees %v events, want %v", seen, want)
	}
	copied := readAll(t, s.Log(agent), eventstore.Filter{})
	if got := seqs(copied); !slices.Equal(got, span(1, 8)) {
		t.Fatalf("the copy has the offsets %v", got)
	}
	for i, e := range readAll(t, s.Log(source), eventstore.Filter{}) {
		if e.Id, e.AgentId = ids.In(agent, e.Id), agent; !proto.Equal(e, copied[i]) {
			t.Errorf("the copy of event %d is %v, want %v", e.Seq, copied[i], e)
		}
	}
}

func TestAPurgeTakesOnlyWhatNoLogHas(t *testing.T) {
	t.Parallel()
	ctx, db, source := ctxT(t), storetest.Open(t), ids.New("agt")
	s, agent := db.Store(eventstore.Options{PageSize: 2}), markPending(t, db, source)
	events := evs(5)
	add(t, s.Log(source), events...)
	pages, cut := 0, errors.New("cut")
	opts := eventstore.ForkOptions{Source: source, Stop: events[0].Id, Rename: func(e *corev1.Event) { e.Id = ids.In(agent, e.Id) },
		Check: func(context.Context, pgx.Tx) error {
			if pages++; pages == 3 {
				return cut
			}
			return nil
		}}
	if err := s.Log(agent).Fork(ctx, opts); !errors.Is(err, cut) {
		t.Fatal(err)
	}
	for id, want := range map[string]int{source: 5, agent: 4} {
		if err := s.Log(id).Purge(ctx); err != nil || stored(t, db, id) != want {
			t.Fatalf("a purge leaves %d events, want %d: %v", stored(t, db, id), want, err)
		}
	}
	if err := s.Log(agent).GiveUpCopy(ctx); err != nil || stored(t, db, agent) != 0 {
		t.Fatalf("a copy that was given up has %d events: %v", stored(t, db, agent), err)
	}
	if err := s.Log(agent).Fork(ctx, opts); !errors.Is(err, eventstore.ErrNotPending) {
		t.Fatalf("a copy that was given up goes on: %v", err)
	}
	if got := add(t, s.Log(agent), evs(1)...); got[0] != 1 {
		t.Fatalf("the first event of a log without its copy is at %d", got[0])
	}
}
