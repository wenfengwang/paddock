// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// forkInPages is a source whose log a fork copies in several pages, with a gateway that is cut.
type forkInPages struct {
	*forkSource
	cut      *lifecycle.Service
	at       *storetest.Cut
	stopID   string
	sessions int
	// whole are the events of a copy that nothing cut.
	whole []string
}

func newForkInPages(t *testing.T) *forkInPages {
	f := &forkInPages{forkSource: newForkSource(t)}
	main := projection.MainThread
	s1, s2 := f.session(map[string]any{}, ptr("k1")), f.session(map[string]any{}, nil)
	q1, m1 := f.queued(s1)
	f.append(q1)
	f.startTurn(s1, "trn_1", m1)
	ask := f.event("session.question.asked", &s1, &main, ptr("trn_1"), storetest.Data("session.question.asked", `{"questions":[{"id":"q","prompt":"which?","freeText":true}]}`))
	answer := f.event("session.question.answered", &s1, &main, ptr("trn_1"), storetest.Data("session.question.answered", `{"questionId":"`+ask.Id+`","by":"user"}`))
	answer.Cause = &ask.Id
	q2, _ := f.queued(s2)
	f.append(ask, answer, q2)
	f.commit(s1)
	f.stopID, f.sessions = f.stop(), 2
	pool, at := f.db.CutPool(t)
	f.at = at
	f.cut = lifecycle.New(lifecycle.Options{Pool: pool, Forked: func(context.Context, string, string) error { return nil },
		Store: eventstore.New(pool, pool, f.db.Changes, eventstore.Options{PageSize: 3, Hooks: []eventstore.Hook{projection.Apply}})})
	f.begin()
	if _, err := f.copyLog(f.stopID); err != nil {
		t.Fatal(err)
	}
	f.whole = types(f.read(f.target))
	f.endFork(f.op, f.agent, f.target)
	return f
}

// everyCut runs do with a new fork again and again, and each time cuts it before one statement more, until it gets through.
func (f *forkInPages) everyCut(prepare func(), do func() error, then func(n int)) {
	f.t.Helper()
	for n, through := 0, false; !through; n++ {
		f.target, f.op = ids.New("agt"), "op_"+ids.New("evt")
		f.begin()
		prepare()
		f.at.After(n)
		err := do()
		if through = !f.at.Off(); through && err != nil {
			f.t.Fatal(err)
		}
		then(n)
		f.endFork(f.op, f.agent, f.target)
	}
}

// half leaves a copy that was cut behind its second page.
func (f *forkInPages) half() {
	f.t.Helper()
	f.at.After(15)
	_, err := f.cut.CopyLog(f.ctx, f.agent, f.target, f.op, f.stopID)
	if n := f.count(`SELECT count(*) FROM gw_events WHERE agent_id = $1`, f.target); !f.at.Off() || err == nil || n != 6 {
		f.t.Fatalf("the copy has %d events: %v", n, err)
	}
}

func (f *forkInPages) copied() {
	f.t.Helper()
	sessions, err := f.cut.CopyLog(f.ctx, f.agent, f.target, f.op, f.stopID)
	if err != nil || len(sessions) != f.sessions {
		f.t.Fatalf("the repeated copy: %v, %v", sessions, err)
	}
	if got := types(f.read(f.target)); !slices.Equal(got, f.whole) {
		f.t.Fatalf("the copy has %v, want %v", got, f.whole)
	}
	checkReplay(f.ctx, f.t, f.db.Pool, f.target)
}

func TestACopyThatIsCutGoesOn(t *testing.T) {
	f := newForkInPages(t)
	f.everyCut(func() {}, func() error {
		_, err := f.cut.CopyLog(f.ctx, f.agent, f.target, f.op, f.stopID)
		return err
	}, func(n int) {
		if got := types(f.read(f.target)); len(got) != 0 && !slices.Equal(got, f.whole) {
			t.Fatalf("a reader of the copy that was cut before statement %d sees %v", n, got)
		}
		f.copied()
	})
}

func TestTheUndoOfACopyThatIsCutGoesOn(t *testing.T) {
	f := newForkInPages(t)
	end := func() error { return f.cut.EndFork(f.ctx, f.target, f.op) }
	f.everyCut(f.half, end, func(n int) {
		if got := f.read(f.target); len(got) != 0 {
			t.Fatalf("a reader of the undone copy, cut before statement %d, sees %v", n, types(got))
		}
		if err := end(); err != nil {
			t.Fatal(err)
		}
		if left := f.rows(f.target); len(left) != 0 {
			t.Fatalf("the undo that was cut before statement %d left %v", n, left)
		}
	})
}

// The copy is given up in a statement of its own, before the event is appended.
func TestTheLossOfASandboxWhoseCopyWasCut(t *testing.T) {
	f := newForkInPages(t)
	var lost *svcv1.SandboxEvent
	end := func() error {
		_, err := f.cut.AppendSandboxEvent(f.ctx, f.target, lost)
		return err
	}
	f.everyCut(func() {
		f.half()
		lost = &svcv1.SandboxEvent{EventId: ids.New("evt"), Type: "agent.sandbox.lost", OccurredAt: corejson.FormatTime(f.forkSource.at),
			Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "the copy failed"}}}}
	}, end, func(n int) {
		if got := f.read(f.target); len(got) > 1 || len(got) == 1 && got[0].Id != lost.EventId {
			t.Fatalf("a reader of the lost copy, cut before statement %d, sees %v", n, types(got))
		}
		for range 2 {
			if err := end(); err != nil {
				t.Fatalf("again, after a cut before statement %d: %v", n, err)
			}
			if got := f.read(f.target); len(got) != 1 || got[0].Id != lost.EventId || got[0].Seq != 1 {
				t.Fatalf("after a cut before statement %d the log has %v", n, types(got))
			}
		}
		if _, err := f.cut.CopyLog(f.ctx, f.agent, f.target, f.op, f.stopID); !errors.Is(err, eventstore.ErrNotPending) {
			t.Fatalf("a copy after the loss: %v", err)
		}
	})
}

func TestCopiesAtOnceTakeTurns(t *testing.T) {
	f := newForkInPages(t)
	f.target, f.op = ids.New("agt"), "op_"+ids.New("evt")
	f.begin()
	type answer struct {
		sessions map[string]string
		err      error
	}
	answers := make(chan answer)
	for range 4 {
		go func() {
			sessions, err := f.cut.CopyLog(f.ctx, f.agent, f.target, f.op, f.stopID)
			answers <- answer{sessions, err}
		}()
	}
	first := <-answers
	for range 3 {
		if next := <-answers; next.err != nil || !reflect.DeepEqual(next, first) {
			t.Errorf("one copy answers %v, another %v", first, next)
		}
	}
	f.copied()
}
