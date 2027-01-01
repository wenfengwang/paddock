// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view/viewtest"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestViewEquivalence(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(uint64(seed), 1))
			h := newHarness(t)
			session := "ses_" + h.agent
			events := viewtest.Stored(viewtest.Log(seed, 20+r.IntN(381)), h.agent, session)
			for len(events) > 0 {
				n := min(1+r.IntN(7), len(events))
				h.append(events[:n]...)
				events = events[n:]
			}
			h.bothPaths(session)
		})
	}
}

func (h *harness) agentEvent(typ, reason string) *corev1.Event {
	data := map[string]string{
		"agent.sandbox.rebooted":    `{"reason":"` + reason + `"}`,
		"agent.sandbox.failed":      `{"reason":"` + reason + `"}`,
		"agent.sandbox.rolled_back": `{"snapshotAt":"2026-12-03T09:00:00.000Z"}`,
	}
	return h.ev(typ, storetest.Data(typ, cmp.Or(data[typ], "{}")))
}

// agentRun is what the agent goes through while its sessions are idle.
func (h *harness) agentRun(r *rand.Rand, n int) []*corev1.Event {
	types := append(view.AgentLevelTypes(), "agent.sandbox.slept", "agent.sandbox.woke")
	var out []*corev1.Event
	for range n {
		out = append(out, h.agentEvent(types[r.IntN(len(types))], []string{"daemon_hung", "cold_boot"}[r.IntN(2)]))
	}
	return out
}

func TestIdleSessionsTakeWhatChangesThem(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(uint64(seed), 11))
			h := newHarness(t)
			withSession, session := session("ses_"+h.agent), "ses_"+h.agent
			events := viewtest.Stored(viewtest.Log(seed+20000, 20+r.IntN(100)), h.agent, session)
			for len(events) > 0 {
				if events[0].SessionId != nil && r.IntN(4) == 0 {
					h.append(h.agentRun(r, 1+r.IntN(30))...)
				}
				n := min(1+r.IntN(7), len(events))
				h.appendSome(events[:n])
				events = events[n:]
			}
			h.append(h.agentRun(r, 1+r.IntN(60))...)
			h.bothPaths(session)
			h.append(h.agentEvent("agent.sandbox.failed", "daemon_hung"), h.agentEvent("agent.sandbox.failed", "wake_failed"))
			h.appendSome([]*corev1.Event{h.ev("session.metadata.updated", &corev1.EventData{Data: &corev1.EventData_SessionMetadataUpdated{
				SessionMetadataUpdated: &corev1.SessionMetadataUpdatedData{}}}, withSession)})
		})
	}
}

func (h *harness) bothPaths(session string) {
	h.t.Helper()
	mem := view.New(session)
	for _, e := range h.stored() {
		mem.Apply(e)
	}
	h.equivalent(session, h.dbFold(session), mem)
	h.refold()
	h.equivalent(session, h.dbFold(session), mem)
}

func TestReusedIDsAreRefusedOrMatchTheOracle(t *testing.T) {
	h := newHarness(t)
	session := "ses_" + h.agent
	events := viewtest.Stored(viewtest.Log(3, 200), h.agent, session)
	h.append(events...)
	var started, message *corev1.Event
	for _, e := range events {
		switch {
		case started == nil && e.Type == "session.turn.started":
			started = e
		case message == nil && e.Type == "message.created" && e.TurnId != nil:
			message = e
		}
	}
	if started == nil || message == nil {
		t.Fatal("the log has no turn or no message")
	}
	again, loose := proto.CloneOf(started), proto.CloneOf(message)
	again.Id, loose.Id, loose.TurnId = "evt_again", "evt_loose", nil
	for _, e := range []*corev1.Event{again, loose} {
		if err := h.tryAppend(e); err != nil && !errors.Is(err, projection.ErrRefused) {
			t.Fatalf("%s: %v", e.Id, err)
		}
		h.bothPaths(session)
	}
}

func (h *harness) stored() []*corev1.Event {
	var out []*corev1.Event
	for after := int64(0); ; {
		page, more, err := h.log.Read(h.ctx, eventstore.ReadOptions{After: after, Limit: 500})
		if err != nil {
			h.t.Fatal(err)
		}
		for _, e := range page {
			out = append(out, e)
			after = e.Seq
		}
		if !more {
			return out
		}
	}
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	if m, ok := v.(proto.Message); ok {
		b, err := corejson.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func same(t *testing.T, what string, db, mem any) {
	t.Helper()
	if a, ok := db.(proto.Message); ok {
		if b, ok := mem.(proto.Message); ok && proto.Equal(a, b) {
			return
		}
	}
	if a, b := asJSON(t, db), asJSON(t, mem); a != b {
		t.Errorf("%s differs:\ndb  %s\nmem %s", what, a, b)
	}
}

func pageJSON(t *testing.T, p view.Page) string {
	return asJSON(t, []any{protoList(t, p.Turns), protoList(t, p.Items), protoList(t, p.Markers), protoList(t, p.Threads), protoList(t, p.Tasks), p.Earlier})
}

func equalProtos[T proto.Message](a, b []T) bool {
	return slices.EqualFunc(a, b, func(x, y T) bool { return proto.Equal(x, y) })
}

func sameSnapshot(t *testing.T, a, b *publicv1.SessionSnapshot) bool {
	if !equalProtos(a.Turns, b.Turns) || !equalProtos(a.Threads, b.Threads) {
		return false
	}
	at, bt, ath, bth, ac, bc := a.Turns, b.Turns, a.Threads, b.Threads, a.Config, b.Config
	a.Turns, b.Turns, a.Threads, b.Threads = nil, nil, nil, nil
	defer func() { a.Turns, b.Turns, a.Threads, b.Threads, a.Config, b.Config = at, bt, ath, bth, ac, bc }()
	if proto.Size(a.Config) == 0 && proto.Size(b.Config) == 0 {
		a.Config, b.Config = nil, nil
	}
	return proto.Equal(a, b) || asJSON(t, a) == asJSON(t, b)
}

func equalPages(a, b view.Page) bool {
	return a.Earlier == b.Earlier && equalProtos(a.Turns, b.Turns) && equalProtos(a.Items, b.Items) && equalProtos(a.Markers, b.Markers) &&
		equalProtos(a.Threads, b.Threads) && equalProtos(a.Tasks, b.Tasks)
}

// paged gathers the session's threads and tasks the way a client does: the
// main thread, then the threads and tasks of every page of the main thread.
func paged(f *view.Fold) ([]*publicv1.Thread, []*publicv1.Task) {
	var threads []*publicv1.Thread
	if main, ok := f.Thread("main"); ok {
		threads = append(threads, main)
	}
	var tasks []*publicv1.Task
	for upTo := int64(0); ; {
		p, _ := f.History("main", upTo, 50)
		threads = append(threads, p.Threads...)
		tasks = append(tasks, p.Tasks...)
		if p.Earlier == 0 {
			return threads, tasks
		}
		upTo = p.Earlier
	}
}

func protoKeys[T proto.Message](t *testing.T, ms []T) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = string(b)
	}
	return out
}

func protoList[T proto.Message](t *testing.T, ms []T) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = asJSON(t, m)
	}
	return out
}

func (h *harness) equivalent(session string, db, mem *view.Fold) {
	h.t.Helper()
	h.compare(db, mem, []int{1, 3, 20, 50}, []int{1, 2, 7, 50})
	threads, tasks := paged(db)
	for kind, ids := range map[view.ChangeKind][]string{view.ChangeThread: idsOf(threads), view.ChangeTask: idsOf(tasks)} {
		rows, err := h.db.Pool.Query(h.ctx, `SELECT id FROM gw_view_objects WHERE session_id = $1 AND kind = $2`, session, kind)
		if err != nil {
			h.t.Fatal(err)
		}
		want, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			h.t.Fatal(err)
		}
		slices.Sort(want)
		if got := slices.Sorted(slices.Values(ids)); !slices.Equal(got, want) {
			h.t.Errorf("%s: the pages hold %v, the rows %v: each must be on exactly one page", kind, got, want)
		}
	}
}

func idsOf[T interface{ GetId() string }](list []T) []string {
	out := make([]string, len(list))
	for i, x := range list {
		out[i] = x.GetId()
	}
	return out
}

func (h *harness) compare(db, mem *view.Fold, snapshots, limits []int) {
	t := h.t
	t.Helper()
	for _, k := range snapshots {
		a, ea := db.Snapshot(k)
		b, eb := mem.Snapshot(k)
		a.Cursor, b.Cursor = nil, nil
		if ea != eb || !sameSnapshot(t, a, b) {
			same(t, fmt.Sprintf("Snapshot(%d)", k), []any{asJSON(t, a), ea}, []any{asJSON(t, b), eb})
		}
	}
	same(t, "Summary", db.Summary(), mem.Summary())
	threads, tasks := paged(mem)
	var turns []string
	for _, th := range threads {
		got, _ := db.Thread(th.Id)
		same(t, "Thread "+th.Id, got, th)
		var union []string
		for _, limit := range limits {
			var indexes []int64
			var loose []string
			for upTo := int64(0); ; {
				a, _ := db.History(th.Id, upTo, limit)
				b, _ := mem.History(th.Id, upTo, limit)
				if !equalPages(a, b) {
					same(t, fmt.Sprintf("History(%s, %d, %d)", th.Id, upTo, limit), pageJSON(t, a), pageJSON(t, b))
				}
				for i := len(b.Turns) - 1; i >= 0; i-- {
					indexes = append(indexes, b.Turns[i].Index)
					if limit == 50 {
						turns = append(turns, b.Turns[i].Id)
					}
				}
				loose = append(loose, protoKeys(t, b.Items)...)
				loose = append(loose, protoKeys(t, b.Markers)...)
				for _, x := range b.Threads {
					loose = append(loose, "thread "+x.Id)
				}
				for _, x := range b.Tasks {
					loose = append(loose, "task "+x.Id)
				}
				if b.Earlier == 0 {
					break
				}
				upTo = b.Earlier
			}
			for i, idx := range indexes {
				if want := int64(len(indexes) - i); idx != want {
					t.Errorf("thread %s limit %d: turn indexes %v, want each of %d..1 once", th.Id, limit, indexes, len(indexes))
					break
				}
			}
			slices.Sort(loose)
			if len(slices.Compact(slices.Clone(loose))) != len(loose) {
				t.Errorf("thread %s limit %d: a loose item or marker is on two pages", th.Id, limit)
			}
			if union == nil {
				union = loose
			} else if !slices.Equal(union, loose) {
				t.Errorf("thread %s: the loose items and markers of limit %d differ from limit 1", th.Id, limit)
			}
		}
	}
	for _, id := range turns {
		a, _ := db.Turn(id)
		b, _ := mem.Turn(id)
		same(t, "Turn "+id, a, b)
	}
	for _, tk := range tasks {
		got, _ := db.Task(tk.Id)
		same(t, "Task "+tk.Id, got, tk)
	}
}
