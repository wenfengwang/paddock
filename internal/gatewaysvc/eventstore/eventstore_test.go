// SPDX-License-Identifier: AGPL-3.0-only

package eventstore_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func newStore(t *testing.T) *eventstore.Store {
	return storetest.Open(t).Store(eventstore.Options{})
}

func newLog(t *testing.T) eventstore.Log { return newStore(t).Log(ids.New("agt")) }

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func ptr[T any](v T) *T { return &v }

const (
	metadata = "agent.metadata.updated"
	slept    = "agent.sandbox.slept"
	woke     = "agent.sandbox.woke"
	created  = "session.lifecycle.created"
	message  = "message.created"
	queued   = "message.queued"
)

func ev(typ, session string) *corev1.Event {
	data := `{}`
	if typ == message || typ == queued {
		data = `{"message":{"id":"msg_1","kind":"assistant.text","text":"hello"}}`
	}
	e := &corev1.Event{Id: ids.New("evt"), Data: storetest.Data(typ, data)}
	if session != "" {
		e.SessionId = &session
	}
	return e
}

func evs(n int) []*corev1.Event {
	out := make([]*corev1.Event, n)
	for i := range out {
		out[i] = ev(metadata, "")
	}
	return out
}

func try(ctx context.Context, l eventstore.Log, events ...*corev1.Event) error {
	return l.Change(ctx, func(tx *eventstore.Tx) error { return tx.Append(ctx, events...) })
}

func add(t *testing.T, l eventstore.Log, events ...*corev1.Event) []int64 {
	t.Helper()
	storetest.Append(t, l, events...)
	return seqs(events)
}

func readAll(t *testing.T, l eventstore.Log, f eventstore.Filter) []*corev1.Event {
	t.Helper()
	var out []*corev1.Event
	after := int64(0)
	for {
		page, more, err := l.Read(ctxT(t), eventstore.ReadOptions{After: after, Limit: 1000, Filter: f})
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		out = append(out, page...)
		if len(page) > 0 {
			after = page[len(page)-1].Seq
		}
		if !more {
			return out
		}
	}
}

func seqs(events []*corev1.Event) []int64 {
	out := make([]int64, len(events))
	for i, e := range events {
		out[i] = e.Seq
	}
	return out
}

func span(from, to int64) []int64 {
	var out []int64
	for s := from; s <= to; s++ {
		out = append(out, s)
	}
	return out
}

func TestOffsets(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	if h, err := l.Head(ctx); err != nil || h != (eventstore.Head{}) {
		t.Fatalf("head of a new log = %+v, %v; want zero", h, err)
	}
	if got := add(t, l, ev(metadata, "")); !slices.Equal(got, []int64{1}) {
		t.Fatalf("first append = %v, want 1", got)
	}
	if got := add(t, l, evs(3)...); !slices.Equal(got, span(2, 4)) {
		t.Fatalf("second append = %v, want 2..4", got)
	}
	if err := l.Change(ctx, func(tx *eventstore.Tx) error {
		if tx.Head != 4 {
			t.Errorf("a change sees the head at %d, want 4", tx.Head)
		}
		return tx.Append(ctx)
	}); err != nil {
		t.Fatalf("a change without an event: %v", err)
	}
	h, err := l.Head(ctx)
	if err != nil || h.Offset != 4 {
		t.Fatalf("head = %+v, %v; want offset 4", h, err)
	}
	all := readAll(t, l, eventstore.Filter{})
	if got := seqs(all); !slices.Equal(got, span(1, 4)) {
		t.Fatalf("seqs = %v", got)
	}
	for i := 1; i < len(all); i++ {
		if all[i].RecordedAt < all[i-1].RecordedAt {
			t.Fatalf("recordedAt of %d is before that of %d", all[i].Seq, all[i-1].Seq)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	db, agent, now := storetest.Open(t), ids.New("agt"), time.Date(2026, 12, 1, 8, 30, 0, 123_000_000, time.UTC)
	l := db.Store(eventstore.Options{Now: func() time.Time { return now }}).Log(agent)
	e := &corev1.Event{Id: ids.New("evt"), OccurredAt: "2026-12-01T08:29:59.001Z", SessionId: ptr("ses_1"), ThreadId: ptr("main"), TurnId: ptr("trn_1"),
		Cause: ptr("evt_cause"), Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1"), Name: ptr("ada")},
		Data: storetest.Data("session.turn.started", `{"origin":"harness","triggers":[{"kind":"task","id":"bash_1","outcome":"completed"}],"harnessTurnId":null,"continues":null,"via":null}`)}
	b := &corev1.Event{Data: storetest.Data(slept, `{}`)}
	want := []*corev1.Event{proto.CloneOf(e), proto.CloneOf(b)}
	add(t, l, e, b)
	got := readAll(t, l, eventstore.Filter{})
	if len(got) != 2 {
		t.Fatalf("read %d events, want 2", len(got))
	}
	want[0].Type, want[1].Type = "session.turn.started", slept
	want[1].Id, want[1].OccurredAt, want[1].Actor = b.Id, "2026-12-01T08:30:00.123Z", &corev1.Actor{Kind: "system"}
	for i, w := range want {
		w.AgentId, w.Seq, w.RecordedAt = agent, int64(i+1), got[i].RecordedAt
		if !proto.Equal(got[i], w) || w.RecordedAt == "" || !ids.Valid("evt", w.Id) {
			t.Errorf("event %d = %v, want %v", i, got[i], w)
		}
		if given := []*corev1.Event{e, b}[i]; !proto.Equal(given, w) {
			t.Errorf("event %d was given to the hooks as %v, want %v", i, given, w)
		}
		if at, err := eventstore.At(ctxT(t), db.Pool, agent, int64(i+1)); err != nil || !proto.Equal(at, w) {
			t.Errorf("the event at %d = %v, %v, want %v", i+1, at, err, w)
		}
	}
	if at, err := eventstore.At(ctxT(t), db.Pool, agent, 3); err != nil || at != nil {
		t.Errorf("the event after the last = %v, %v; want none", at, err)
	}
}

func TestAppendIsWholeOrNothing(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	first := ev(metadata, "")
	add(t, l, first)

	bad := evs(3)
	bad[1].AgentId = "agt_other"
	if err := try(ctx, l, bad...); !errors.Is(err, eventstore.ErrInvalidEvent) {
		t.Fatalf("batch with another agent's event: %v, want ErrInvalidEvent", err)
	}
	dup := evs(3)
	dup[2].Id = first.Id
	if err := try(ctx, l, dup...); !errors.Is(err, eventstore.ErrKeyReused) {
		t.Fatalf("batch reusing an event id: %v, want ErrKeyReused", err)
	}
	if got := seqs(readAll(t, l, eventstore.Filter{})); !slices.Equal(got, []int64{1}) {
		t.Fatalf("after failed appends seqs = %v, want [1]", got)
	}
	if got := add(t, l, evs(2)...); !slices.Equal(got, span(2, 3)) {
		t.Fatalf("next append = %v, want 2..3: a failed append takes no offset", got)
	}
}

func TestProjectedInTheSameTransaction(t *testing.T) {
	t.Parallel()
	db, agent, ctx, boom := storetest.Open(t), ids.New("agt"), ctxT(t), errors.New("boom")
	if _, err := db.Pool.Exec(ctx, `CREATE TABLE notes (note text, seqs bigint[])`); err != nil {
		t.Fatal(err)
	}
	note := func(ctx context.Context, tx *eventstore.Tx, note string, events []*corev1.Event) error {
		_, err := tx.Exec(ctx, `INSERT INTO notes VALUES ($1, $2)`, note, seqs(events))
		return err
	}
	var refused error
	var seen []*corev1.Event
	l := db.Store(eventstore.Options{}, func(ctx context.Context, tx *eventstore.Tx, events []*corev1.Event) error {
		seen = events
		return note(ctx, tx, "first hook", events)
	}, func(ctx context.Context, tx *eventstore.Tx, events []*corev1.Event) error {
		return cmp.Or(note(ctx, tx, "second hook", events), refused)
	}).Log(agent)
	add(t, l, evs(2)...)
	if stored := readAll(t, l, eventstore.Filter{}); len(seen) != 2 || !proto.Equal(seen[0], stored[0]) || !proto.Equal(seen[1], stored[1]) {
		t.Fatalf("the hooks saw %v, stored are %v", seen, stored)
	}

	refused = boom
	if err := try(ctx, l, evs(1)...); !errors.Is(err, boom) {
		t.Fatalf("append that a hook refuses: %v, want boom", err)
	}
	refused = nil
	if err := l.Change(ctx, func(tx *eventstore.Tx) error {
		return cmp.Or(tx.Append(ctx, evs(1)...), note(ctx, tx, "rolled back", nil), boom)
	}); !errors.Is(err, boom) {
		t.Fatalf("change that fails after its append: %v, want boom", err)
	}
	if err := l.Change(ctx, func(tx *eventstore.Tx) error {
		if err := cmp.Or(tx.Append(ctx, evs(1)...), tx.Append(ctx, evs(1)...)); err != nil {
			return err
		}
		return note(ctx, tx, "change", tx.Events)
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := db.Pool.Query(ctx, `SELECT note || ' ' || seqs::text FROM notes ORDER BY ctid`)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if want := []string{"first hook {1,2}", "second hook {1,2}", "first hook {3}", "second hook {3}", "first hook {4}", "second hook {4}", "change {3,4}"}; err != nil || !slices.Equal(notes, want) {
		t.Fatalf("notes = %q, %v, want %q", notes, err, want)
	}
	if got := seqs(readAll(t, l, eventstore.Filter{})); !slices.Equal(got, span(1, 4)) {
		t.Fatalf("seqs = %v, want 1..4", got)
	}
}

func TestChangeDecidesOnTheLogItAppendsTo(t *testing.T) {
	t.Parallel()
	db, agent, ctx := storetest.Open(t), ids.New("agt"), ctxT(t)
	l := db.Store(eventstore.Options{}).Log(agent)
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for range writers {
		wg.Go(func() {
			errs <- l.Change(ctx, func(tx *eventstore.Tx) error {
				var n int64
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM gw_events WHERE agent_id = $1`, agent).Scan(&n); err != nil {
					return err
				}
				if tx.Head != n {
					return fmt.Errorf("the head is %d with %d events", tx.Head, n)
				}
				e := ev(metadata, "")
				e.Cause = ptr(fmt.Sprint(n + 1))
				return tx.Append(ctx, e)
			})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	stored := readAll(t, l, eventstore.Filter{})
	for _, e := range stored {
		if e.GetCause() != fmt.Sprint(e.Seq) {
			t.Fatalf("the event at %d was decided on another log, of %s events", e.Seq, e.GetCause())
		}
	}
	if len(stored) != writers {
		t.Fatalf("%d events, want %d", len(stored), writers)
	}
}

func TestOffsetsAreInTheOrderOfTheCommits(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	first, second, done := ev(metadata, ""), ev(metadata, ""), make(chan error, 1)
	if err := l.Change(ctx, func(tx *eventstore.Tx) error {
		if err := tx.Append(ctx, first); err != nil {
			return err
		}
		go func() { done <- try(ctx, l, second) }()
		select {
		case err := <-done:
			return fmt.Errorf("the second append did not wait for the first one's commit: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		if got := seqs(readAll(t, l, eventstore.Filter{})); len(got) != 0 {
			return fmt.Errorf("a reader sees %v before the commit", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || first.Seq != 1 || second.Seq != 2 {
		t.Fatalf("offsets %d and %d, %v; want 1 and 2", first.Seq, second.Seq, err)
	}
}

func TestHoldInTheCallersTransaction(t *testing.T) {
	t.Parallel()
	db, agent, ctx := storetest.Open(t), ids.New("agt"), ctxT(t)
	l := db.Store(eventstore.Options{}).Log(agent)
	sub := subscribe(t, l, 0, eventstore.Filter{})
	refused := errors.New("refused")
	err := changes.BeginFunc(ctx, db.Pool, func(tx *changes.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE TABLE mine AS SELECT 1`); err != nil {
			return err
		}
		if err := pgx.BeginFunc(ctx, tx, func(pgx.Tx) error {
			held, err := l.Hold(ctx, tx)
			if err != nil {
				return err
			}
			return cmp.Or(held.Append(ctx, evs(2)...), refused)
		}); !errors.Is(err, refused) {
			return fmt.Errorf("the savepoint: %w", err)
		}
		held, err := l.Hold(ctx, tx)
		if err != nil {
			return err
		}
		return held.Append(ctx, ev(metadata, ""))
	})
	if err != nil {
		t.Fatal(err)
	}
	if e := nextEvent(t, sub); e.Seq != 1 {
		t.Fatalf("delivered %d, want 1", e.Seq)
	}
	if got := seqs(readAll(t, l, eventstore.Filter{})); !slices.Equal(got, []int64{1}) {
		t.Fatalf("seqs = %v, want what was appended after the savepoint alone", got)
	}
	if _, err := db.Pool.Exec(ctx, `DROP TABLE mine`); err != nil {
		t.Fatalf("what the caller wrote in the same transaction: %v", err)
	}
}

func TestConcurrent(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	const writers, appends = 6, 15
	view := eventstore.Filter{SessionID: ptr("ses_a"), AgentLevelAfter: ptr(int64(0))}

	var wg sync.WaitGroup
	errs := make(chan error, writers+8)
	done := make(chan struct{})
	for range writers {
		wg.Go(func() {
			for range appends {
				batch := make([]*corev1.Event, 1+rand.IntN(3))
				for i := range batch {
					batch[i] = ev(metadata, []string{"", "ses_a", "ses_b"}[rand.IntN(3)])
				}
				if err := try(ctx, l, batch...); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	var reads, viewReads [][]*corev1.Event
	var rmu sync.Mutex
	var rwg sync.WaitGroup
	for range 4 {
		rwg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				all, _, err := l.Read(ctx, eventstore.ReadOptions{Limit: 100000})
				if err != nil {
					errs <- err
					return
				}
				v, _, err := l.Read(ctx, eventstore.ReadOptions{Limit: 100000, Filter: view})
				if err != nil {
					errs <- err
					return
				}
				rmu.Lock()
				reads, viewReads = append(reads, all), append(viewReads, v)
				rmu.Unlock()
			}
		})
	}
	wg.Wait()
	close(done)
	rwg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	final, finalView := readAll(t, l, eventstore.Filter{}), readAll(t, l, view)
	h, err := l.Head(ctx)
	if err != nil || h.Offset != int64(len(final)) {
		t.Fatalf("head %+v, %v; final log has %d events", h, err, len(final))
	}
	if got := seqs(final); !slices.Equal(got, span(1, int64(len(final)))) {
		t.Fatalf("final log has gaps: %v", got)
	}
	check := func(name string, read, final []*corev1.Event) {
		if len(read) > len(final) {
			t.Fatalf("%s read %d events, more than the final %d", name, len(read), len(final))
		}
		for i := range read {
			if read[i].Id != final[i].Id || read[i].Seq != final[i].Seq {
				t.Fatalf("%s read is not a prefix of the log at %d: %d %s vs %d %s", name, i, read[i].Seq, read[i].Id, final[i].Seq, final[i].Id)
			}
		}
	}
	if len(reads) == 0 {
		t.Fatal("no read ran")
	}
	for i := range reads {
		check("unfiltered", reads[i], final)
		check("session view", viewReads[i], finalView)
	}
}

func TestRepeated(t *testing.T) {
	t.Parallel()
	s, agent, ctx := newStore(t), ids.New("agt"), ctxT(t)
	l := s.Log(agent)
	repeated := func(l eventstore.Log, events ...*corev1.Event) (known bool, err error) {
		err = l.Change(ctx, func(tx *eventstore.Tx) (err error) {
			known, err = tx.Repeated(ctx, events...)
			return err
		})
		return known, err
	}
	add(t, l, ev(metadata, ""))
	batch := evs(2)
	if known, err := repeated(l, batch...); err != nil || known {
		t.Fatalf("new events are repeated: %v, %v", known, err)
	}
	if got := add(t, l, batch...); !slices.Equal(got, span(2, 3)) {
		t.Fatalf("append = %v", got)
	}
	add(t, l, ev(metadata, ""))
	again := []*corev1.Event{{Id: batch[0].Id}, {Id: batch[1].Id}}
	if known, err := repeated(l, again...); err != nil || !known || !slices.Equal(seqs(again), span(2, 3)) {
		t.Fatalf("sent again = %v, %v, %v; want the earlier 2..3", seqs(again), known, err)
	}
	for name, events := range map[string][]*corev1.Event{
		"with another event": {batch[0], ev(metadata, "")}, "in another order": {batch[1], batch[0]}, "after another event": {ev(metadata, ""), batch[1]},
	} {
		if _, err := repeated(l, events...); !errors.Is(err, eventstore.ErrKeyReused) {
			t.Errorf("an event sent again %s: %v, want ErrKeyReused", name, err)
		}
	}
	if known, err := repeated(l, &corev1.Event{Id: batch[1].Id}); err != nil || !known {
		t.Errorf("a part of what was sent = %v, %v; want it known", known, err)
	}
	if _, err := repeated(s.Log(ids.New("agt")), batch[0]); !errors.Is(err, eventstore.ErrKeyReused) {
		t.Fatalf("an event id of another log: %v, want ErrKeyReused", err)
	}
	if got := seqs(readAll(t, l, eventstore.Filter{})); !slices.Equal(got, span(1, 4)) {
		t.Fatalf("seqs = %v, want 1..4", got)
	}
}

func TestEpoch(t *testing.T) {
	t.Parallel()
	db, agent, ctx := storetest.Open(t), ids.New("agt"), ctxT(t)
	l := db.Store(eventstore.Options{}).Log(agent)
	const callers = 8
	epochs := make([]int64, callers)
	var wg sync.WaitGroup
	for i := range epochs {
		wg.Go(func() {
			epochs[i] = storetest.Raise(t, l)
		})
	}
	wg.Wait()
	if slices.Sort(epochs); !slices.Equal(epochs, span(1, callers)) {
		t.Fatalf("raised to %v, want each epoch once", epochs)
	}
	for _, epoch := range []int64{0, callers - 1, callers + 1, callers} {
		err := l.Publish(ctx, epoch, liveFrame("msg_1", "ses_1", "x"))
		if want := epoch == callers; (err == nil) != want || (!want && !errors.Is(err, eventstore.ErrFenced)) {
			t.Fatalf("publish of epoch %d at epoch %d: %v", epoch, callers, err)
		}
	}
	if h, err := l.Head(ctx); err != nil || h != (eventstore.Head{Epoch: callers}) {
		t.Fatalf("head = %+v, %v; want offset 0, epoch %d", h, err, callers)
	}
}

func filterLog(t *testing.T) eventstore.Log {
	l := newLog(t)
	add(t, l, ev(woke, ""), ev(created, "ses_1"), ev(message, "ses_1"), ev(slept, ""))
	add(t, l, ev(created, "ses_2"), ev(message, "ses_2"), ev(woke, ""), ev(queued, "ses_1"))
	return l
}

func TestFilters(t *testing.T) {
	t.Parallel()
	l := filterLog(t)
	for _, tc := range []struct {
		name string
		f    eventstore.Filter
		want []int64
	}{
		{"none", eventstore.Filter{}, span(1, 8)},
		{"session", eventstore.Filter{SessionID: ptr("ses_1")}, []int64{2, 3, 8}},
		{"unknown session", eventstore.Filter{SessionID: ptr("ses_9")}, nil},
		{"agent level", eventstore.Filter{AgentLevelAfter: ptr(int64(0))}, []int64{1, 4, 7}},
		{"agent level after", eventstore.Filter{AgentLevelAfter: ptr(int64(4))}, []int64{7}},
		{"view of ses_1", eventstore.Filter{SessionID: ptr("ses_1"), AgentLevelAfter: ptr(int64(2))}, []int64{2, 3, 4, 7, 8}},
		{"view of ses_2", eventstore.Filter{SessionID: ptr("ses_2"), AgentLevelAfter: ptr(int64(5))}, []int64{5, 6, 7}},
		{"types", eventstore.Filter{Types: []string{woke, queued}}, []int64{1, 7, 8}},
		{"types and session", eventstore.Filter{SessionID: ptr("ses_1"), Types: []string{message}}, []int64{3}},
		{"types and view", eventstore.Filter{SessionID: ptr("ses_2"), AgentLevelAfter: ptr(int64(5)), Types: []string{woke, message}}, []int64{6, 7}},
	} {
		if got := seqs(readAll(t, l, tc.f)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: seqs = %v, want %v", tc.name, got, tc.want)
		}
	}
	page, more, err := l.Read(ctxT(t), eventstore.ReadOptions{After: 3, Limit: 10, Filter: eventstore.Filter{SessionID: ptr("ses_1"), AgentLevelAfter: ptr(int64(2))}})
	if err != nil || more || !slices.Equal(seqs(page), []int64{4, 7, 8}) {
		t.Fatalf("view after 3 = %v, %v, %v", seqs(page), more, err)
	}
}

func TestPaging(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	add(t, l, evs(9)...)
	var after int64
	var pages [][]int64
	for {
		page, more, err := l.Read(ctx, eventstore.ReadOptions{After: after, Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, seqs(page))
		if !more {
			break
		}
		after = page[len(page)-1].Seq
	}
	if want := [][]int64{{1, 2, 3}, {4, 5, 6}, {7, 8, 9}}; !reflect.DeepEqual(pages, want) {
		t.Fatalf("pages = %v, want %v", pages, want)
	}
	page, more, err := l.Read(ctx, eventstore.ReadOptions{After: 9, Limit: 3})
	if err != nil || more || len(page) != 0 {
		t.Fatalf("read after the head = %v, %v, %v", seqs(page), more, err)
	}
	page, more, err = l.Read(ctx, eventstore.ReadOptions{After: 0, Limit: 4, Filter: eventstore.Filter{Types: []string{metadata}}})
	if err != nil || !more || !slices.Equal(seqs(page), span(1, 4)) {
		t.Fatalf("filtered page = %v, %v, %v", seqs(page), more, err)
	}
}

func TestReadBackward(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	add(t, l, evs(9)...)
	add(t, l, ev(slept, "ses_1"), ev(metadata, "ses_1"))
	before := int64(math.MaxInt64)
	var pages [][]int64
	for {
		page, more, err := l.Read(ctx, eventstore.ReadOptions{Before: before, Limit: 4})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, seqs(page))
		if !more {
			break
		}
		before = page[0].Seq
	}
	if want := [][]int64{{8, 9, 10, 11}, {4, 5, 6, 7}, {1, 2, 3}}; !reflect.DeepEqual(pages, want) {
		t.Fatalf("pages = %v, want %v", pages, want)
	}
	page, more, err := l.Read(ctx, eventstore.ReadOptions{Before: 11, Limit: 2, Filter: eventstore.Filter{Types: []string{metadata}}})
	if err != nil || !more || !slices.Equal(seqs(page), []int64{8, 9}) {
		t.Fatalf("filtered page = %v, %v, %v", seqs(page), more, err)
	}
	page, more, err = l.Read(ctx, eventstore.ReadOptions{After: 7, Before: 10, Limit: 5})
	if err != nil || more || !slices.Equal(seqs(page), []int64{8, 9}) {
		t.Fatalf("a bounded page = %v, %v, %v", seqs(page), more, err)
	}
	page, more, err = l.Read(ctx, eventstore.ReadOptions{Before: 1, Limit: 5})
	if err != nil || more || len(page) != 0 {
		t.Fatalf("read before the start = %v, %v, %v", seqs(page), more, err)
	}
}

func subscribe(t *testing.T, l eventstore.Log, after int64, f eventstore.Filter) *storetest.Reader {
	t.Helper()
	return storetest.Read(ctxT(t), t, l, after, f)
}

func nextItem(t *testing.T, sub *storetest.Reader) eventstore.Item {
	t.Helper()
	it, err := sub.Next()
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	return it
}

func nextEvent(t *testing.T, sub *storetest.Reader) *corev1.Event {
	t.Helper()
	for {
		if it := nextItem(t, sub); it.Event != nil {
			return it.Event
		}
	}
}

func TestSubscribeResume(t *testing.T) {
	t.Parallel()
	l := newLog(t)
	add(t, l, evs(5)...)
	sub := subscribe(t, l, 2, eventstore.Filter{})
	errs := make(chan error, 1)
	go func() {
		for i := range 20 {
			if err := try(context.Background(), l, evs(1+i%2)...); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	const total = 5 + 30
	var got []int64
	for int64(len(got)) < total-2 {
		got = append(got, nextEvent(t, sub).Seq)
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, span(3, total)) {
		t.Fatalf("subscription delivered %v, want 3..%d once each", got, total)
	}

	again := subscribe(t, l, 30, eventstore.Filter{})
	for want := int64(31); want <= total; want++ {
		if e := nextEvent(t, again); e.Seq != want {
			t.Fatalf("resumed subscription delivered %d, want %d", e.Seq, want)
		}
	}
	add(t, l, ev(metadata, ""))
	if e := nextEvent(t, again); e.Seq != total+1 {
		t.Fatalf("live event %d, want %d", e.Seq, total+1)
	}
}

func TestSubscribeFiltered(t *testing.T) {
	t.Parallel()
	l := filterLog(t)
	sub := subscribe(t, l, 0, eventstore.Filter{SessionID: ptr("ses_1"), AgentLevelAfter: ptr(int64(2))})
	for _, want := range []int64{2, 3, 4, 7, 8} {
		if e := nextEvent(t, sub); e.Seq != want {
			t.Fatalf("filtered subscription delivered %d, want %d", e.Seq, want)
		}
	}
	h, err := l.Head(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	add(t, l, ev(message, "ses_2"), ev(message, "ses_1"))
	if e := nextEvent(t, sub); e.Seq != h.Offset+2 {
		t.Fatalf("filtered subscription delivered %d, want %d", e.Seq, h.Offset+2)
	}
}

func liveFrame(key, session, text string) eventstore.LiveFrame {
	return liveFrameIn(key, session, "trn_1", text)
}

func liveFrameIn(key, session, turn, text string) eventstore.LiveFrame {
	return eventstore.LiveFrame{Key: key, Event: &corev1.Event{SessionId: &session, ThreadId: ptr("main"), TurnId: &turn,
		OccurredAt: "2026-12-01T08:30:00.123Z", Actor: &corev1.Actor{Kind: "agent"},
		Data: &corev1.EventData{Data: &corev1.EventData_MessagePartial{MessagePartial: &corev1.MessagePartialData{MessageId: key, Kind: "assistant.text", Text: text}}}}}
}

func publish(t *testing.T, l eventstore.Log, frames ...eventstore.LiveFrame) {
	t.Helper()
	for _, f := range frames {
		if err := l.Publish(ctxT(t), 0, f); err != nil {
			t.Fatal(err)
		}
	}
}

func frameText(f *eventstore.LiveFrame) string {
	return f.Event.GetData().GetMessagePartial().GetText()
}

func TestLive(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	add(t, l, ev(created, "ses_1"))
	all := subscribe(t, l, 0, eventstore.Filter{})
	ses1 := subscribe(t, l, 0, eventstore.Filter{SessionID: ptr("ses_1"), AgentLevelAfter: ptr(int64(1))})
	if e := nextEvent(t, all); e.Seq != 1 {
		t.Fatalf("first event %d", e.Seq)
	}
	if e := nextEvent(t, ses1); e.Seq != 1 {
		t.Fatalf("first event %d", e.Seq)
	}

	sent := liveFrame("msg_1", "ses_1", "hel")
	publish(t, l, liveFrame("msg_2", "ses_2", "other"), sent)
	it := nextItem(t, all)
	if it.Live == nil || it.Live.Key != "msg_2" {
		t.Fatalf("unfiltered subscription got %+v, want the msg_2 frame", it)
	}
	it = nextItem(t, all)
	if it.Live == nil || it.Live.Key != "msg_1" || frameText(it.Live) != "hel" {
		t.Fatalf("unfiltered subscription got %+v, want the msg_1 frame", it)
	}
	want := proto.CloneOf(sent.Event)
	want.RecordedAt = want.OccurredAt
	if !proto.Equal(it.Live.Event, want) || want.Type != "message.partial" || want.AgentId == "" {
		t.Fatalf("frame envelope = %+v", it.Live.Event)
	}
	it = nextItem(t, ses1)
	if it.Live == nil || it.Live.Key != "msg_1" {
		t.Fatalf("session subscription got %+v, want only the msg_1 frame", it)
	}
	if h, err := l.Head(ctx); err != nil || h.Offset != 1 {
		t.Fatalf("head after live frames = %+v, %v; a frame takes no offset", h, err)
	}
	add(t, l, ev(message, "ses_1"))
	if e := nextEvent(t, ses1); e.Seq != 2 {
		t.Fatalf("event after frames = %d, want 2", e.Seq)
	}
}

func TestLiveLatestPerKey(t *testing.T) {
	t.Parallel()
	l := newLog(t)
	publish(t, l, liveFrame("msg_1", "ses_1", "h"), liveFrame("msg_1", "ses_1", "hello"), liveFrame("msg_2", "ses_1", "w"))
	sub := subscribe(t, l, 0, eventstore.Filter{})
	got := map[string]string{}
	for len(got) < 2 {
		it := nextItem(t, sub)
		if it.Live == nil {
			t.Fatalf("new subscriber got %+v before the live frames", it)
		}
		if _, dup := got[it.Live.Key]; dup {
			t.Fatalf("frame of %s delivered twice", it.Live.Key)
		}
		got[it.Live.Key] = frameText(it.Live)
	}
	if want := map[string]string{"msg_1": "hello", "msg_2": "w"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("new subscriber got %v, want the latest frame of each key %v", got, want)
	}
}

func nextFrame(t *testing.T, sub *storetest.Reader, key string) {
	t.Helper()
	if it := nextItem(t, sub); it.Live == nil || it.Live.Key != key {
		t.Fatalf("got %+v, want the frame of %s", it, key)
	}
}

func nextSeq(t *testing.T, sub *storetest.Reader, seq int64) {
	t.Helper()
	if it := nextItem(t, sub); it.Event == nil || it.Event.Seq != seq {
		t.Fatalf("got %+v, want event %d", it, seq)
	}
}

func TestLiveAfterCatchUp(t *testing.T) {
	t.Parallel()
	l := newLog(t)
	add(t, l, ev(created, "ses_1"))
	add(t, l, ev("session.turn.started", "ses_1"), ev(message, "ses_1"))
	publish(t, l, liveFrame("msg_2", "ses_1", "so far"))

	sub := subscribe(t, l, 1, eventstore.Filter{})
	nextSeq(t, sub, 2)
	nextSeq(t, sub, 3)
	nextFrame(t, sub, "msg_2")

	add(t, l, ev(message, "ses_1"))
	publish(t, l, liveFrame("msg_3", "ses_1", "so far"))
	nextSeq(t, sub, 4)
	nextFrame(t, sub, "msg_3")
}

func TestLiveEnded(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	end := func(e *corev1.Event, ends ...eventstore.LiveEnd) int64 {
		t.Helper()
		if err := l.Change(ctx, func(tx *eventstore.Tx) error { return cmp.Or(tx.Append(ctx, e), tx.EndLive(ctx, ends)) }); err != nil {
			t.Fatalf("append: %v", err)
		}
		return e.Seq
	}
	add(t, l, ev(created, "ses_1"))
	following := subscribe(t, l, 0, eventstore.Filter{})
	nextSeq(t, following, 1)
	publish(t, l, liveFrameIn("msg_1", "ses_1", "trn_1", "so far"), liveFrameIn("call_1", "ses_1", "trn_1", "so far"),
		liveFrameIn("msg_2", "ses_1", "trn_1", "so far"), liveFrameIn("msg_3", "ses_1", "trn_2", "so far"))
	for _, key := range []string{"msg_1", "call_1", "msg_2", "msg_3"} {
		nextFrame(t, following, key)
	}

	stored := end(ev(message, "ses_1"), eventstore.LiveEnd{Key: "msg_1"}, eventstore.LiveEnd{Key: "call_1"})
	nextSeq(t, following, stored)
	resumed := subscribe(t, l, stored, eventstore.Filter{})
	nextFrame(t, resumed, "msg_2")
	nextFrame(t, resumed, "msg_3")
	replayed := subscribe(t, l, 0, eventstore.Filter{})
	nextSeq(t, replayed, 1)
	nextSeq(t, replayed, stored)
	nextFrame(t, replayed, "msg_2")
	nextFrame(t, replayed, "msg_3")

	ended := end(ev("session.turn.ended", "ses_1"), eventstore.LiveEnd{SessionID: "ses_1", TurnID: "trn_1"})
	nextSeq(t, following, ended)
	publish(t, l, liveFrameIn("msg_3", "ses_1", "trn_2", "so far"), liveFrameIn("msg_4", "ses_2", "trn_1", "so far"))
	nextFrame(t, following, "msg_3")
	nextFrame(t, following, "msg_4")
	late := subscribe(t, l, ended, eventstore.Filter{})
	nextFrame(t, late, "msg_3")
	nextFrame(t, late, "msg_4")

	deleted := end(ev("session.lifecycle.deleted", "ses_1"), eventstore.LiveEnd{SessionID: "ses_1"})
	nextSeq(t, following, deleted)
	publish(t, l, liveFrameIn("msg_4", "ses_2", "trn_1", "so far"))
	nextFrame(t, following, "msg_4")
	late = subscribe(t, l, deleted, eventstore.Filter{})
	nextFrame(t, late, "msg_4")
	lost := end(ev("agent.sandbox.lost", ""), eventstore.LiveEnd{})
	late = subscribe(t, l, deleted, eventstore.Filter{})
	nextSeq(t, late, lost)
	add(t, l, ev(metadata, ""))
	nextSeq(t, late, lost+1)
	nextSeq(t, following, lost)
	nextSeq(t, following, lost+1)
}

func TestLiveExpired(t *testing.T) {
	t.Parallel()
	const ttl = 5 * time.Second
	l := storetest.Open(t).Store(eventstore.Options{LiveTTL: ttl}).Log(ids.New("agt"))
	add(t, l, ev(metadata, ""))
	sub := subscribe(t, l, 0, eventstore.Filter{})
	nextSeq(t, sub, 1)
	publish(t, l, liveFrame("msg_1", "ses_1", "a"))
	nextFrame(t, sub, "msg_1")
	publish(t, l, liveFrame("msg_1", "ses_1", "ab"))
	time.Sleep(ttl + 100*time.Millisecond)
	publish(t, l, liveFrame("msg_1", "ses_1", "abc"))
	if it := nextItem(t, sub); it.Live == nil || frameText(it.Live) != "abc" {
		t.Fatalf("got %+v, want the frame with the whole text", it)
	}
	add(t, l, ev(metadata, ""))
	nextSeq(t, sub, 2)
}

func TestDelete(t *testing.T) {
	t.Parallel()
	s, agent, ctx := newStore(t), ids.New("agt"), ctxT(t)
	l := s.Log(agent)
	batch := evs(3)
	add(t, l, batch...)
	publish(t, l, liveFrame("msg_1", "ses_1", "a"))
	sub := subscribe(t, l, 3, eventstore.Filter{})
	if it := nextItem(t, sub); it.Live == nil {
		t.Fatalf("got %+v, want the frame", it)
	}
	nothing := func(*eventstore.Tx) error { return nil }
	if err := l.Delete(ctx, nothing); err != nil {
		t.Fatal(err)
	}
	if err := l.Delete(ctx, nothing); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, eventstore.ErrDeleted) {
			t.Errorf("%s on a deleted log: %v, want ErrDeleted", name, err)
		}
	}
	check("Append", try(ctx, l, evs(1)...))
	check("a change without an event", l.Change(ctx, func(*eventstore.Tx) error { return errors.New("not asked") }))
	_, _, err := l.Read(ctx, eventstore.ReadOptions{Limit: 10})
	check("Read", err)
	_, _, err = l.Follow(0, eventstore.Filter{}).Look(ctx)
	check("Look", err)
	_, err = l.Head(ctx)
	check("Head", err)
	check("Publish", l.Publish(ctx, 0, liveFrame("msg_1", "ses_1", "b")))
	_, err = sub.Next()
	check("an open subscription's Next", err)
	_, err = sub.Next()
	check("an ended subscription's next Next", err)
	check("Append through a new handle", try(ctx, s.Log(agent), evs(1)...))

	moved := &corev1.Event{Id: batch[0].Id, Data: batch[0].Data}
	if err := try(ctx, s.Log(ids.New("agt")), moved); err != nil {
		t.Fatalf("reuse of a deleted log's event id: %v", err)
	}

	never := s.Log(ids.New("agt"))
	if err := never.Delete(ctx, nothing); err != nil {
		t.Fatalf("delete of a log that never had an event: %v", err)
	}
	_, err = never.Head(ctx)
	check("Head of a log deleted before its first append", err)
}

func TestInvalidEvent(t *testing.T) {
	t.Parallel()
	l, ctx := newLog(t), ctxT(t)
	for name, edit := range map[string]func(*corev1.Event){
		"another agent":           func(e *corev1.Event) { e.AgentId = "agt_other" },
		"an id of another kind":   func(e *corev1.Event) { e.Id = "msg_1" },
		"an id without a ULID":    func(e *corev1.Event) { e.Id = "evt_" },
		"the type of other data":  func(e *corev1.Event) { e.Type = message },
		"no data":                 func(e *corev1.Event) { e.Data = nil },
		"data without its kind":   func(e *corev1.Event) { e.Data = &corev1.EventData{} },
		"NUL in an id":            func(e *corev1.Event) { e.SessionId = ptr("ses_\x00") },
		"a time of another form":  func(e *corev1.Event) { e.OccurredAt = "2026-12-01 08:30" },
		"a time without its zone": func(e *corev1.Event) { e.OccurredAt = "2026-12-01T08:30:00.000" },
		"keys that become the same": func(e *corev1.Event) {
			e.Data = &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{
				Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"a\x00": structpb.NewNullValue(), "a\uFFFD": structpb.NewNullValue()}}}}}
		},
	} {
		batch := evs(3)
		edit(batch[2])
		err := try(ctx, l, batch...)
		var ie *eventstore.InvalidEventError
		if !errors.Is(err, eventstore.ErrInvalidEvent) || !errors.As(err, &ie) || ie.Index != 2 || ie.ID != batch[2].Id {
			t.Errorf("%s: %v, want ErrInvalidEvent for event 2", name, err)
		}
	}
	if h, err := l.Head(ctx); err != nil || h.Offset != 0 {
		t.Fatalf("head after refused appends = %+v, %v", h, err)
	}
	if got := add(t, l, ev(metadata, "")); !slices.Equal(got, []int64{1}) {
		t.Fatalf("append after refused ones = %v", got)
	}
	refused, next := evs(3), evs(2)
	refused[2].Data = nil
	if err := l.Change(ctx, func(tx *eventstore.Tx) error {
		if err := tx.Append(ctx, refused...); !errors.Is(err, eventstore.ErrInvalidEvent) || tx.Head != 1 || len(tx.Events) != 0 {
			t.Errorf("a refused append: %v, at offset %d with %d events", err, tx.Head, len(tx.Events))
		}
		return tx.Append(ctx, next...)
	}); err != nil {
		t.Fatal(err)
	}
	if got := seqs(readAll(t, l, eventstore.Filter{})); !slices.Equal(got, []int64{1, 2, 3}) {
		t.Fatalf("the log after an append that was refused in the same transaction = %v", got)
	}
}

// TestNUL: Postgres jsonb refuses NUL characters, so a tool output that holds them would block the agent's log. The store writes U+FFFD in their place and keeps the literal text.
func TestNUL(t *testing.T) {
	t.Parallel()
	l := newLog(t)
	result := func() *corev1.EventData {
		return &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: &corev1.Message{
			Id: "call_1/result", Kind: "assistant.tool_result", ReplyTo: &corev1.MessageRef{MessageId: "call_1"},
			Metadata: &structpb.Struct{Fields: map[string]*structpb.Value{"k\x00": structpb.NewStringValue("\x00\x00")}},
			Content:  &corev1.Message_ToolResult{ToolResult: &corev1.ToolResultContent{Tool: "shell", Output: structpb.NewStringValue("a\x00b \\u0000")}}}}}}
	}
	e := ev(message, "ses_1")
	e.Actor, e.Data = &corev1.Actor{Kind: "user", Id: ptr("usr_1"), Name: ptr("n\x00")}, result()
	add(t, l, e)
	publish(t, l, eventstore.LiveFrame{Key: "msg_1", Event: &corev1.Event{OccurredAt: e.OccurredAt, SessionId: ptr("ses_1"), Data: result()}})
	sub := subscribe(t, l, 0, eventstore.Filter{})
	for name, got := range map[string]*corev1.Event{"given to the hooks": e, "stored": nextItem(t, sub).Event, "shown": nextItem(t, sub).Live.Event} {
		m := got.GetData().GetMessageCreated().GetMessage()
		if out := m.GetToolResult().GetOutput().GetStringValue(); out != "a\uFFFDb \\u0000" {
			t.Errorf("%s: output = %q, want U+FFFD for NUL and the literal text kept", name, out)
		}
		if v := m.GetMetadata().GetFields()["k\uFFFD"].GetStringValue(); v != "\uFFFD\uFFFD" {
			t.Errorf("%s: metadata = %v", name, m.GetMetadata())
		}
	}
	if name := e.GetActor().GetName(); name != "n\uFFFD" {
		t.Errorf("the actor's name = %q", name)
	}
	if err := l.Change(ctxT(t), func(tx *eventstore.Tx) error {
		if known, err := tx.Repeated(ctxT(t), e); err != nil || !known || e.Seq != 1 {
			return fmt.Errorf("sent again: %d, %v, %w", e.Seq, known, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPublishWaitsForDelete checks that a publish racing a Delete does not leave a live frame behind: it waits on the head's
// lock, which Delete holds, and then fails with ErrDeleted.
func TestPublishWaitsForDelete(t *testing.T) {
	t.Parallel()
	ctx, db, agent := ctxT(t), storetest.Open(t), ids.New("agt")
	l := db.Store(eventstore.Options{}).Log(agent)
	publish(t, l, liveFrame("k", "ses_1", ""))
	done := make(chan error, 1)
	if err := l.Delete(ctx, func(*eventstore.Tx) error {
		go func() { done <- l.Publish(ctx, 0, liveFrame("k2", "ses_1", "")) }()
		select {
		case err := <-done:
			t.Fatalf("publish did not wait for the head's lock: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, eventstore.ErrDeleted) {
		t.Fatalf("publish = %v, want ErrDeleted", err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM gw_live WHERE agent_id = $1`, agent).Scan(&n); err != nil || n != 0 {
		t.Fatalf("live frames of the deleted log = %d, %v; want 0", n, err)
	}
}

func TestLiveAfterLastPage(t *testing.T) {
	t.Parallel()
	l := storetest.Open(t).Store(eventstore.Options{PageSize: 2}).Log(ids.New("agt"))
	add(t, l, evs(5)...)
	publish(t, l, liveFrame("msg_1", "ses_1", ""))
	sub := subscribe(t, l, 0, eventstore.Filter{})
	for want := int64(1); want <= 5; want++ {
		if it := nextItem(t, sub); it.Event == nil || it.Event.Seq != want {
			t.Fatalf("item %d = %+v; want the stored event before any frame", want, it)
		}
	}
	if it := nextItem(t, sub); it.Live == nil || it.Live.Key != "msg_1" {
		t.Fatalf("after the replay %+v; want the frame", it)
	}
}

type headQueries struct {
	inserts int
	reads   int
}

func (q *headQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "INSERT INTO gw_agents") {
		q.inserts++
	}
	if strings.Contains(d.SQL, "FROM gw_agents") {
		q.reads++
	}
	return ctx
}

func (*headQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (q *headQueries) TraceBatchStart(ctx context.Context, conn *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	for _, item := range d.Batch.QueuedQueries {
		q.TraceQueryStart(ctx, conn, pgx.TraceQueryStartData{SQL: item.SQL})
	}
	return ctx
}

func (*headQueries) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (*headQueries) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func TestExistingLogHeadQueries(t *testing.T) {
	db, ctx, agent := storetest.Open(t), ctxT(t), ids.New("agt")
	cfg := db.Pool.Config()
	var queries headQueries
	cfg.ConnConfig.Tracer = &queries
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	log := eventstore.New(pool, pool, db.Changes, eventstore.Options{}).Log(agent)
	add(t, log, ev(metadata, ""))
	queries = headQueries{}
	add(t, log, ev(metadata, ""))
	if queries.reads != 1 {
		t.Errorf("append read the log head %d times", queries.reads)
	}
	if queries.inserts != 0 {
		t.Error("append tried to create an existing log head")
	}
	queries = headQueries{}
	if _, _, err := log.Read(ctx, eventstore.ReadOptions{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if queries.reads != 1 {
		t.Errorf("Read looked up the log head %d times", queries.reads)
	}
	sub := subscribe(t, log, 0, eventstore.Filter{})
	queries = headQueries{}
	nextItem(t, sub)
	if queries.reads != 1 {
		t.Errorf("Next looked up the log head %d times", queries.reads)
	}
}

func TestWritesWhileEveryReadConnectionIsHeld(t *testing.T) {
	db := storetest.Open(t)
	cfg, err := pgxpool.ParseConfig(db.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 2
	reads, err := pgxpool.NewWithConfig(ctxT(t), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reads.Close)
	for range cfg.MaxConns {
		c, err := reads.Acquire(ctxT(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Release)
	}
	l := eventstore.New(reads, db.Pool, db.Changes, eventstore.Options{}).Log(ids.New("agt"))
	ctx := ctxT(t)
	if err := try(ctx, l, ev(metadata, "")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := l.Publish(ctx, 0, liveFrame("k", "ses_1", "")); err != nil {
		t.Fatalf("publish: %v", err)
	}
}
