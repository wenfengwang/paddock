// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func (e *env) assertPaused(id string) {
	e.t.Helper()
	if e.kit.provider.Running(id) {
		e.t.Fatalf("sandbox %s still runs", id)
	}
	if e.kit.e2b == nil {
		return
	}
	sb, err := e.kit.provider.KeepAlive(e.ctx, id)
	if err != nil || sb.State != sandbox.StatePaused {
		e.t.Fatalf("E2B sandbox %s: %+v, %v", id, sb, err)
	}
}

func TestFailedWakePausesTheSandbox(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		k.setFailEnsure(true)
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		r := e.settle("failed fresh wake", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.State != lifecycle.Sleeping || r.PauseOwed || r.WakeError != "" || r.SandboxID == "" {
			t.Fatalf("a failed fresh wake: %+v", r)
		}
		e.assertPaused(r.SandboxID)
		k.setFailEnsure(false)
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		e.settle("wake after the backoff", inState(lifecycle.Awake))
		e.sleep()

		k.provider.FailResume(errors.New("download paddockd 0.1.6: status 503"))
		if err := e.svc.Wake(e.ctx, e.agent, "exec", ""); err != nil {
			t.Fatal(err)
		}
		r = e.settle("failed resume", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.State != lifecycle.Sleeping || r.PauseOwed || r.WakeError != "" || e.visible() != "sleeping" {
			t.Fatalf("a wake that failed after the resume: %+v shows %s", r, e.visible())
		}
		e.assertPaused(r.SandboxID)
	})
}

func TestACreateThatIsAnswered404(t *testing.T) {
	const tries = 4
	for _, mk := range []func(t *testing.T) *kit{e2bKit, instaboxKit} {
		k, left := mk(t), tries
		t.Run(k.name, func(t *testing.T) {
			gone := func(creates bool) *sandbox.Answer {
				if !creates || left == 0 {
					return nil
				}
				left--
				return &sandbox.Answer{Status: http.StatusNotFound, Code: "not_found", Message: "template not found"}
			}
			if k.e2b != nil {
				k.e2b.Fail = func(op, _ string) error {
					if a := gone(op == "create"); a != nil {
						return a
					}
					return nil
				}
			} else {
				k.instabox.Fail = func(r *http.Request) *sandbox.Answer {
					return gone(r.Method == http.MethodPost && r.URL.Path == "/v1/machines")
				}
			}
			e := newEnv(t, k)
			if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= tries; i++ {
				r := e.settle("a create without its template", func(r *lifecycle.View) bool { return r.Failures == i })
				if r.State != lifecycle.Sleeping || !r.MissingSince.IsZero() || !r.RetryAt.After(e.clock.Now()) || r.SandboxID != "" {
					t.Fatalf("try %d: %+v", i, r)
				}
				e.clock.Advance(r.RetryAt.Sub(e.clock.Now()))
				e.svc.Tick(e.ctx)
				e.svc.Wait()
			}
			if r := e.settle("the template is back", inState(lifecycle.Awake)); r.Failures != 0 || !k.provider.Running(r.SandboxID) {
				t.Fatalf("after the template came back: %+v", r)
			}
			if got := eventTypes(append(e.gw.Events(), e.gw.Staged()...)); len(got) != 1 || got[0] != "agent.sandbox.woke" {
				t.Fatalf("the log was told %v", got)
			}
		})
	}
}

func TestTransientWakeFailureBacksOff(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		e.sleep()
		k.provider.FailResume(&sandbox.Answer{Status: http.StatusTooManyRequests, Message: "rate limited"})
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		r := e.settle("first failure", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.WakeError != "" || r.RetryAt.Sub(e.clock.Now()) != time.Minute {
			t.Fatalf("a transient failure: %+v", r)
		}
		e.svc.Tick(e.ctx)
		if r := e.settle("within the backoff", inState(lifecycle.Sleeping)); r.Failures != 1 {
			t.Fatalf("retried within the backoff: %+v", r)
		}
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		r = e.settle("second failure", func(r *lifecycle.View) bool { return r.Failures == 2 })
		if r.RetryAt.Sub(e.clock.Now()) != 2*time.Minute {
			t.Fatalf("the second backoff: %+v", r)
		}
		e.assertPaused(r.SandboxID)
		k.provider.FailResume(nil)
		e.clock.Advance(2*time.Minute + time.Second)
		e.svc.Tick(e.ctx)
		e.settle("wake after the backoff", inState(lifecycle.Awake))
	})
}

func TestPermanentWakeFailureIsNotRetried(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		e.sleep()
		k.provider.FailResume(&sandbox.Refused{Reason: "paddockd 0.1.3-00d35dc78261 is not published"})
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		r := e.settle("permanent failure", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.State != lifecycle.Sleeping || r.WakeError == "" || r.WakeTrigger != "message" {
			t.Fatalf("a permanent failure: %+v", r)
		}
		e.assertPaused(r.SandboxID)
		for range 3 {
			e.clock.Advance(11 * time.Minute)
			e.svc.Tick(e.ctx)
			if r := e.settle("no retry", inState(lifecycle.Sleeping)); r.Failures != 1 {
				t.Fatalf("a permanent failure was retried: %+v", r)
			}
		}
		if err := e.svc.Wake(e.ctx, e.agent, "exec", ""); err != nil {
			t.Fatal(err)
		}
		r = e.settle("a wake asked again", func(r *lifecycle.View) bool { return r.Failures == 2 })
		e.assertPaused(r.SandboxID)
		if err := e.svc.Wake(e.ctx, e.agent, "exec", ""); err != nil {
			t.Fatal(err)
		}
		if r := e.settle("within the backoff", inState(lifecycle.Sleeping)); r.Failures != 2 {
			t.Fatalf("a wake asked within the backoff ran: %+v", r)
		}
		k.provider.FailResume(nil)
		e.clock.Advance(2*time.Minute + time.Second)
		if err := e.svc.Wake(e.ctx, e.agent, "exec", ""); err != nil {
			t.Fatal(err)
		}
		r = e.settle("wake once fixed", inState(lifecycle.Awake))
		if r.WakeError != "" || r.Failures != 0 {
			t.Fatalf("after the wake: %+v", r)
		}
	})
}

func TestAFileRequestWhileAFailedWakeIsPaused(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	e.sleep()
	<-k.paused
	k.provider.FailResume(&sandbox.Refused{Reason: "invalid release"})
	k.pauseGate = make(chan struct{})
	ask := func() {
		t.Helper()
		if err := e.svc.Wake(e.ctx, e.agent, "file", ""); err != nil {
			t.Fatal(err)
		}
	}
	ask()
	<-k.paused
	ask()
	close(k.pauseGate)
	e.svc.Wait()
	e.clock.Advance(11 * time.Minute)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if r := e.record(); r.State != lifecycle.Sleeping || r.Failures != 1 || r.WakeError == "" {
		t.Fatalf("a request during the pause had the wake tried again: %+v", r)
	}
}

func TestWakeSweepDoesNotRetryAPermanentFailure(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	e.sleep()
	k.provider.FailResume(&sandbox.Refused{Reason: "invalid release"})
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if _, info := wakeFailedInfo(e.list()); info == nil {
		t.Fatal("a file request within backoff did not fail immediately")
	}
	for range 3 {
		e.clock.Advance(11 * time.Minute)
		if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: ids.New("evt"), Retry: true}); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		if r := e.record(); r.State != lifecycle.Sleeping || r.Failures != 1 || r.WakeError == "" {
			t.Fatalf("a sweep retried the wake: %+v", r)
		}
	}
	k.provider.FailResume(nil)
	e.wake(ids.New("evt"))
}

func TestNewMessageDuringFailedWakeBackoff(t *testing.T) {
	for _, pausing := range []bool{false, true} {
		k := e2bKit(t)
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		e.sleep()
		k.provider.FailResume(&sandbox.Refused{Reason: "invalid release"})
		if pausing {
			k.provider.FailPause(errors.New("no answer"))
		}
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		k.provider.FailResume(nil)
		cause := ids.New("evt")
		if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
			t.Fatal(err)
		}
		if pausing {
			k.provider.FailPause(nil)
			e.clock.Advance(time.Minute)
			e.svc.Tick(e.ctx)
		}
		e.svc.Wait()
		if r := e.record(); r.State != lifecycle.Sleeping || r.Failures != 1 || !r.RetryAt.After(e.clock.Now()) {
			t.Fatalf("the new message skipped the backoff: %+v", r)
		}
		e.clock.Advance(time.Minute)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		staged := e.gw.Staged()
		if r := e.record(); r.State != lifecycle.Awake || r.WakeError != "" || staged[len(staged)-1].GetCause() != cause {
			t.Fatalf("the new message never woke the sandbox: %+v, %v", r, staged)
		}
	}
}

func TestFailedPauseAfterAFailedWakeIsRetried(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		e.sleep()
		k.provider.FailResume(errors.New("release check failed"))
		k.provider.FailPause(errors.New("pause refused"))
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		r := e.settle("failed pause", func(r *lifecycle.View) bool { return r.Failures == 1 })
		if r.State != lifecycle.Waking || !r.PauseOwed || !k.provider.Running(r.SandboxID) || e.visible() != "sleeping" {
			t.Fatalf("a failed pause after a failed wake: %+v shows %s", r, e.visible())
		}
		if err := e.svc.Wake(e.ctx, e.agent, "exec", ""); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick(e.ctx)
		if r := e.settle("within the pause backoff", inState(lifecycle.Waking)); !r.PauseOwed || r.Failures != 1 {
			t.Fatalf("within the pause backoff: %+v", r)
		}
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		if r := e.settle("pause retried and failed", inState(lifecycle.Waking)); !r.PauseOwed || r.Failures != 1 || !r.RetryAt.After(e.clock.Now()) {
			t.Fatalf("the second failed pause: %+v", r)
		}
		k.provider.FailPause(nil)
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		r = e.settle("paused", inState(lifecycle.Sleeping))
		if r.PauseOwed || r.Failures != 1 {
			t.Fatalf("after the pause: %+v", r)
		}
		e.assertPaused(r.SandboxID)
		k.provider.FailResume(nil)
		e.clock.Advance(61 * time.Second)
		e.svc.Tick(e.ctx)
		e.settle("wake after the backoff", inState(lifecycle.Awake))
	})
}
