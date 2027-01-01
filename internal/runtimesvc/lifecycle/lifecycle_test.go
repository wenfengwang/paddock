// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"net/http"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func TestSleepAll(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		n, err := e.svc.SleepAll(e.ctx)
		if err != nil || n != 1 {
			t.Fatalf("SleepAll = %d, %v", n, err)
		}
		if r := e.record(); r.State != lifecycle.Sleeping || r.OpID != "" {
			t.Fatalf("after SleepAll: %+v", r)
		}
		if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) {
			t.Fatalf("events %v", got)
		}
		if n, err := e.svc.SleepAll(e.ctx); err != nil || n != 0 {
			t.Fatalf("SleepAll of a sleeping sandbox = %d, %v", n, err)
		}
	})
}

func TestSleepAllWaitsForAWake(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.gw.staging, e.gw.stageGate = make(chan struct{}, 1), make(chan struct{})
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		<-e.gw.staging
		type result struct {
			n   int
			err error
		}
		res := make(chan result, 1)
		go func() {
			n, err := e.svc.SleepAll(e.ctx)
			res <- result{n, err}
		}()
		select {
		case r := <-res:
			t.Fatalf("SleepAll returned during the wake: %d, %v", r.n, r.err)
		case <-time.After(50 * time.Millisecond):
		}
		close(e.gw.stageGate)
		if r := <-res; r.err != nil || r.n != 1 {
			t.Fatalf("SleepAll = %d, %v", r.n, r.err)
		}
		if r := e.record(); r.State != lifecycle.Sleeping || r.OpID != "" {
			t.Fatalf("after SleepAll: %+v", r)
		}
		if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) {
			t.Fatalf("events %v", got)
		}
	})
}

func TestSleepAllSeesAnOpEndBeforeItsLease(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		e.set(map[string]any{"op": map[string]any{"id": "op_other", "owner": "rt_other", "until": e.clock.Now().Add(time.Hour)}})
		go func() {
			time.Sleep(100 * time.Millisecond)
			e.set(map[string]any{"op": nil})
		}()
		ctx, cancel := context.WithTimeout(e.ctx, wait)
		defer cancel()
		if n, err := e.svc.SleepAll(ctx); err != nil || n != 1 {
			t.Fatalf("SleepAll = %d, %v", n, err)
		}
		if r := e.record(); r.State != lifecycle.Sleeping || r.OpID != "" {
			t.Fatalf("after SleepAll: %+v", r)
		}
	})
}

func TestWakeSleepWake(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		if e.visible() != "" {
			t.Fatalf("an agent with no record shows %q", e.visible())
		}
		cause := ids.New("evt")
		r := e.wake(cause)
		if r.SandboxID == "" || r.WakeNumber != 1 || r.Resumes != 0 || e.visible() != "awake" {
			t.Fatalf("after the first wake: %+v, %s", r, e.visible())
		}
		staged := e.gw.Staged()
		if len(staged) != 1 || staged[0].GetType() != "agent.sandbox.woke" || staged[0].GetData().GetAgentSandboxWoke().GetTrigger() != "message" || staged[0].GetCause() != cause {
			t.Fatalf("staged %v", staged)
		}
		if len(e.gw.Events()) != 0 {
			t.Fatalf("a wake appended %v", eventTypes(e.gw.Events()))
		}
		e.sleep()
		if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) || e.visible() != "sleeping" {
			t.Fatalf("after sleep: events %v, state %s", got, e.visible())
		}
		r = e.wake(ids.New("evt"))
		if r.WakeNumber != 2 || r.Resumes != 1 || len(e.gw.Staged()) != 2 || e.gw.Staged()[1].GetType() != "agent.sandbox.woke" {
			t.Fatalf("after the second wake: %+v staged %v", r, eventTypes(e.gw.Staged()))
		}
		// A wake of an awake sandbox does nothing; a sleep of a sleeping
		// one is refused.
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		e.sleep()
		if err := e.svc.Sleep(e.ctx, e.agent); !errors.Is(err, lifecycle.ErrNotAwake) {
			t.Fatalf("sleeping a sleeping sandbox: %v", err)
		}
	})
}

func TestFailedWakeWritesNothing(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		k.setFailEnsure(true)
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		r := e.settle("failed wake", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.State != lifecycle.Sleeping || e.visible() != "sleeping" || len(e.gw.Events()) != 0 || len(e.gw.Staged()) != 0 {
			t.Fatalf("a failed wake: %+v, events %v, staged %v", r, e.gw.Events(), e.gw.Staged())
		}
		if !strings.Contains(e.logs.String(), "wake failed") {
			t.Fatal("the failed wake is not in the ops log")
		}
		// Retried with backoff: not before it runs out.
		e.svc.Tick(e.ctx)
		if r := e.settle("backoff", inState(lifecycle.Sleeping)); r.Failures != 1 {
			t.Fatalf("retried before the backoff: %+v", r)
		}
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		e.settle("second failure", func(r *lifecycle.View) bool { return r.Failures == 2 })
		k.setFailEnsure(false)
		e.clock.Advance(2*time.Minute + time.Second)
		e.svc.Tick(e.ctx)
		e.settle("wake after the backoff", inState(lifecycle.Awake))
		if len(e.gw.Events()) != 0 || len(e.gw.Staged()) != 1 {
			t.Fatalf("events %v, staged %v", e.gw.Events(), e.gw.Staged())
		}
	})
}

func TestWakeAfterAFailedCreate(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		k.provider.FailNextCreate()
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		r := e.settle("failed create", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.State != lifecycle.Sleeping || r.SandboxID != "" || r.Provider == "" {
			t.Fatalf("a failed create: %+v", r)
		}
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		r = e.settle("wake after the failed create", inState(lifecycle.Awake))
		if n := len(k.provider.Creates()); n != 2 {
			t.Fatalf("%d creates", n)
		}
		found, err := k.provider.List(e.ctx, map[string]string{"paddock_agent_id": e.agent})
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0] != r.SandboxID {
			t.Fatalf("the agent's sandboxes %+v, the record's %s", found, r.SandboxID)
		}
	})
}

func TestLossProofAndRecreate(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		r := e.wake(ids.New("evt"))
		if err := e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}); !errors.Is(err, lifecycle.ErrNotLost) {
			t.Fatalf("recreating a sandbox that is not lost: %v", err)
		}
		e.sleep()
		if err := k.provider.Kill(e.ctx, r.SandboxID); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		r = e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
		if r.Lost || len(e.gw.Events()) != 1 || e.visible() != "sleeping" {
			t.Fatalf("not found once: %+v, events %v", r, eventTypes(e.gw.Events()))
		}
		for i, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute} {
			e.clock.Advance(wait - time.Second)
			e.svc.Tick(e.ctx)
			e.svc.Wait()
			if got := e.record(); got.MissingChecks != i || got.Lost {
				t.Fatalf("check %d ran early: %+v", i+1, got)
			}
			e.clock.Advance(time.Second)
			e.svc.Tick(e.ctx)
			e.svc.Wait()
		}
		r = e.record()
		if !r.Lost || e.visible() != "lost" {
			t.Fatalf("after every check failed: %+v", r)
		}
		if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept", "agent.sandbox.lost"}) {
			t.Fatalf("events %v", got)
		}
		if msg := e.gw.Events()[1].GetData().GetAgentSandboxLost().GetMessage(); strings.Contains(msg, r.SandboxID) || !strings.HasPrefix(msg, "the sandbox provider has not found the sandbox since ") {
			t.Fatalf("the lost message names the provider's sandbox id: %q", msg)
		}
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); !errors.Is(err, lifecycle.ErrLost) {
			t.Fatalf("waking a lost sandbox: %v", err)
		}

		recreated := ids.New("evt")
		requester := &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
		if err := e.svc.RecreateSandbox(e.ctx, e.agent, recreated, requester); err != nil {
			t.Fatal(err)
		}
		n := e.record()
		if n.Lost || n.State != lifecycle.Awake || (n.SandboxID == r.SandboxID && k.name != "local") || n.WakeNumber != 1 || e.visible() != "awake" {
			t.Fatalf("after recreate: %+v", n)
		}
		evs := e.gw.Events()
		last := evs[len(evs)-1]
		if last.GetType() != "agent.sandbox.recreated" || last.GetEventId() != recreated || last.GetRequester().GetActor().GetId() != "usr_1" {
			t.Fatalf("recreated %v", last)
		}
	})
}

func TestMissingSandboxFoundAgain(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	r := e.wake(ids.New("evt"))
	e.sleep()
	k.e2b.Fail = func(op, id string) error {
		if op == "resume" || op == "resume-autopause" {
			return &sandbox.Answer{Status: http.StatusNotFound, Code: "not_found", Message: "sandbox not found"}
		}
		return nil
	}
	_ = r
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
	k.e2b.Fail = nil
	e.clock.Advance(30 * time.Second)
	e.svc.Tick(e.ctx)
	r = e.settle("found again", inState(lifecycle.Awake))
	if r.Lost || !r.MissingSince.IsZero() {
		t.Fatalf("%+v", r)
	}
}

func TestReboot(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
			t.Fatal(err)
		}
		r := e.settle("reboot", inState(lifecycle.Awake))
		evs := e.gw.Events()
		if len(evs) != 1 || evs[0].GetType() != "agent.sandbox.rebooted" || evs[0].GetData().GetAgentSandboxRebooted().GetReason() != "daemon_hung" {
			t.Fatalf("events %v", evs)
		}
		if r.WakeNumber != 1 || len(r.Reboots) != 1 {
			t.Fatalf("record %+v", r)
		}
		if k.e2b != nil {
			calls := strings.Join(k.e2b.Calls(), ",")
			if !strings.Contains(calls, "pause "+r.SandboxID+",resume-disk "+r.SandboxID) {
				t.Fatalf("an E2B reboot is a pause and a connect with memory false: %s", calls)
			}
		}
		if err := e.svc.Reboot(e.ctx, e.agent, "nap"); !errors.Is(err, lifecycle.ErrInvalid) {
			t.Fatalf("a bad reason: %v", err)
		}
		e.sleep()
		if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); !errors.Is(err, lifecycle.ErrNotAwake) {
			t.Fatalf("rebooting a sleeping sandbox: %v", err)
		}
	})
}

func TestFailedRebootRetriedAndTheLimit(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		k.setFailEnsure(true)
		if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
			t.Fatal(err)
		}
		r := e.settle("failed reboot", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.State != lifecycle.Rebooting || e.visible() != "awake" {
			t.Fatalf("a failed reboot: %+v shows %s", r, e.visible())
		}
		// A reboot asked again while one is retried does nothing.
		if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick(e.ctx)
		if r := e.settle("backoff", inState(lifecycle.Rebooting)); r.Failures != 1 {
			t.Fatalf("retried before the backoff: %+v", r)
		}
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		e.settle("second failure", func(r *lifecycle.View) bool { return r.Failures == 2 })
		e.clock.Advance(121 * time.Second)
		e.svc.Tick(e.ctx)
		r = e.settle("third failure", func(r *lifecycle.View) bool { return r.Failures == 3 })
		// Three attempts of one reboot are one reboot: no alert.
		if strings.Contains(e.logs.String(), `"alert":true`) || len(r.Reboots) != 1 {
			t.Fatalf("one reboot retried: reboots %v, logs %s", r.Reboots, e.logs.String())
		}
		if e.visible() != "awake" {
			t.Fatalf("the sandbox shows %s while its reboot is retried", e.visible())
		}
		k.setFailEnsure(false)
		e.clock.Advance(241 * time.Second)
		e.svc.Tick(e.ctx)
		r = e.settle("rebooted", inState(lifecycle.Awake))
		if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.rebooted"}) {
			t.Fatalf("a retried reboot appended %v", got)
		}
		if len(r.Reboots) != 1 {
			t.Fatalf("reboots %v", r.Reboots)
		}
		// The daemon hangs again, twice: three reboots within the hour.
		for i := 2; i <= 3; i++ {
			e.clock.Advance(time.Minute)
			if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
				t.Fatal(err)
			}
			if r = e.settle("another reboot", inState(lifecycle.Awake)); len(r.Reboots) != i {
				t.Fatalf("reboots %v", r.Reboots)
			}
		}
		if strings.Contains(e.logs.String(), `"alert":true`) {
			t.Fatalf("an alert before the limit: %s", e.logs.String())
		}
		// A fourth hang within the hour stops the sandbox instead.
		e.clock.Advance(time.Minute)
		if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
			t.Fatal(err)
		}
		r = e.settle("stopped", func(r *lifecycle.View) bool { return r.State == lifecycle.Sleeping && r.OpID == "" })
		evs := e.gw.Events()
		if got := eventTypes(evs); !slices.Equal(got, []string{"agent.sandbox.rebooted", "agent.sandbox.rebooted", "agent.sandbox.rebooted", "agent.sandbox.failed"}) {
			t.Fatalf("events %v", got)
		}
		if f := evs[3].GetData().GetAgentSandboxFailed(); f.GetReason() != "daemon_hung" || f.GetMessage() != "the daemon stayed hung after 3 reboots within 1h0m0s" {
			t.Fatalf("failed %v", f)
		}
		if r.Held != lifecycle.HeldDaemonHung || len(r.Reboots) != 3 || e.visible() != "sleeping" ||
			!strings.Contains(e.logs.String(), "after the reboot limit") || !strings.Contains(e.logs.String(), `"alert":true`) {
			t.Fatalf("after the stop: %+v shows %s\n%s", r, e.visible(), e.logs.String())
		}
		// The gateway's sweep does not wake a held sandbox; a new wake does.
		if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: ids.New("evt"), Retry: true}); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		e.clock.Advance(time.Hour)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		if r := e.record(); r.State != lifecycle.Sleeping || r.Held != lifecycle.HeldDaemonHung {
			t.Fatalf("a held sandbox woken by a retry: %+v", r)
		}
		r = e.wake(ids.New("evt"))
		if r.Held != "" || !r.StartedAt.Equal(e.clock.Now()) {
			t.Fatalf("after a new wake: %+v", r)
		}
		// Reboots older than an hour no longer count.
		if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
			t.Fatal(err)
		}
		if r = e.settle("later reboot", inState(lifecycle.Awake)); len(r.Reboots) != 1 {
			t.Fatalf("reboots %v", r.Reboots)
		}
	})
}

func TestWakeSaysWhatItIsFor(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	for i, trigger := range []string{"message", "inbox", "commit"} {
		if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: trigger}); err != nil {
			t.Fatal(err)
		}
		e.settle("awake", inState(lifecycle.Awake))
		staged := e.gw.Staged()
		if len(staged) != i+1 || staged[i].GetData().GetAgentSandboxWoke().GetTrigger() != trigger || staged[i].Cause != nil {
			t.Fatalf("staged for %s: %v", trigger, staged)
		}
		e.sleep()
	}
	if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a wake without a trigger: %v", err)
	}
}

func TestHungStopKeepsItsDecisionWhilePausing(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		k := e2bKit(t)
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		for range 3 {
			if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
				t.Fatal(err)
			}
			e.settle("reboot", inState(lifecycle.Awake))
		}
		paused(k)
		k.pauseGate = make(chan struct{})
		cause := ids.New("evt")
		func() {
			defer close(k.pauseGate)
			if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-k.paused:
			case <-time.After(wait):
				t.Fatal("the stop did not pause the sandbox")
			}
			if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: ids.New("evt"), Retry: true}); err != nil {
				t.Fatal(err)
			}
			if explicit {
				if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
					t.Fatal(err)
				}
			}
			e.clock.Advance(time.Hour)
		}()
		e.svc.Wait()
		events := e.gw.Events()
		if len(events) != 4 || events[3].GetData().GetAgentSandboxFailed().GetMessage() != "the daemon stayed hung after 3 reboots within 1h0m0s" {
			t.Errorf("the stop did not report the decision: %v", events)
		}
		r := e.record()
		if explicit {
			staged := e.gw.Staged()
			if r.State != lifecycle.Awake || r.Held != "" || staged[len(staged)-1].GetCause() != cause {
				t.Fatalf("the new message did not wake the sandbox: %+v, %v", r, staged)
			}
		} else if r.State != lifecycle.Sleeping || r.Held != lifecycle.HeldDaemonHung {
			t.Fatalf("an automatic retry undid the stop: %+v", r)
		}
	}
}

func TestUnpublishedDaemonStopsRebootsButOnlyAfterPause(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	id := e.wake(ids.New("evt")).SandboxID
	k.e2b.Fail = func(op, _ string) error {
		if op == "resume-disk" {
			return &sandbox.Refused{Reason: fmt.Sprintf("the paddockd release %s is not published", releasefake.Version)}
		}
		return nil
	}
	k.provider.FailPause(errors.New("no answer"))
	if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if r := e.record(); r.State != lifecycle.Pausing || e.visible() != "awake" || !r.RetryAt.After(e.clock.Now()) || len(e.gw.Events()) != 1 {
		t.Fatalf("the unconfirmed stop: state %s, retry %v, events %v", r.State, r.RetryAt, eventTypes(e.gw.Events()))
	}
	k.provider.FailPause(nil)
	e.redeploy(func(*lifecycle.Options) {})
	for range 5 {
		e.clock.Advance(11 * time.Minute)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
	}
	e.assertPaused(id)
	if r := e.record(); r.Held != lifecycle.HeldDaemonHung || e.visible() != "sleeping" || k.provider.Reboots(id) != 1 {
		t.Fatalf("the failed restart was retried: %+v", r)
	}
	events := e.gw.Events()
	if got := eventTypes(events); !slices.Equal(got, []string{"agent.sandbox.rebooted", "agent.sandbox.failed"}) {
		t.Fatalf("events %v", got)
	}
	if f := events[1].GetData().GetAgentSandboxFailed(); f.GetReason() != "daemon_hung" || f.GetMessage() != "the paddockd release "+releasefake.Version+" is not published" {
		t.Fatalf("failure %v", f)
	}
	if logs := e.logs.String(); !strings.Contains(logs, releasefake.Version) || !strings.Contains(logs, `"alert":true`) {
		t.Fatalf("no diagnostic for the operator: %s", logs)
	}
	k.e2b.Fail = nil
	if r := e.wake(ids.New("evt")); r.Held != "" || r.WakeError != "" || r.SandboxID != id {
		t.Fatalf("a new wake after repair: %+v", r)
	}
}

func TestRebootNeedsAConfirmedBlocker(t *testing.T) {
	refused := &sandbox.Answer{Status: http.StatusUnprocessableEntity, Message: "internal address 10.0.0.1"}
	for _, cause := range []*sandbox.Answer{refused, {Status: http.StatusTooManyRequests}, {Status: http.StatusBadGateway}} {
		k := e2bKit(t)
		e := newEnv(t, k)
		id := e.wake(ids.New("evt")).SandboxID
		k.e2b.Fail = func(op, _ string) error {
			if op == "resume-disk" {
				return cause
			}
			return nil
		}
		if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		r := e.record()
		if cause == refused {
			events := e.gw.Events()
			if r.State != lifecycle.Sleeping || len(events) != 2 || strings.Contains(events[1].GetData().GetAgentSandboxFailed().GetMessage(), "10.0.0.1") {
				t.Fatalf("an invalid restart: %s, %v", r.State, events)
			}
			continue
		}
		if r.State != lifecycle.Rebooting || r.Failures != 1 || !r.RetryAt.After(e.clock.Now()) {
			t.Fatalf("an uncertain restart: %+v", r)
		}
		k.e2b.Fail = nil
		e.clock.Advance(time.Minute)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		if e.record().State != lifecycle.Awake || k.provider.Reboots(id) != 2 || len(e.gw.Events()) != 1 {
			t.Fatalf("the restart did not recover: %+v", e.record())
		}
	}
}

func TestColdBootSeenByTheProvider(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	r := e.wake(ids.New("evt"))
	e.sleep()
	k.e2b.SetGuestUnresponsive(r.SandboxID)
	e.wake(ids.New("evt"))
	if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) {
		t.Fatalf("events %v", got)
	}
	if st := e.gw.Staged(); len(st) != 2 || st[1].GetType() != "agent.sandbox.woke" {
		t.Fatalf("staged %v", eventTypes(st))
	}
	if !strings.Contains(strings.Join(k.e2b.Calls(), ","), "resume-disk "+r.SandboxID) {
		t.Fatalf("calls %v", k.e2b.Calls())
	}
}

func TestRollback(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	r := e.wake(ids.New("evt"))
	e.clock.Advance(time.Minute)
	slept := e.clock.Now()
	e.sleep()
	e.clock.Advance(time.Hour)
	e.wake(ids.New("evt"))
	// The sandbox reaches its timeout without a pause, and reverts to the
	// snapshot it was resumed from.
	k.e2b.SetAutoPause(r.SandboxID, false)
	k.e2b.Expire(r.SandboxID)
	e.sleep()
	r = e.wake(ids.New("evt"))
	st := e.gw.Staged()
	last := st[len(st)-1]
	if last.GetType() != "agent.sandbox.rolled_back" || last.GetData().GetAgentSandboxRolledBack().GetSnapshotAt() != corejson.FormatTime(slept) {
		t.Fatalf("staged %v, want rolled_back at %s", last, corejson.FormatTime(slept))
	}
	if r.WakeNumber != 3 {
		t.Fatalf("wake number %d", r.WakeNumber)
	}
	// The next wake finds the number this one wrote: no rollback.
	e.sleep()
	e.wake(ids.New("evt"))
	if st := e.gw.Staged(); st[len(st)-1].GetType() != "agent.sandbox.woke" {
		t.Fatalf("staged %v", eventTypes(st))
	}
}

func TestFailedPauseResumesDelivery(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	// A message during the pause asks for a wake; then the pause fails.
	k.failPause.Store(true)
	k.pauseGate = make(chan struct{})
	if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	<-k.paused
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	close(k.pauseGate)
	r := e.settle("awake again", inState(lifecycle.Awake))
	if e.gw.Resumes() != 1 || len(e.gw.Events()) != 0 || r.ResumeDelivery != "" {
		t.Fatalf("resumes %d events %v record %+v", e.gw.Resumes(), e.gw.Events(), r)
	}
	// The delivery resumed; the wake asked for during the pause is done
	// with. A later sleep stays asleep.
	if r.WakeTrigger != "" || r.WakeCause != "" {
		t.Fatalf("a stale wake is left: %+v", r)
	}
	k.pauseGate = nil
	k.failPause.Store(false)
	e.sleep()
	e.svc.Tick(e.ctx)
	if r := e.settle("asleep", inState(lifecycle.Sleeping)); r.WakeTrigger != "" || len(e.gw.Staged()) != 1 {
		t.Fatalf("woke again after the sleep: %+v staged %v", r, eventTypes(e.gw.Staged()))
	}
}

func TestResumeDeliveryRetried(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	k.failPause.Store(true)
	e.gw.mu.Lock()
	e.gw.resumeErr = errors.New("the gateway is restarting")
	e.gw.mu.Unlock()
	if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	r := e.settle("awake again", inState(lifecycle.Awake))
	if r.ResumeDelivery == "" || e.gw.Resumes() != 0 {
		t.Fatalf("a failed ResumeDelivery is not owed: %+v", r)
	}
	// Tick retries it until the gateway answers.
	e.clock.Advance(5 * time.Second)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if e.record().ResumeDelivery == "" {
		t.Fatal("cleared while the gateway still fails")
	}
	e.gw.mu.Lock()
	e.gw.resumeErr = nil
	e.gw.mu.Unlock()
	e.clock.Advance(5 * time.Second)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if r := e.record(); r.ResumeDelivery != "" || e.gw.Resumes() != 1 {
		t.Fatalf("after the retry: %+v, resumes %d", r, e.gw.Resumes())
	}
}

// notFoundOn makes the E2B fake answer not found to op.
func notFoundOn(k *kit, ops ...string) {
	k.e2b.Fail = func(op, id string) error {
		if slices.Contains(ops, op) {
			return &sandbox.Answer{Status: http.StatusNotFound, Code: "not_found", Message: "sandbox not found"}
		}
		return nil
	}
}

func TestNotFoundKeepsTheState(t *testing.T) {
	t.Run("awake", func(t *testing.T) {
		k := e2bKit(t)
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		notFoundOn(k, "timeout", "get", "list")
		e.clock.Advance(10 * time.Minute)
		e.svc.Tick(e.ctx)
		r := e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
		if r.State != lifecycle.Awake || e.visible() != "awake" {
			t.Fatalf("an awake sandbox not found once: %+v shows %s", r, e.visible())
		}
		k.e2b.Fail = nil
		e.clock.Advance(30 * time.Second)
		e.svc.Tick(e.ctx)
		if r := e.settle("found again", func(r *lifecycle.View) bool { return r.MissingSince.IsZero() }); r.State != lifecycle.Awake {
			t.Fatalf("%+v", r)
		}
		if len(e.gw.Events()) != 0 {
			t.Fatalf("events %v", eventTypes(e.gw.Events()))
		}
	})
	t.Run("pausing", func(t *testing.T) {
		k := e2bKit(t)
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		notFoundOn(k, "pause")
		if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
		r := e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
		if r.State != lifecycle.Pausing || e.visible() != "awake" || len(e.gw.Events()) != 0 {
			t.Fatalf("a pause not found: %+v shows %s", r, e.visible())
		}
		// Found again: the pause is run again and the sandbox sleeps.
		k.e2b.Fail = func(op, id string) error {
			if op == "pause" {
				return k.pauseHook()
			}
			return nil
		}
		e.clock.Advance(30 * time.Second)
		e.svc.Tick(e.ctx)
		e.settle("slept", inState(lifecycle.Sleeping))
		if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) || e.gw.Resumes() != 0 {
			t.Fatalf("events %v resumes %d", got, e.gw.Resumes())
		}
	})
}

// lose proves the agent's sandbox lost.
func (e *env) lose(r *lifecycle.View) {
	e.t.Helper()
	e.loseOn(e.kit.provider, r)
}

func (e *env) loseOn(p sandbox.Provider, r *lifecycle.View) {
	e.t.Helper()
	if err := p.Kill(e.ctx, r.SandboxID); err != nil {
		e.t.Fatal(err)
	}
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		e.t.Fatal(err)
	}
	e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
	for _, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute} {
		e.clock.Advance(wait)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
	}
	if !e.record().Lost {
		e.t.Fatalf("not lost: %+v", e.record())
	}
}

func TestRecreateWhoseStartFails(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		r := e.wake(ids.New("evt"))
		e.sleep()
		e.lose(r)
		staged := len(e.gw.Staged())
		k.setFailEnsure(true)
		requester := &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
		if err := e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), requester); err != nil {
			t.Fatalf("a recreate recorded in the log: %v", err)
		}
		r = e.settle("start failed", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.Lost || !r.FinishRecreate || r.State != lifecycle.Sleeping {
			t.Fatalf("after a failed start: %+v", r)
		}
		k.setFailEnsure(false)
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		r = e.settle("awake", inState(lifecycle.Awake))
		if r.FinishRecreate || r.WakeNumber != 1 || len(e.gw.Staged()) != staged {
			t.Fatalf("after the retry: %+v, staged %v", r, eventTypes(e.gw.Staged()))
		}
		if got := eventTypes(e.gw.Events()); got[len(got)-1] != "agent.sandbox.recreated" {
			t.Fatalf("events %v", got)
		}
	})
}

func TestDeleteSandbox(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		r := e.wake(ids.New("evt"))
		if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		if e.record() != nil || e.visible() != "" {
			t.Fatalf("record %+v after delete", e.record())
		}
		found, err := k.provider.List(e.ctx, map[string]string{"paddock_agent_id": e.agent, "paddock_env": "test"})
		if err != nil || len(found) != 0 {
			t.Fatalf("sandboxes left: %v %v", found, err)
		}
		if _, err := k.provider.KeepAlive(e.ctx, r.SandboxID); err == nil {
			t.Fatal("the sandbox is still there")
		}
		// A retried delete finds nothing to do.
		if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		if e.record() != nil {
			t.Fatalf("record %+v after a retried delete", e.record())
		}
	})
}

func (e *env) settleRunning(desc string, match func(r *lifecycle.View) bool) {
	e.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		if r := e.record(); r != nil && match(r) {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s: record %+v", desc, e.record())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func ptr[T any](v T) *T { return &v }

func TestSandboxImage(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		if !strings.Contains(e.logs.String(), `"image":"paddock-claude-code"`) {
			t.Fatalf("the sandbox was not created from the base image: %s", e.logs.String())
		}
	})
}

// TestAwakeSandboxes: hang detection's list is every awake record, with when
// the runtime last started its sandbox's processes: a wake, a reboot.
func TestAwakeSandboxes(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	list := func() []*svcv1.AwakeSandbox {
		t.Helper()
		resp, err := e.rt.ListAwakeSandboxes(e.ctx, &svcv1.ListAwakeSandboxesRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return resp.GetSandboxes()
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("before a wake: %v", got)
	}
	e.wake(ids.New("evt"))
	woke := e.clock.Now()
	if got := list(); len(got) != 1 || got[0].GetAgentId() != e.agent || !got[0].GetStartedAt().AsTime().Equal(woke) {
		t.Fatalf("after a wake at %v: %v", woke, got)
	}
	e.clock.Advance(10 * time.Minute)
	if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
		t.Fatal(err)
	}
	e.settle("rebooted", inState(lifecycle.Awake))
	if got := list(); len(got) != 1 || !got[0].GetStartedAt().AsTime().Equal(e.clock.Now()) {
		t.Fatalf("after a reboot at %v: %v", e.clock.Now(), got)
	}
	e.sleep()
	if got := list(); len(got) != 0 {
		t.Fatalf("after a sleep: %v", got)
	}
}

func TestAnyTextOfOthersIsTold(t *testing.T) {
	const theirs, ours = "\xffno\x00", "\uFFFDno"
	failed := func(e *env) string {
		evs := e.gw.Events()
		return evs[len(evs)-1].GetData().GetAgentSandboxFailed().GetMessage()
	}
	checks := &checksFake{}
	e := newEnvWith(t, e2bKit(t), apiFake{checks: checks})
	e.wake("")
	e.kit.provider.FailResume(&sandbox.Refused{Reason: theirs})
	if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
		t.Fatal(err)
	}
	if e.settle("a refused reboot", inState(lifecycle.Sleeping)); failed(e) != ours {
		t.Fatalf("events %v", e.gw.Events())
	}
	checks.set(theirs, nil)
	if err := e.svc.Wake(e.ctx, e.agent, "message", ""); err != nil {
		t.Fatal(err)
	}
	if e.settle("a refused wake", inState(lifecycle.Sleeping)); len(e.gw.Events()) != 3 || failed(e) != ours {
		t.Fatalf("events %v", e.gw.Events())
	}

	f := newForkEnv(t)
	f.kit.provider.FailNextCreateWith(&sandbox.Refused{Reason: theirs})
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, agent, "a refused fork", func(r *lifecycle.View) bool { return r.Lost })
	if lost := f.lostEvents(); len(lost) != 1 || !strings.Contains(lost[0].GetData().GetAgentSandboxLost().GetMessage(), ours) {
		t.Fatalf("lost %v", lost)
	}
}
