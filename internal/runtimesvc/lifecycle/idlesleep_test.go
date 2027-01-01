// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
)

func withIdleSleep(d time.Duration) func(*lifecycle.Options) {
	return func(o *lifecycle.Options) {
		open := o.Open
		o.Open = func(kind, config string) (lifecycle.Opened, error) {
			p, err := open(kind, config)
			p.IdleSleep = d
			return p, err
		}
	}
}

func TestIdleSleepGivenBeforeEachWake(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnvWith(t, k, apiFake{}, withIdleSleep(30*time.Minute))
		r := e.wake(ids.New("evt"))
		if r.IdleSleep == nil || *r.IdleSleep != 30*time.Minute {
			t.Fatalf("the record's idle sleep: %+v", r)
		}
		e.sleep()
		e.wake(ids.New("evt"))
		want := []string{"idle 1800", "stage agent.sandbox.woke", "append agent.sandbox.slept", "idle 1800", "stage agent.sandbox.woke"}
		if got := e.gw.Calls(); !slices.Equal(got, want) {
			t.Fatalf("calls %v, want %v", got, want)
		}
	})
}

func TestIdleSleepRefusedFailsTheWake(t *testing.T) {
	e := newEnvWith(t, e2bKit(t), apiFake{}, withIdleSleep(30*time.Minute))
	e.gw.failIdle(errors.New("the gateway is down"))
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	r := e.settle("failed wake", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if r.State != lifecycle.Sleeping || len(e.gw.Staged()) != 0 {
		t.Fatalf("woke without the idle sleep given: %+v, staged %v", r, eventTypes(e.gw.Staged()))
	}
	e.gw.failIdle(nil)
	e.clock.Advance(61 * time.Second)
	e.svc.Tick(e.ctx)
	e.settle("wake after the backoff", inState(lifecycle.Awake))
	if got := e.gw.Calls(); !slices.Equal(got, []string{"idle 1800", "stage agent.sandbox.woke"}) {
		t.Fatalf("calls %v", got)
	}
}

func TestIdleSleepChangeReachesAnAwakeAgent(t *testing.T) {
	const longer = `{"apiKey":"ka","image":"t1","idleSleepSeconds":1800}`
	k := e2bKit(t)
	inst := newInstances()
	inst.add("sbp_1", "e2b", configA)
	e := newEnvWith(t, k, apiFake{instances: inst}, withProvider(configA, k, "t1"), withIdleSleep(10*time.Minute),
		func(o *lifecycle.Options) {
			open := o.Open
			o.Open = func(kind, config string) (lifecycle.Opened, error) {
				if config == longer {
					return lifecycle.Opened{Provider: k.provider, Kind: kind, BaseImage: "t1", IdleSleep: 30 * time.Minute}, nil
				}
				return open(kind, config)
			}
		})
	inst.name(e.agent, "sbp_1")
	tick := func(d time.Duration) {
		e.clock.Advance(d)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
	}
	e.wake(ids.New("evt"))
	tick(10 * time.Minute)
	e.settle("kept alive", inState(lifecycle.Awake))
	if got := e.gw.Calls(); !slices.Equal(got, []string{"idle 600", "stage agent.sandbox.woke"}) {
		t.Fatalf("a keepalive that finds no change gave the idle sleep again: %v", got)
	}
	e.change(inst, longer)
	tick(10 * time.Minute)
	r := e.settle("kept alive", inState(lifecycle.Awake))
	if got := e.gw.Calls(); !slices.Equal(got, []string{"idle 600", "stage agent.sandbox.woke", "idle 1800"}) {
		t.Fatalf("calls after the change %v\n%s", got, e.logs)
	}
	if r.IdleSleep == nil || *r.IdleSleep != 30*time.Minute {
		t.Fatalf("the record's idle sleep: %+v", r)
	}
}

func TestIdleSleepNeverStillRotates(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnvWith(t, k, apiFake{})
		tick := func(d time.Duration) {
			e.clock.Advance(d)
			e.svc.Tick(e.ctx)
			e.svc.Wait()
		}
		r := e.wake(ids.New("evt"))
		if r.IdleSleep == nil || *r.IdleSleep != 0 {
			t.Fatalf("the record's idle sleep: %+v", r)
		}
		k.provider.SetRunEnd(e.clock.Now().Add(20 * time.Minute))
		tick(10 * time.Minute)
		tick(5 * time.Minute)
		r = e.settle("rotated", func(r *lifecycle.View) bool { return r.StartedAt.Equal(e.clock.Now()) })
		k.provider.SetRunEnd(time.Time{})
		if r.State != lifecycle.Awake || r.WakeNumber != 1 {
			t.Fatalf("the record after the rotation: %+v\n%s", r, e.logs)
		}
		if got := e.gw.Calls(); !slices.Equal(got, []string{"idle 0", "stage agent.sandbox.woke"}) {
			t.Fatalf("calls %v", got)
		}
	})
}

func TestIdleSleepGivenBeforeRecreated(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnvWith(t, k, apiFake{}, withIdleSleep(time.Hour))
		r := e.wake(ids.New("evt"))
		e.sleep()
		e.lose(r)
		if err := e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}); err != nil {
			t.Fatal(err)
		}
		calls := e.gw.Calls()
		at := slices.Index(calls, "append agent.sandbox.recreated")
		if at < 1 || calls[at-1] != "idle 3600" {
			t.Fatalf("calls %v", calls)
		}
	})
}
