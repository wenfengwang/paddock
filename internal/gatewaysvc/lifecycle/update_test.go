// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"slices"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func isUpdate(f *linkv1.GatewayFrame) bool { return f.GetUpdate() != nil }

// has makes the daemon say which release it has to move to, and waits until the gateway knows.
func (d *daemon) has(e *env, version string) {
	d.t.Helper()
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: &linkv1.Heartbeat{Release: version}}})
	waitFor(d.t, func() bool { return e.link.CanUpdate(e.agent) == (version != "") })
}

// ready is an agent that never sleeps, with a daemon that has a release to move to.
func (e *env) ready() (session string, d *daemon) {
	e.t.Helper()
	s := e.createSession()
	d, _ = e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.woke()
	if err := e.svc.SetInstanceIdleSleep(e.ctx, e.agent, 0); err != nil {
		e.t.Fatal(err)
	}
	d.has(e, "v2")
	return s, d
}

// ask sweeps once, has the daemon answer with work, and says whether it was asked and whether it was told to update.
func (e *env) ask(d *daemon, work *linkv1.Work) (asked, told bool) {
	e.t.Helper()
	swept := async(func() (bool, error) { return true, e.svc.SleepSweep(e.ctx) })
	for done := false; !done; {
		select {
		case f := <-d.frames:
			if r := f.GetRequest(); r != nil {
				asked = true
				d.work(r, work)
			} else {
				d.held = append(d.held, f)
			}
		case r := <-swept:
			if r.err != nil {
				e.t.Fatal(r.err)
			}
			done = true
		}
	}
	// What the sweep has sent is there when the answer to a later question is.
	after := async(func() (*linkv1.Work, error) { return e.link.Work(e.ctx, e.agent, time.Now().Add(wait)) })
	d.work(d.request(), &linkv1.Work{})
	await(e.t, after)
	held := len(d.held)
	d.held = slices.DeleteFunc(d.held, isUpdate)
	return asked, len(d.held) < held
}

func TestAnAgentThatNeverSleepsUpdates(t *testing.T) {
	e := newEnv(t)
	_, d := e.ready()
	e.clock.Advance(29 * time.Second)
	if asked, told := e.ask(d, nil); asked || told {
		t.Fatalf("29 seconds after the sandbox woke: asked %v, told to update %v", asked, told)
	}
	e.clock.Advance(time.Second)
	for range 2 {
		if asked, told := e.ask(d, &linkv1.Work{}); !asked || !told {
			t.Fatalf("a quiet agent whose daemon has a release: asked %v, told to update %v", asked, told)
		}
	}
	if e.paused() || len(e.runtime.Calls()) != 0 {
		t.Fatalf("paused %v, calls %v: want nothing but the word", e.paused(), e.runtime.Calls())
	}
	d.has(e, "")
	if asked, told := e.ask(d, nil); asked || told {
		t.Fatalf("with no release to move to: asked %v, told to update %v", asked, told)
	}
	d.has(e, "v2")
	d.cancel()
	d, _ = e.connect("inst-2", linkv1.Start_START_UPDATE)
	if asked, told := e.ask(d, nil); asked || told {
		t.Fatalf("on a new link, before the daemon said so again: asked %v, told to update %v", asked, told)
	}
}

func TestWhatKeepsAnUpdateAway(t *testing.T) {
	started := func(e *env, s string) *linkv1.Event {
		return e.daemonEvent(s, "main", "trn_1", "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
			SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: proto.String("user")}}})
	}
	ended := func(e *env, s string) *linkv1.Event {
		return e.daemonEvent(s, "main", "trn_1", "session.turn.ended", &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{
			SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}})
	}
	for name, begin := range map[string]func(e *env, d *daemon, s string) (work *linkv1.Work, end func()){
		"a turn": func(e *env, d *daemon, s string) (*linkv1.Work, func()) {
			d.append(started(e, s))
			d.acked()
			return nil, func() { d.append(ended(e, s)); d.acked() }
		},
		"a question": func(e *env, d *daemon, _ string) (*linkv1.Work, func()) {
			s, _ := e.waitingOnQuestion(d)
			return nil, func() { d.append(ended(e, s)); d.acked() }
		},
		"a message that is queued": func(e *env, d *daemon, s string) (*linkv1.Work, func()) {
			e.queue(s)
			return nil, func() { d.turn(e, s, ids.New("trn")) }
		},
		"an event of the inbox": func(e *env, d *daemon, _ string) (*linkv1.Work, func()) {
			e.receive()
			ev := d.inboxEvent()
			return nil, func() { e.finish(ev) }
		},
		"a wake that is not in the log yet": func(e *env, _ *daemon, _ string) (*linkv1.Work, func()) {
			if _, err := projection.StageWake(e.ctx, e.db.Pool, &corev1.Event{Id: ids.New("evt"), AgentId: e.agent}); err != nil {
				e.t.Fatal(err)
			}
			return nil, func() {
				if _, err := e.db.Pool.Exec(e.ctx, `UPDATE gw_agent_lifecycle SET staged_wake = NULL WHERE agent_id = $1`, e.agent); err != nil {
					e.t.Fatal(err)
				}
			}
		},
		"a sandbox that is about to sleep": func(e *env, _ *daemon, _ string) (*linkv1.Work, func()) {
			pause := func(is bool) {
				if _, err := e.db.Pool.Exec(e.ctx, `UPDATE gw_agent_lifecycle SET delivery_paused = $2 WHERE agent_id = $1`, e.agent, is); err != nil {
					e.t.Fatal(err)
				}
			}
			pause(true)
			return nil, func() { pause(false) }
		},
		"a hold": func(*env, *daemon, string) (*linkv1.Work, func()) { return &linkv1.Work{Hold: true}, func() {} },
		"a subagent": func(e *env, d *daemon, s string) (*linkv1.Work, func()) {
			e.subagent(d, s, "sub_1")
			return nil, func() {
				d.append(e.daemonEvent(s, "sub_1", "trn_sub_1", "session.turn.ended", storetest.Data("session.turn.ended", `{"outcome":"completed"}`)))
				d.acked()
			}
		},
		"a task": func(e *env, d *daemon, s string) (*linkv1.Work, func()) {
			e.task(d, s, "session.task.started", `{"taskId":"bash_1","kind":"shell"}`)
			return nil, func() { e.task(d, s, "session.task.ended", `{"taskId":"bash_1","outcome":"completed"}`) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.commit(1, inboxtest.Webhook("github", "d1"))
			s, d := e.ready()
			work, end := begin(e, d, s)
			calls := len(e.runtime.Calls())
			e.clock.Advance(time.Hour)
			if asked, told := e.ask(d, work); asked != (work != nil) || told {
				t.Fatalf("asked %v, told to update %v", asked, told)
			}
			end()
			e.clock.Advance(29 * time.Second)
			unnoticed := []string{"a hold", "an event of the inbox", "a sandbox that is about to sleep", "a wake that is not in the log yet"}
			if asked, _ := e.ask(d, &linkv1.Work{}); asked != slices.Contains(unnoticed, name) {
				t.Fatalf("asked %v 29 seconds after its end", asked)
			}
			e.clock.Advance(time.Second)
			if asked, told := e.ask(d, &linkv1.Work{}); !asked || !told {
				t.Fatalf("30 seconds after its end: asked %v, told to update %v", asked, told)
			}
			if got := e.runtime.Calls()[calls:]; len(got) != 0 {
				t.Fatalf("the runtime was asked for %v", got)
			}
		})
	}
}

// TestTheUpdateLetsTheHarnessReact: a background task's end is the trigger of a turn of the harness, which it reports a
// moment after the end.
func TestTheUpdateLetsTheHarnessReact(t *testing.T) {
	e := newEnv(t)
	s, d := e.ready()
	e.task(d, s, "session.task.started", `{"taskId":"sh1","kind":"shell"}`)
	e.clock.Advance(time.Hour)
	e.task(d, s, "session.task.ended", `{"taskId":"sh1","outcome":"completed"}`)
	e.clock.Advance(29 * time.Second)
	if asked, told := e.ask(d, nil); asked || told {
		t.Fatalf("29 seconds after the task ended: asked %v, told to update %v", asked, told)
	}
	e.clock.Advance(time.Second)
	if _, told := e.ask(d, &linkv1.Work{}); !told {
		t.Fatal("not told to update 30 seconds after the task ended")
	}
}

func TestAnAgentThatIsDueToSleepDoesNotUpdateFirst(t *testing.T) {
	e := newEnv(t)
	_, d := e.quietAgent(t)
	d.has(e, "v2")
	if asked, told := e.ask(d, &linkv1.Work{}); !asked || told || !e.paused() || !slices.Equal(e.runtime.Calls(), []string{"sleep"}) {
		t.Fatalf("asked %v, told to update %v, paused %v, calls %v; want it asleep", asked, told, e.paused(), e.runtime.Calls())
	}
}

// TestTheCheckForAnUpdateIsNoActivity: an agent that is busy when it could update sleeps no later for that.
func TestTheCheckForAnUpdateIsNoActivity(t *testing.T) {
	e := newEnv(t)
	e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.woke()
	d.has(e, "v2")
	e.clock.Advance(9 * time.Minute)
	if asked, told := e.ask(d, &linkv1.Work{Hold: true}); !asked || told {
		t.Fatalf("asked %v, told to update %v", asked, told)
	}
	e.clock.Advance(time.Minute)
	if e.ask(d, &linkv1.Work{}); !e.paused() {
		t.Fatal("did not sleep once quiet for the instance's idle sleep")
	}
}

func TestASandboxThatWokeForTheInboxUpdatesBeforeItSleeps(t *testing.T) {
	e := newEnv(t)
	e.commit(1, inboxtest.Webhook("github", "d1"))
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.wokeFor("inbox")
	d.has(e, "v2")
	e.receive()
	ev := d.inboxEvent()
	if asked, told := e.ask(d, nil); asked || told {
		t.Fatalf("while the function runs: asked %v, told to update %v", asked, told)
	}
	e.finish(ev)
	if asked, told := e.ask(d, &linkv1.Work{}); !asked || !told || e.paused() {
		t.Fatalf("after its last event: asked %v, told to update %v, paused %v", asked, told, e.paused())
	}
}

// TestWhatArrivesAtTheMomentOfAnUpdate: what is stored before the gateway decides keeps the daemon, which gets it. What is
// stored later comes after the word: the daemon that goes never sees it, and the next one gets it once.
func TestWhatArrivesAtTheMomentOfAnUpdate(t *testing.T) {
	for name, a := range map[string]struct {
		arrive func(e *env, s string)
		is     func(*linkv1.GatewayFrame) bool
		logged []string
	}{
		"a message":             {func(e *env, s string) { e.queue(s) }, isQueue, []string{"message.queued", "message.accepted"}},
		"an event of the inbox": {func(e *env, _ string) { e.receive() }, isInboxEvent, []string{"agent.inbox.received", "agent.inbox.handled"}},
	} {
		begin := func(t *testing.T) (e *env, s string, d *daemon, check chan result[bool], req *linkv1.Request) {
			e = newEnv(t)
			e.commit(1, inboxtest.Webhook("github", "d1"))
			s, d = e.ready()
			e.clock.Advance(time.Hour)
			svc := e.serviceOn(e.hookedPool())
			check = async(func() (bool, error) { return svc.SleepCheck(e.ctx, e.agent) })
			return e, s, d, check, d.request()
		}
		t.Run(name+" while the daemon is asked", func(t *testing.T) {
			e, s, d, check, req := begin(t)
			a.arrive(e, s)
			d.work(req, &linkv1.Work{})
			await(t, check)
			d.next(a.is)
			d.none(isUpdate)
		})
		t.Run(name+" right before the gateway decides", func(t *testing.T) {
			e, s, d, check, req := begin(t)
			e.hookMu.Lock()
			e.headHook = func() { a.arrive(e, s) }
			e.hookMu.Unlock()
			d.work(req, &linkv1.Work{})
			await(t, check)
			d.next(a.is)
			d.none(isUpdate)
		})
		t.Run(name+" while the gateway decides", func(t *testing.T) {
			e, s, d, check, req := begin(t)
			var arrived chan result[bool]
			e.hookMu.Lock()
			e.hookAt, e.headHook = "SELECT agent_id, deleted", func() {
				arrived = async(func() (bool, error) { a.arrive(e, s); return true, nil })
				select {
				case <-arrived:
					t.Error("it was stored while the decision held the log")
				case <-time.After(300 * time.Millisecond):
				}
			}
			e.hookMu.Unlock()
			d.work(req, &linkv1.Work{})
			await(t, check)
			await(t, arrived)
			if f := d.next(func(f *linkv1.GatewayFrame) bool { return isUpdate(f) || a.is(f) }); !isUpdate(f) {
				t.Fatalf("%v came before the word", f)
			}
			d.cancel()
			next, w := e.connect("inst-2", linkv1.Start_START_UPDATE)
			if name == "a message" {
				if q := w.GetSessions()[0].GetQueued(); len(q) != 1 {
					t.Fatalf("the next daemon is sent %v, want the message", q)
				}
				next.turn(e, s, ids.New("trn"))
			} else {
				e.finish(next.inboxEvent())
			}
			next.none(a.is)
			got := types(e.events(0))
			for _, typ := range append(a.logged, "agent.daemon.upgraded") {
				if n := len(slices.DeleteFunc(slices.Clone(got), func(g string) bool { return g != typ })); n != 1 {
					t.Errorf("%s is %d times in the log, want once: %v", typ, n, got)
				}
			}
		})
	}
}

// Wherever the gateway dies while it decides, nothing is stored, and the next check tells the daemon.
func TestAnUpdateDecisionThatIsCut(t *testing.T) {
	e := newEnv(t)
	_, d := e.ready()
	e.clock.Advance(time.Hour)
	svc, cut := e.cutService()
	before := e.head()
	for n, through := 0, false; !through; n++ {
		cut.After(n)
		check := async(func() (bool, error) { return svc.SleepCheck(e.ctx, e.agent) })
		for decided := false; !decided; {
			select {
			case f := <-d.frames:
				if f.GetRequest() != nil {
					d.work(f.GetRequest(), &linkv1.Work{})
				}
			case r := <-check:
				decided, through = true, !cut.Off()
				if through && r.err != nil {
					t.Fatal(r.err)
				}
			}
		}
		if e.head() != before || e.paused() || len(e.runtime.Calls()) != 0 {
			t.Fatalf("cut before statement %d: the log ends at %v, paused %v, calls %v", n, e.head(), e.paused(), e.runtime.Calls())
		}
		d.held = nil
		if _, told := e.ask(d, &linkv1.Work{}); !told {
			t.Fatalf("cut before statement %d: the next sweep does not tell the daemon", n)
		}
	}
}
