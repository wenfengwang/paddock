// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle/sandboxfake"
)

func (e *env) sleepAll() <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.SleepAll(e.ctx)
		done <- err
	}()
	return done
}

func (e *env) finished(desc string, done <-chan error) error {
	e.t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(wait):
		e.t.Fatalf("%s did not finish: %+v\n%s", desc, e.record(), e.logs)
		return nil
	}
}

func (e *env) refusedAtOnce(desc string) {
	e.t.Helper()
	start := time.Now()
	if err := e.list(); status.Code(err) != codes.Unavailable || time.Since(start) > wait/2 {
		e.t.Fatalf("%s: %v after %v", desc, err, time.Since(start))
	}
}

func (e *env) asleepUntilTheNextStart(trigger, cause string) {
	t := e.t
	t.Helper()
	e.svc.Wait()
	if r := e.record(); r.State != lifecycle.Sleeping || r.OpID != "" || r.WakeTrigger != trigger || r.WakeCause != cause {
		t.Fatalf("the record while the runtime stops: %+v", r)
	}
	if st := e.gw.Staged(); len(st) != 1 {
		t.Fatalf("the sandbox woke while the runtime stops: %v", st)
	}
	e.redeploy(func(*lifecycle.Options) {})
	e.svc.Tick(e.ctx)
	e.settle("the first tick of the next start", inState(lifecycle.Awake))
	if st := e.gw.Staged(); len(st) != 2 || st[1].GetData().GetAgentSandboxWoke().GetTrigger() != trigger || st[1].GetCause() != cause {
		t.Fatalf("the next start staged %v", st)
	}
}

func TestAWakeAskedForAfterSleepAllWaitsForTheNextStart(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		if err := e.finished("SleepAll", e.sleepAll()); err != nil {
			t.Fatal(err)
		}
		e.refusedAtOnce("a file operation while the runtime stops")
		cause := ids.New("evt")
		for _, c := range []string{cause, ids.New("evt")} {
			if err := e.svc.Wake(e.ctx, e.agent, "inbox", c); err != nil {
				t.Fatal(err)
			}
		}
		e.asleepUntilTheNextStart("inbox", cause)
	})
}

func TestAWakeAskedForWhileSleepAllPausesWaitsForTheNextStart(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	k.pauseGate = make(chan struct{})
	goOn := sync.OnceFunc(func() { close(k.pauseGate) })
	defer goOn()
	slept := e.sleepAll()
	<-k.paused
	e.refusedAtOnce("a file operation during the pause")
	cause := ids.New("evt")
	if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
		t.Fatal(err)
	}
	goOn()
	if err := e.finished("SleepAll", slept); err != nil {
		t.Fatal(err)
	}
	e.asleepUntilTheNextStart("message", cause)
}

// duringSleepAll runs f when SleepAll has begun and has not come to the agent's sandbox: it waits for another agent's wake.
func (e *env) duringSleepAll(f func()) {
	t := e.t
	t.Helper()
	agent := e.agent
	e.agent = ids.New("agt")
	e.gw.staging, e.gw.stageGate = make(chan struct{}, 1), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(e.gw.stageGate) })
	defer goOn()
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	<-e.gw.staging
	e.agent = agent
	slept := e.sleepAll()
	e.await("a file operation is refused because the runtime stops", func() bool {
		return status.Convert(e.list()).Message() == lifecycle.ErrStopping.Error()
	})
	f()
	goOn()
	if err := e.finished("SleepAll", slept); err != nil {
		t.Fatal(err)
	}
}

func TestAnAwakeSandboxTakesNoCallOnceSleepAllBegins(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.wake(ids.New("evt"))
	if err := e.list(); err != nil {
		t.Fatal(err)
	}
	e.duringSleepAll(func() {
		e.refusedAtOnce("a file operation while SleepAll waits for another agent's wake")
		if r := e.record(); r.State != lifecycle.Awake {
			t.Fatalf("the sandbox does not wait for the other agent's wake: %+v", r)
		}
	})
	if r := e.record(); r.State != lifecycle.Sleeping {
		t.Fatalf("after SleepAll: %+v", r)
	}
}

func TestOnceSleepAllBeginsOnlyItsPausesDo(t *testing.T) {
	requester := &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
	for _, c := range []struct {
		name    string
		before  func(e *env)
		ask     func(e *env) error
		refused bool
		lost    bool
	}{
		{name: "a reboot", refused: true, ask: func(e *env) error { return e.svc.Reboot(e.ctx, e.agent, "daemon_hung") }},
		{name: "a check", ask: func(e *env) error {
			_, err := e.rt.ProbeSandbox(e.ctx, &svcv1.ProbeSandboxRequest{AgentId: e.agent})
			return err
		}},
		{name: "a sleep the gateway asks for", refused: true, ask: func(e *env) error { return e.svc.Sleep(e.ctx, e.agent) }},
		{name: "a change of secrets", ask: func(e *env) error { return e.svc.SetSecrets(e.ctx, e.agent) }},
		{name: "a fork", refused: true, ask: func(e *env) error {
			return e.svc.ForkAgent(e.ctx, e.agent, ids.New("agt"), ids.New("evt"), ids.New("evt"))
		}},
		{name: "a message for a sandbox whose resume is blocked", before: func(e *env) {
			e.set(map[string]any{"ready": false, "blocked": true, "problem": "the sandbox provider refused access", "at": e.clock.Now().Add(time.Second)})
		}, ask: func(e *env) error {
			e.clock.Advance(time.Second)
			return e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt"))
		}},
		{name: "a recreate", refused: true, lost: true, before: func(e *env) { e.lose(e.sleep()) }, ask: func(e *env) error {
			return e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), requester)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := e2bKit(t)
			e := newEnv(t, k)
			id := e.wake(ids.New("evt")).SandboxID
			if c.before != nil {
				c.before(e)
			}
			var mu sync.Mutex
			var calls []string
			hook := k.e2b.Fail
			k.e2b.Fail = func(op, box string) error {
				if box == id {
					mu.Lock()
					calls = append(calls, op)
					mu.Unlock()
				}
				return hook(op, box)
			}
			e.duringSleepAll(func() {
				if err := c.ask(e); (err != nil) != c.refused || c.refused && !errors.Is(err, lifecycle.ErrStopping) {
					t.Fatalf("%s: %v", c.name, err)
				}
			})
			e.svc.Wait()
			if r := e.record(); r.State != lifecycle.Sleeping || r.Lost != c.lost || r.OpID != "" {
				t.Fatalf("%s: after SleepAll %+v", c.name, r)
			}
			want := []string{"run", "pause"}
			if c.lost {
				want = nil
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(calls, want) {
				t.Fatalf("%s: the provider was called for %v, not %v", c.name, calls, want)
			}
		})
	}
}

func TestADeletionBeginsDuringSleepAll(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.wake(ids.New("evt"))
	e.duringSleepAll(func() {
		if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
	})
	e.gone("deleted during SleepAll")
}

func TestSleepAllWaitsForARecreate(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.wake(ids.New("evt"))
	e.lose(e.sleep())
	reached, goOn := make(chan struct{}), make(chan struct{})
	e.gw.appended = func(ev *svcv1.SandboxEvent) {
		if ev.GetType() == "agent.sandbox.recreated" {
			close(reached)
			<-goOn
		}
	}
	recreated := make(chan error, 1)
	go func() {
		recreated <- e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}})
	}()
	<-reached
	slept := e.sleepAll()
	e.await("SleepAll has begun", func() bool { return status.Convert(e.list()).Message() == lifecycle.ErrStopping.Error() })
	close(goOn)
	if err := e.finished("the recreate", recreated); err != nil {
		t.Fatal(err)
	}
	if err := e.finished("SleepAll", slept); err != nil {
		t.Fatal(err)
	}
	if r := e.record(); r.State != lifecycle.Sleeping || r.Lost || r.OpID != "" {
		t.Fatalf("a sandbox that was being recreated, after SleepAll: %+v", r)
	}
}

func TestSleepAllSaysWhatItLeaves(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.wake(ids.New("evt"))
	e.kit.provider.FailPause(errors.New("no answer"))
	if n, err := e.svc.SleepAll(e.ctx); n != 0 || err != nil {
		t.Fatalf("SleepAll = %d, %v", n, err)
	}
	if !strings.Contains(e.logs.String(), `"count":1,"left":["`+e.agent+` awake"]`) {
		t.Fatalf("the log does not say that a sandbox is left awake:\n%s", e.logs)
	}
}

func TestAWakeAskedOfAClosedRuntimeIsForTheNext(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.svc.Close()
	cause := ids.New("evt")
	if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
		t.Fatal(err)
	}
	e.redeploy(func(*lifecycle.Options) {})
	e.svc.Tick(e.ctx)
	e.settle("the first tick of the next runtime", inState(lifecycle.Awake))
	if st := e.gw.Staged(); len(st) != 1 || st[0].GetCause() != cause {
		t.Fatalf("the next runtime staged %v", st)
	}
}

func TestAMessageDuringSleepAllEndsAHoldAtTheNextStart(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	if err := e.finished("SleepAll", e.sleepAll()); err != nil {
		t.Fatal(err)
	}
	e.set(map[string]any{"held": lifecycle.HeldDaemonHung, "problem": "the daemon stayed hung"})
	cause := ids.New("evt")
	if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
		t.Fatal(err)
	}
	e.asleepUntilTheNextStart("message", cause)
}

func TestSleepAllSeesAWakeThatBeganJustBefore(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	for i := range 60 {
		asked := make(chan error, 1)
		go func() { asked <- e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")) }()
		time.Sleep(time.Duration(i%30) * 100 * time.Microsecond)
		if err := e.finished("SleepAll", e.sleepAll()); err != nil {
			t.Fatal(err)
		}
		if err := <-asked; err != nil {
			t.Fatal(err)
		}
		if r := e.record(); r.State != lifecycle.Sleeping || r.OpID != "" {
			t.Fatalf("a wake asked for %d00 µs before SleepAll goes on after it: %+v", i%30, r)
		}
		e.redeploy(func(*lifecycle.Options) {})
	}
}

func TestSleepAllEndsWhatWaitsForASandbox(t *testing.T) {
	t.Run("for its wake", func(t *testing.T) {
		e := newEnv(t, e2bKit(t))
		e.gw.staging, e.gw.stageGate = make(chan struct{}, 1), make(chan struct{})
		goOn := sync.OnceFunc(func() { close(e.gw.stageGate) })
		defer goOn()
		listed := make(chan error, 1)
		go func() { listed <- e.list() }()
		<-e.gw.staging
		slept := e.sleepAll()
		if err := e.finished("the file operation", listed); status.Code(err) != codes.Unavailable {
			t.Fatalf("a file operation that waits for a wake: %v", err)
		}
		select {
		case err := <-slept:
			t.Fatalf("SleepAll returned during the wake: %v", err)
		default:
		}
		goOn()
		if err := e.finished("SleepAll", slept); err != nil || e.record().State != lifecycle.Sleeping {
			t.Fatalf("SleepAll = %v, record %+v", err, e.record())
		}
	})
	t.Run("for its service", func(t *testing.T) {
		k := e2bKit(t)
		sv := &runningServices{e2b: k.e2b, service: sandboxfake.New(), conns: map[string]*grpc.ClientConn{}, dialed: make(chan struct{}, 1)}
		t.Cleanup(sv.close)
		e := newEnvWith(t, k, apiFake{}, func(o *lifecycle.Options) {
			o.Sandboxes = sv
			o.Timings.ServiceProbe = time.Hour
		})
		k.e2b.Expire(e.wake(ids.New("evt")).SandboxID)
		listed := make(chan error, 1)
		go func() { listed <- e.list() }()
		<-sv.dialed
		if err := e.finished("SleepAll", e.sleepAll()); err != nil {
			t.Fatal(err)
		}
		if err := e.finished("the file operation", listed); status.Code(err) != codes.Unavailable {
			t.Fatalf("a file operation that waits for the sandbox's service: %v", err)
		}
	})
}
