// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// cutService is the lifecycle of a gateway that dies before one of its statements.
func (e *env) cutService() (*lifecycle.Service, *storetest.Cut) {
	pool, cut := e.db.CutPool(e.t)
	return e.serviceOn(pool), cut
}

func (e *env) serviceOn(pool *pgxpool.Pool) *lifecycle.Service {
	store := eventstore.New(pool, pool, e.db.Changes, eventstore.Options{Now: e.clock.Now, Hooks: []eventstore.Hook{projection.Apply}})
	return lifecycle.New(lifecycle.Options{Store: store, Pool: pool, Link: e.link, Runtime: e.runtime, Now: e.clock.Now, WorkDeadline: wait})
}

func (e *env) newAgent() {
	e.agent = ids.New("agt")
	e.append(e.event("agent.lifecycle.created", nil, storetest.Data("agent.lifecycle.created", `{"templateVersion":1,"metadata":{}}`)))
	directorytest.Accept(e.t, e.db.Pool, e.agent, &linkv1.Definition{Harness: "claude-code"})
}

// Either the runtime has said yes and nothing is delivered any more, or the agent hears as before.
func TestASleepDecisionThatIsCut(t *testing.T) {
	e := newEnv(t)
	_, d := e.quietAgent(t)
	svc, cut := e.cutService()
	for n, through := 0, false; !through; n++ {
		before := len(e.runtime.Calls())
		cut.After(n)
		ch := async(func() (bool, error) { return svc.SleepCheck(e.ctx, e.agent) })
		var r result[bool]
		for decided := false; !decided; {
			select {
			case f := <-d.frames:
				if f.GetRequest() != nil {
					d.work(f.GetRequest(), &linkv1.Work{})
				}
			case r = <-ch:
				decided = true
			}
		}
		through = !cut.Off()
		asked := slices.Contains(e.runtime.Calls()[before:], "sleep")
		if r.v != e.paused() || r.v && !asked || through && (!r.v || r.err != nil) {
			t.Fatalf("cut before statement %d: slept %v (%v), paused %v, the runtime was asked %v", n, r.v, r.err, e.paused(), asked)
		}
		s := e.createSession()
		q, _ := e.queue(s)
		if through {
			d.none(isQueue)
			break
		}
		if got := d.next(isQueue).GetSessionChanged().GetSession().GetQueued()[0].GetEventId(); got != q {
			t.Fatalf("cut before statement %d: the daemon is sent %s, want %s", n, got, q)
		}
		d.turn(e, s, ids.New("trn"))
		e.clock.Advance(11 * time.Minute)
	}
}

// What the runtime tells holds with all that follows from it, or not at all, and once however often it is told.
func TestWhatTheRuntimeTellsIsCut(t *testing.T) {
	appended := func(typ, data string) func(e *env, svc *lifecycle.Service) func() error {
		return func(e *env, svc *lifecycle.Service) func() error {
			se := sandboxEvent(e, typ, storetest.Data(typ, data))
			if typ == "agent.sandbox.recreated" {
				se.Requester = &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
			}
			return func() error {
				if typ == "agent.sandbox.woke" || typ == "agent.sandbox.rolled_back" {
					return svc.StageWake(e.ctx, e.agent, se)
				}
				_, err := svc.AppendSandboxEvent(e.ctx, e.agent, se)
				return err
			}
		}
	}
	for want, tell := range map[string]func(e *env, svc *lifecycle.Service) func() error{
		"paused, agent.sandbox.slept":                              appended("agent.sandbox.slept", `{}`),
		"paused, agent.sandbox.recreated":                          appended("agent.sandbox.recreated", `{}`),
		"paused, fenced, agent.sandbox.lost, session.turn.ended":   appended("agent.sandbox.lost", `{"message":"gone"}`),
		"paused, fenced, agent.sandbox.rebooted":                   appended("agent.sandbox.rebooted", `{"reason":"daemon_hung"}`),
		"paused, fenced, agent.sandbox.failed, session.turn.ended": appended("agent.sandbox.failed", `{"reason":"daemon_hung","message":"it hangs"}`),
		"paused, fenced, staged agent.sandbox.woke":                appended("agent.sandbox.woke", `{"trigger":"message"}`),
		"paused, fenced, staged agent.sandbox.rolled_back":         appended("agent.sandbox.rolled_back", `{"snapshotAt":"2026-12-03T10:00:00.000Z"}`),
		"fenced": func(e *env, svc *lifecycle.Service) func() error {
			return func() error { return svc.ResumeDelivery(e.ctx, e.agent) }
		},
		"paused, sleeps after 20m34s": func(e *env, svc *lifecycle.Service) func() error {
			return func() error { return svc.SetInstanceIdleSleep(e.ctx, e.agent, 1234) }
		},
	} {
		t.Run(want, func(t *testing.T) {
			e := newEnv(t)
			svc, cut := e.cutService()
			for n, through := 0, false; !through; n++ {
				e.newAgent()
				s := e.createSession()
				turn := e.event("session.turn.started", &s, storetest.Data("session.turn.started", `{"origin":"user","triggers":[]}`))
				turn.ThreadId, turn.TurnId = ptr("main"), ptr("trn_1")
				e.append(turn)
				if err := projection.SetDeliveryPaused(e.ctx, e.db.Pool, e.agent, true); err != nil {
					t.Fatal(err)
				}
				from, tell := e.head(), tell(e, svc)
				cut.After(n)
				err := tell()
				through = !cut.Off()
				if got := e.told(from); got != want && (through || got != "paused") {
					t.Fatalf("cut before statement %d: %q, want %q or nothing: %v", n, got, want, err)
				}
				for range 2 {
					if err := tell(); err != nil {
						t.Fatalf("told again after a cut before statement %d: %v", n, err)
					}
					if got := e.told(from); got != want {
						t.Fatalf("told again after a cut before statement %d: %q, want %q", n, got, want)
					}
				}
				e.checkRebuild()
			}
		})
	}
}

// told is what the gateway has of what the runtime told it.
func (e *env) told(from eventstore.Head) string {
	e.t.Helper()
	var out []string
	if e.paused() {
		out = append(out, "paused")
	}
	if e.head().Epoch != from.Epoch {
		out = append(out, "fenced")
	}
	a := e.facts()
	if ev, err := a.Staged(); err != nil {
		e.t.Fatal(err)
	} else if ev != nil {
		out = append(out, "staged "+ev.Type)
	}
	if a.IdleSleep > 0 {
		out = append(out, "sleeps after "+(time.Duration(a.IdleSleep)*time.Second).String())
	}
	return strings.Join(append(out, types(e.events(from.Offset))...), ", ")
}
