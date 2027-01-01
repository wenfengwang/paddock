// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func every(cron string) *linkv1.EntrySchedule {
	return &linkv1.EntrySchedule{Cron: cron, Timezone: "UTC"}
}

func once(at string) *linkv1.EntrySchedule { return &linkv1.EntrySchedule{At: at} }

func (e *env) tick() {
	e.t.Helper()
	if err := e.svc.Tick(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// at moves the clock to a time of the day the tests begin on.
func (e *env) at(hour, minute int) {
	e.clock.mu.Lock()
	e.clock.t = time.Date(2026, 12, 3, hour, minute, 0, 0, time.UTC)
	e.clock.mu.Unlock()
}

// asksForSandbox waits until the lifecycle was asked for the sandbox an event needs.
func (e *env) asksForSandbox() {
	e.t.Helper()
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		e.life.mu.Lock()
		asked := e.life.asked
		e.life.mu.Unlock()
		if asked > 0 {
			return
		}
	}
	e.t.Fatal("nobody asked for the sandbox")
}

func finishedEntries(t *testing.T, evs []*corev1.Event) (names []string) {
	for _, ev := range ofType(evs, "agent.inbox.closed") {
		if d := ev.GetData().GetAgentInboxClosed(); d.GetReason() == "finished" {
			names = append(names, d.GetName())
		}
	}
	return names
}

func TestAScheduleRunsWhenItsTimeHasCome(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("status", "d1", every("*/10 * * * *")), webhook("github", "d1")))
	head := e.head()
	e.at(10, 9)
	e.tick()
	if evs := e.since(head); len(evs) != 0 {
		t.Fatalf("before its time a schedule wrote %v", types(evs))
	}
	e.at(10, 10)
	e.tick()
	e.tick()
	evs := e.since(head)
	if got := types(evs); !slices.Equal(got, []string{"agent.inbox.received"}) {
		t.Fatalf("a run that is due wrote %v", got)
	}
	if d := evs[0].GetData().GetAgentInboxReceived(); d.GetName() != "status" || d.GetNumber() != 1 || d.GetKind() != "tick" || d.GetBytes() != 0 || evs[0].GetActor().GetKind() != "system" {
		t.Errorf("received = %v", d)
	}
	e.asksForSandbox()
	if en := e.entries()["status"]; en.Queued != 1 || !en.NextRunAt.Equal(time.Date(2026, 12, 3, 10, 20, 0, 0, time.UTC)) {
		t.Errorf("status = %+v", en)
	}
	d := e.connect()
	ev := d.run()
	if refString(ev.GetRef()) != "status/1/1" || ev.GetTick().GetScheduledAt() != "2026-12-03T10:10:00.000Z" || ev.GetReceivedAt() != "2026-12-03T10:10:00.000Z" || ev.GetQuestion() {
		t.Fatalf("the daemon got %v", ev)
	}
	d.finish(ev, sends("ops", "Look into it", ""))
	if got := e.messages(head); !slices.Equal(got, []string{"ops: Look into it"}) || e.states("status") != "1 done" {
		t.Errorf("the run sent %q and is %q", got, e.states("status"))
	}
	e.at(10, 20)
	e.tick()
	if ev := d.run(); refString(ev.GetRef()) != "status/2/1" || ev.GetTick().GetScheduledAt() != "2026-12-03T10:20:00.000Z" {
		t.Errorf("ten minutes later came %v", ev)
	}
}

func TestOfTheRunsThatWereMissedOnlyTheLatestRuns(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("status", "d1", every("*/10 * * * *")), scheduled("nightly", "d1", every("0 3 * * *"))))
	e.at(13, 25)
	e.tick()
	if got := e.states("status") + "; " + e.states("nightly"); got != "1 queued; " {
		t.Fatalf("after an outage the events are %q", got)
	}
	if ev := e.connect().run(); ev.GetTick().GetScheduledAt() != "2026-12-03T13:20:00.000Z" || ev.GetReceivedAt() != "2026-12-03T13:25:00.000Z" {
		t.Errorf("the run is %v", ev)
	}
	if next := e.entries()["status"].NextRunAt; !next.Equal(time.Date(2026, 12, 3, 13, 30, 0, 0, time.UTC)) {
		t.Errorf("the next run is at %s", next)
	}
}

func TestAtMostOneRunOfAScheduleWaits(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("status", "d1", every("*/10 * * * *"))))
	d := e.connect()
	e.at(10, 10)
	e.tick()
	first := d.run()
	e.at(10, 20)
	e.tick()
	head := e.head()
	e.at(10, 30)
	e.tick()
	evs := e.since(head)
	if got := types(evs); !slices.Equal(got, []string{"agent.inbox.dropped", "agent.inbox.received"}) {
		t.Fatalf("a run that is due while another waits wrote %v", got)
	}
	if got := evs[0].GetData().GetAgentInboxDropped(); got.GetName() != "status" || got.GetCount() != 1 || got.GetReason() != "superseded" {
		t.Errorf("dropped = %v", got)
	}
	if got := e.states("status"); got != "1 running, 2 dropped, 3 queued" {
		t.Fatalf("the events are %q", got)
	}
	d.finish(first, fails("fetch failed"))
	third := d.run()
	if refString(third.GetRef()) != "status/3/1" || third.GetTick().GetScheduledAt() != "2026-12-03T10:30:00.000Z" {
		t.Fatalf("after the first run came %v", third)
	}
	d.finish(third, fails("fetch failed"))

	head = e.head()
	if p := e.commit(e.change(scheduled("status", "d2", every("*/10 * * * *")))); !slices.Equal(reruns(p), []string{"status/3/2"}) {
		t.Errorf("a fix runs %v again, want only the latest", reruns(p))
	}
	if got := e.states("status"); got != "1 dropped, 2 dropped, 3 queued" && got != "1 dropped, 2 dropped, 3 running" {
		t.Errorf("after the fix the events are %q", got)
	}
	if dropped := ofType(e.since(head), "agent.inbox.dropped"); len(dropped) != 1 || dropped[0].GetData().GetAgentInboxDropped().GetReason() != "superseded" {
		t.Errorf("the fix dropped %v", dropped)
	}
	if ev := d.run(); refString(ev.GetRef()) != "status/3/2" || ev.GetTick().GetScheduledAt() != "2026-12-03T10:30:00.000Z" {
		t.Errorf("after the fix came %v", ev)
	}
}

func TestAFailedRunOfAScheduleStaysSoWhileTheNextOneWaits(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("status", "d1", every("*/10 * * * *"))))
	d := e.connect()
	e.at(10, 10)
	e.tick()
	d.finish(d.run(), fails("fetch failed"))
	d.close()
	e.at(10, 20)
	e.tick()
	again, err := e.svc.RerunEvents(e.ctx, e.agent, "status", 0)
	if got := e.states("status"); err != nil || len(again) != 0 || got != "1 failed, 2 queued" {
		t.Errorf("asked to run them again, %v and %v; the events are %q", again, err, got)
	}
}

func TestARunThatFailedOnAReplacedVersionYieldsToTheNextOne(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("status", "d1", every("*/10 * * * *"))))
	d := e.connect()
	e.at(10, 10)
	e.tick()
	first := d.run()
	e.commit(e.change(scheduled("status", "d2", every("*/10 * * * *"))))
	e.at(10, 20)
	e.tick()
	head := e.head()
	d.finish(first, fails("fetch failed"))
	evs := e.since(head)
	if got := types(evs); !slices.Equal(got, []string{"agent.inbox.failed", "agent.inbox.dropped"}) || evs[1].GetData().GetAgentInboxDropped().GetReason() != "superseded" {
		t.Fatalf("the failure wrote %v", got)
	}
	d.runs("status/2/1")
	if got := e.states("status"); got != "1 dropped, 2 running" {
		t.Errorf("the events are %q", got)
	}
}

func TestAOneTimeScheduleClosesWhenItHasRun(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("remind", "d1", once("2026-12-03T10:30:00Z"))))
	d := e.connect()
	e.at(10, 45)
	e.tick()
	e.tick()
	ev := d.run()
	if refString(ev.GetRef()) != "remind/1/1" || ev.GetTick().GetScheduledAt() != "2026-12-03T10:30:00.000Z" {
		t.Fatalf("the daemon got %v", ev)
	}
	if en := e.entries()["remind"]; en.Status != "open" || en.NextRunAt != nil {
		t.Errorf("while it runs remind = %+v", en)
	}
	if p := e.commit(e.change(scheduled("remind", "d2", once("2026-12-03T10:30:00Z")))); !slices.Equal(p.Lines, []string{"inbox remind: its one run, due 2026-12-03 10:30 +00:00, has not ended yet"}) {
		t.Errorf("a commit while it runs says %q", p.Lines)
	}
	head := e.head()
	d.finish(ev, sends("me", "Call back", ""))
	evs := e.since(head)
	if got := types(evs); !slices.Equal(got, []string{"agent.inbox.handled", "agent.inbox.closed", "session.lifecycle.created", "message.queued"}) || !slices.Equal(finishedEntries(t, evs), []string{"remind"}) {
		t.Fatalf("the run wrote %v", got)
	}
	if en := e.entries()["remind"]; en.Status != "closed" || en.NextRunAt != nil || en.Commit != e.live {
		t.Errorf("after its run remind = %+v", en)
	}
	e.at(23, 0)
	e.tick()
	d.idle()
	if p := e.commit(e.change(scheduled("remind", "d3", once("2026-12-03T10:30:00Z")))); !slices.Equal(p.Lines, []string{"inbox remind: closed. Its one run was due 2026-12-03 10:30 +00:00; a new time opens it again"}) {
		t.Errorf("a commit that leaves its time says %q", p.Lines)
	}

	head = e.head()
	if p := e.commit(e.change(scheduled("remind", "d4", once("2026-12-03T23:30:00Z")))); !slices.Equal(p.Lines, []string{"inbox remind: next run 2026-12-03 23:30 +00:00"}) {
		t.Errorf("a commit with a new time says %q", p.Lines)
	}
	if opened := ofType(e.since(head), "agent.inbox.opened"); len(opened) != 1 || opened[0].GetData().GetAgentInboxOpened().GetNextRunAt() != "2026-12-03T23:30:00.000Z" {
		t.Errorf("opened = %v", opened)
	}
	e.at(23, 30)
	e.tick()
	d.finish(d.runs("remind/2/1")[0])
	if en := e.entries()["remind"]; en.Status != "closed" {
		t.Errorf("after its second time remind = %+v", en)
	}
}

func TestAOneTimeScheduleThatFailedRunsAgainOnceItIsFixed(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("remind", "d1", once("2026-12-03T10:30:00Z"))))
	d := e.connect()
	e.at(10, 30)
	e.tick()
	head := e.head()
	d.finish(d.run(), fails("TypeError: x"))
	if got := types(e.since(head)); !slices.Equal(got, []string{"agent.inbox.failed", "agent.inbox.closed"}) {
		t.Fatalf("the failure wrote %v", got)
	}
	if en := e.entries()["remind"]; en.Status != "closed" || en.Failed != 1 {
		t.Errorf("after the failure remind = %+v", en)
	}
	e.at(12, 0)
	p := e.commit(e.change(scheduled("remind", "d2", once("2026-12-03T10:30:00Z"))))
	if !slices.Equal(reruns(p), []string{"remind/1/2"}) {
		t.Fatalf("the fix runs %v again", reruns(p))
	}
	ev := d.run()
	if refString(ev.GetRef()) != "remind/1/2" || ev.GetTick().GetScheduledAt() != "2026-12-03T10:30:00.000Z" {
		t.Fatalf("after the fix came %v", ev)
	}
	head = e.head()
	d.finish(ev)
	if got := types(e.since(head)); !slices.Equal(got, []string{"agent.inbox.handled"}) || e.states("remind") != "1 done" {
		t.Errorf("the second run wrote %v and left %q", got, e.states("remind"))
	}
}

func TestAOneTimeScheduleStaysOpenWhileARunIsToCome(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("fixed", "d1", once("2026-12-03T10:30:00Z")), scheduled("moved", "d1", once("2026-12-03T10:30:00Z"))))
	d := e.connect()
	e.at(10, 30)
	e.tick()
	evs := d.runs("fixed/1/1", "moved/1/1")
	slices.SortFunc(evs, func(a, b *linkv1.InboxEvent) int { return len(a.GetRef().GetName()) - len(b.GetRef().GetName()) })
	if evs[0].GetRef().GetName() != "fixed" {
		evs[0], evs[1] = evs[1], evs[0]
	}
	e.commit(e.change(scheduled("fixed", "d2", once("2026-12-03T10:30:00Z")), scheduled("moved", "d2", once("2026-12-03T11:00:00Z"))))

	d.finish(evs[0], fails("TypeError: x"))
	if en := e.entries()["fixed"]; en.Status != "open" {
		t.Errorf("while its run starts over fixed = %+v", en)
	}
	again := d.run()
	d.finish(evs[1])
	if en := e.entries()["moved"]; en.Status != "open" || en.NextRunAt == nil {
		t.Errorf("with a new time to come moved = %+v", en)
	}
	d.finish(again)
	if en := e.entries()["fixed"]; en.Status != "closed" {
		t.Errorf("after its last run fixed = %+v", en)
	}
	e.at(11, 0)
	e.tick()
	d.finish(d.runs("moved/2/1")[0])
	if got := finishedEntries(t, e.events()); !slices.Equal(got, []string{"fixed", "moved"}) {
		t.Errorf("finished = %v", got)
	}
}

func TestInstancesTogetherStoreADueRunOnce(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("a", "d1", every("* * * * *")), scheduled("b", "d1", every("* * * * *"))))
	services := []*inbox.Service{e.svc, inbox.New(e.opts), inbox.New(e.opts)}
	for minute := 1; minute <= 5; minute++ {
		e.at(10, minute)
		var all sync.WaitGroup
		for _, svc := range services {
			all.Go(func() {
				if err := svc.Tick(e.ctx); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
	}
	if got := len(ofType(e.events(), "agent.inbox.received")); got != 10 {
		t.Errorf("two schedules had %d runs in five minutes", got)
	}
	if got := e.states("a"); got != "1 dropped, 2 dropped, 3 dropped, 4 dropped, 5 queued" {
		t.Errorf("a has %q", got)
	}
}

func TestADeletedAgentHasNoRuns(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("status", "d1", every("* * * * *"))))
	if _, err := e.ctl.DeleteAgent(e.ctx, e.agent, evt(), user); err != nil {
		t.Fatal(err)
	}
	head := e.head()
	e.at(10, 5)
	e.tick()
	if evs := e.since(head); len(evs) != 0 {
		t.Errorf("the schedule of a deleted agent wrote %v", types(evs))
	}
}

func TestSchedulesAndNoticesKeepTheirOwnTime(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(scheduled("status", "d1", every("* * * * *"))))
	ctx, stop := context.WithCancel(e.ctx)
	over := make(chan struct{})
	go func() {
		defer close(over)
		e.svc.Run(ctx)
	}()
	d := e.connect()
	e.at(10, 1)
	d.finish(d.run(), fails("fetch failed"))
	for deadline := time.Now().Add(wait); len(e.notices(0)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nobody told the agent of the failure")
		}
	}
	stop()
	select {
	case <-over:
	case <-time.After(wait):
		t.Fatal("the loops did not end")
	}
}
