// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle/sandboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func cappedEnv(t *testing.T) (*kit, *env, *secretsFake) {
	k := e2bKit(t)
	k.keys = testKeys(t)
	k.e2b.SetCap(time.Hour)
	sec := &secretsFake{}
	e := newEnvWith(t, k, apiFake{secrets: sec}, withModels("https://models.example.com"))
	e.clock.mu.Lock()
	e.clock.t = time.Now().UTC().Truncate(time.Second)
	e.clock.mu.Unlock()
	return k, e, sec
}

func (e *env) advance(d time.Duration) {
	e.clock.Advance(d)
	e.kit.e2b.Advance(d)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
}

func (e *env) calls(n int) string {
	var out []string
	for _, c := range e.kit.e2b.Calls()[n:] {
		if !strings.HasPrefix(c, "run ") {
			out = append(out, c)
		}
	}
	return strings.Join(out, ",")
}

func (e *env) toRotation() *lifecycle.View {
	e.t.Helper()
	for range 5 {
		e.advance(10 * time.Minute)
	}
	r := e.record()
	end := e.kit.e2b.Box(r.SandboxID).EndAt
	if r.State != lifecycle.Awake || r.KeepaliveAt.Sub(end.Add(-5*time.Minute)).Abs() > time.Millisecond {
		e.t.Fatalf("the keepalive before the run's end %v: %+v", end, r)
	}
	return r
}

func (e *env) rebootIgnored() {
	e.t.Helper()
	calls := e.calls(0)
	if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
		e.t.Fatal(err)
	}
	e.svc.Wait()
	if r := e.record(); r.State != lifecycle.Awake || r.OpID != "" || e.calls(0) != calls || len(e.gw.Events()) != 0 {
		e.t.Fatalf("a reboot that must do nothing ran: %+v, calls %s, events %v", r, e.calls(0), eventTypes(e.gw.Events()))
	}
}

func TestRotateBeforeTheRunEnds(t *testing.T) {
	k, e, _ := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	id := r.SandboxID
	r = e.toRotation()
	if strings.Contains(e.calls(0), "pause") {
		t.Fatalf("paused before the run's end was near: %s", e.calls(0))
	}

	k.failPause.Store(true)
	e.advance(r.KeepaliveAt.Sub(e.clock.Now()) + time.Second)
	r = e.settle("a failed rotation", inState(lifecycle.Awake))
	if !r.KeepaliveAt.Equal(e.clock.Now().Add(time.Minute)) || r.ResumeOwed || k.e2b.Box(id).State != e2b.StateRunning {
		t.Fatalf("after a failed pause at %v: %+v\n%s", e.clock.Now(), r, e.logs)
	}
	k.failPause.Store(false)
	before := len(k.e2b.Calls())
	e.advance(time.Minute)
	r = e.settle("rotated", func(r *lifecycle.View) bool { return r.StartedAt.Equal(e.clock.Now()) })
	if got := e.calls(before); got != "pause "+id+",resume "+id {
		t.Fatalf("a rotation is a pause and a resume with memory: %s", got)
	}
	box := k.e2b.Box(id)
	if box.State != e2b.StateRunning || box.EndAt.Before(e.clock.Now().Add(55*time.Minute)) {
		t.Fatalf("the sandbox after the rotation: %s until %v", box.State, box.EndAt)
	}
	if r.State != lifecycle.Awake || r.ResumeOwed || r.WakeNumber != 1 || !r.StartedAt.Equal(e.clock.Now()) || !r.KeepaliveAt.Equal(e.clock.Now()) {
		t.Fatalf("the record after the rotation: %+v", r)
	}
	if evs := e.gw.Events(); len(evs) != 0 || len(e.gw.Staged()) != 1 || e.visible() != "awake" {
		t.Fatalf("a rotation is not seen: events %v, staged %v, %s", eventTypes(evs), eventTypes(e.gw.Staged()), e.visible())
	}
	rules(t, e, id, e.clock.Now())

	if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
		t.Fatal(err)
	}
	e.settle("rebooted", inState(lifecycle.Awake))
	if got := eventTypes(e.gw.Events()); len(got) != 1 || got[0] != "agent.sandbox.rebooted" || !strings.HasSuffix(e.calls(0), "pause "+id+",resume-disk "+id+",resume "+id) {
		t.Fatalf("a reboot after a rotation: events %v, calls %s", got, e.calls(0))
	}
}

func TestRotationResumeRetriedUntilDone(t *testing.T) {
	for _, step := range []string{"prepare", "ensure"} {
		t.Run(step, func(t *testing.T) {
			k, e, sec := cappedEnv(t)
			fail := func(on bool) {
				if step == "ensure" {
					k.setFailEnsure(on)
					return
				}
				var err error
				if on {
					err = errors.New("the api is restarting")
				}
				sec.fail(err)
			}
			id := e.wake(ids.New("evt")).SandboxID
			r := e.toRotation()
			fail(true)
			e.advance(r.KeepaliveAt.Sub(e.clock.Now()) + time.Second)
			r = e.settle("a failed resume", func(r *lifecycle.View) bool { return r.Failures == 1 })
			if r.State != lifecycle.Awake || !r.ResumeOwed || r.StartedAt.Equal(e.clock.Now()) || !r.KeepaliveAt.Equal(e.clock.Now().Add(time.Minute)) ||
				k.e2b.Box(id).State != e2b.StateRunning || e.visible() != "awake" {
				t.Fatalf("after the failed resume: %+v", r)
			}
			e.rebootIgnored()
			e.advance(30 * time.Second)
			if r := e.record(); r.Failures != 1 || !r.ResumeOwed {
				t.Fatalf("retried before the backoff: %+v", r)
			}

			fail(false)
			before := len(k.e2b.Calls())
			e.advance(30 * time.Second)
			r = e.settle("resumed", func(r *lifecycle.View) bool { return !r.ResumeOwed })
			if got := e.calls(before); got != "resume "+id {
				t.Fatalf("the retry is a connect to the running sandbox: %s", got)
			}
			if r.State != lifecycle.Awake || r.Failures != 0 || r.Resumes != 1 || !r.StartedAt.Equal(e.clock.Now()) || !r.KeepaliveAt.Equal(e.clock.Now()) || len(e.gw.Events()) != 0 {
				t.Fatalf("after the retry: %+v, events %v", r, eventTypes(e.gw.Events()))
			}
			rules(t, e, id, e.clock.Now())
		})
	}
}

func TestRotationWaitsForTheInstalledRelease(t *testing.T) {
	root := t.TempDir()
	server := httptest.NewServer(http.FileServer(http.Dir(root)))
	defer server.Close()
	k := e2bKit(t)
	e := newEnv(t, k)
	first := e.wake(ids.New("evt"))
	id := first.SandboxID
	k.provider.Provider.(*e2b.Provider).Releases = daemonrelease.New(server.URL, server.Client())
	k.provider.SetRunEnd(e.clock.Now().Add(time.Minute))
	before := len(k.e2b.Calls())
	e.advance(time.Second)
	k.provider.SetRunEnd(time.Time{})
	e.svc.Close()
	e.start()
	if err := e.svc.CheckInstances(e.ctx); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		e.advance(11 * time.Minute)
		if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: ids.New("evt"), Retry: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.rt.ProbeSandbox(e.ctx, &svcv1.ProbeSandboxRequest{AgentId: e.agent}); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
	}
	r := e.record()
	if got := e.calls(before); got != "pause "+id+",resume "+id || k.e2b.Box(id).State != e2b.StateRunning || e.visible() != "awake" ||
		!r.ResumeOwed || r.Failures != 1 || r.OpID != "" || r.Held != "" || r.WakeError != "" || !r.StartedAt.Equal(first.StartedAt) {
		t.Fatalf("a blocked rotation after a runtime restart: %s, %+v", got, r)
	}
	if r.ResumeError == nil || !strings.Contains(r.ResumeError.Reason, "paddockd "+releasefake.Version+" is not published") {
		t.Fatalf("the missing release was not recorded: %+v", r.ResumeError)
	}
	e.rebootIgnored()
	if due, err := e.svc.Due(e.ctx, e.clock.Now()); err != nil || slices.Contains(due, e.agent) {
		t.Fatalf("the blocker still consumes a sweep slot: %v, %v", due, err)
	}
	if awake, err := e.rt.ListAwakeSandboxes(e.ctx, &svcv1.ListAwakeSandboxesRequest{}); err != nil || len(awake.GetSandboxes()) != 0 {
		t.Fatalf("hang detection sees %v, %v", awake, err)
	}
	if logs := e.logs.String(); !strings.Contains(logs, releasefake.Version) || !strings.Contains(logs, `"alert":true`) {
		t.Fatalf("no operator alert naming the missing version: %s", logs)
	}
	before = len(k.e2b.Calls())
	for range 2 {
		st, info := wakeFailedInfo(e.list())
		if info == nil || st.Code() != codes.Unavailable || !strings.Contains(st.Message(), releasefake.Version) ||
			info.GetMetadata()[sandboxerr.RetryAtKey] != corejson.FormatTime(e.record().KeepaliveAt) {
			t.Fatalf("a request before repair: %v (%v)", st, info)
		}
	}
	if got := e.calls(before); got != "resume "+id || len(e.sandbox().Holds()) != 0 {
		t.Fatalf("a failed manual retry and a request during backoff: %s, holds %v", got, e.sandbox().Holds())
	}
	dir := filepath.Join(root, releasefake.Version)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "paddockd"), releasefake.Binary, 0o644); err != nil {
		t.Fatal(err)
	}
	before = len(k.e2b.Calls())
	e.advance(11 * time.Minute)
	if got := e.calls(before); got != "" {
		t.Fatalf("repair without an explicit request retried: %s", got)
	}
	if err := e.list(); err != nil {
		t.Fatal(err)
	}
	r = e.record()
	if got := e.calls(before); got != "resume "+id || r.ResumeOwed || r.ResumeError != nil || r.Failures != 0 || r.SandboxID != id ||
		r.WakeNumber != first.WakeNumber || r.Resumes != first.Resumes+1 || !r.StartedAt.Equal(e.clock.Now()) ||
		len(e.gw.Events()) != 0 || len(e.gw.Staged()) != 1 || k.provider.Reboots(id) != 0 {
		t.Fatalf("a resume of the same run after repair: %s, %+v, events %v", got, r, eventTypes(e.gw.Events()))
	}
}

func blockedResume(t *testing.T) *env {
	t.Helper()
	k := e2bKit(t)
	e := newEnv(t, k)
	id := e.wake(ids.New("evt")).SandboxID
	k.e2b.Expire(id)
	refused := &sandbox.Refused{Reason: "the sandbox provider answered 401 Unauthorized", Err: errors.New("private provider detail")}
	k.provider.FailResume(refused)
	e.advance(time.Second)
	if r := e.record(); !r.ResumeOwed || r.ResumeError == nil || r.ResumeError.Reason != refused.Reason {
		t.Fatalf("expected a blocker, got %+v", r.ResumeError)
	}
	st, info := wakeFailedInfo(e.list())
	if info == nil || st.Message() != refused.Reason || !strings.Contains(e.logs.String(), "private provider detail") {
		t.Fatalf("the resume's failure: %v, %s", st, e.logs)
	}
	return e
}

func TestConcurrentRequestsShareTheOwedResume(t *testing.T) {
	e := blockedResume(t)
	id := e.record().SandboxID
	before := len(e.kit.e2b.Calls())
	sets := len(e.kit.provider.Sets())
	if err := e.svc.ForkAgent(e.ctx, e.agent, ids.New("agt"), ids.New("evt"), ids.New("evt")); !errors.Is(err, lifecycle.ErrBusy) {
		t.Fatalf("a fork took a blocked source: %v", err)
	}
	if err := e.svc.SetSecrets(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.advance(time.Minute)
	if len(e.kit.provider.Sets()) != sets || e.calls(before) != "" {
		t.Fatal("renewal bypassed the resume blocker")
	}
	e.kit.provider.FailResume(nil)
	release := sync.OnceFunc(e.kit.provider.HoldResume())
	defer release()
	done := make(chan error, 1)
	go func() { done <- e.list() }()
	e.await("no retry claimed the lease", func() bool { return e.record().OpID != "" })
	op := e.record().OpID
	other, err := lifecycle.New(e.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	other.Tick(e.ctx)
	if _, err := e.rt.ListPtys(e.ctx, &svcv1.ListPtysRequest{AgentId: e.agent}); code(err) != codes.Unavailable {
		t.Fatalf("terminal lookup while resuming: %v", err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	if err := e.svc.Watch(ctx, &svcv1.WatchRequest{AgentId: e.agent, Path: "/home/user"}, func() error {
		cancel()
		if e.sandbox().Watches() != 0 {
			return errors.New("a watch reached an unready service")
		}
		return nil
	}, func(*svcv1.WatchFrame) error { return errors.New("a watch got a frame during resume") }); err != nil {
		t.Fatal(err)
	}
	if r := e.record(); r.OpID != op || !r.ResumeOwed || len(e.sandbox().Holds()) != 0 {
		t.Fatalf("another request bypassed the lease: %+v", r)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	other.Wait()
	if r := e.record(); r.ResumeOwed || r.Resumes != 1 || e.calls(before) != "resume "+id || len(e.sandbox().Holds()) != 1 {
		t.Fatalf("requests did not share a resume: %+v, %s", r, e.calls(before))
	}
}

func TestMessageRequestsOneResumeAfterBackoff(t *testing.T) {
	e := blockedResume(t)
	id := e.record().SandboxID
	before := len(e.kit.e2b.Calls())
	if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: ids.New("evt")}); err != nil {
		t.Fatal(err)
	}
	e.advance(59 * time.Second)
	if e.calls(before) != "" {
		t.Fatal("a message skipped the backoff")
	}
	e.advance(time.Second)
	e.advance(11 * time.Minute)
	if r := e.record(); r.ResumeError == nil || !r.ResumeOwed || e.calls(before) != "resume "+id {
		t.Fatalf("a new message did not permit just one attempt: %+v, %s", r, e.calls(before))
	}
	e.kit.provider.FailResume(nil)
	if r := e.wake(ids.New("evt")); r.ResumeOwed || r.WakeNumber != 1 || r.Resumes != 1 || len(e.gw.Staged()) != 1 {
		t.Fatalf("a message after repair did not finish the same resume: %+v", r)
	}
}

func TestBlockedResumeYieldsToLifecycleChanges(t *testing.T) {
	t.Run("sleep", func(t *testing.T) {
		e := blockedResume(t)
		e.kit.provider.FailPause(errors.New("no answer"))
		if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		e.advance(11 * time.Minute)
		if r := e.record(); r.State != lifecycle.Awake || r.ResumeError == nil || !r.ResumeOwed {
			t.Fatalf("a failed pause removed the blocker: %+v", r)
		}
		e.kit.provider.FailPause(nil)
		if r := e.sleep(); r.ResumeOwed || r.ResumeError != nil {
			t.Fatalf("a confirmed pause left a resume: %+v", r)
		}
	})
	t.Run("loss", func(t *testing.T) {
		e := blockedResume(t)
		e.advance(time.Minute)
		e.lose(e.record())
		if r := e.record(); r.ResumeError != nil || r.ResumeOwed || code(e.list()) != codes.FailedPrecondition {
			t.Fatalf("a proven loss still allows a resume: %+v", r)
		}
	})
	t.Run("delete takes the retry lease", func(t *testing.T) {
		e := blockedResume(t)
		e.advance(time.Minute)
		entered, gate := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		e.kit.e2b.Fail = func(op, _ string) error {
			if op == "resume" {
				close(entered)
				<-gate
			}
			return nil
		}
		if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(wait):
			t.Fatal("the retry did not reach the provider")
		}
		active := e.record()
		if active.OpID == "" || !active.ResumeOwed {
			t.Fatalf("no retry in progress: %+v", active)
		}
		if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
		if r := e.record(); r.State != lifecycle.Deleting || code(e.list()) != codes.NotFound {
			t.Fatalf("the agent is not deleted at once: %+v", r)
		}
		release()
		e.svc.Wait()
		if e.record() != nil || e.kit.e2b.Box(active.SandboxID) != nil || strings.Count(e.logs.String(), `"alert":true`) != 1 {
			t.Fatalf("stale resume overwrote deletion: %s", e.logs)
		}
	})
}

func TestUncertainResumeRetriesAutomatically(t *testing.T) {
	for _, cause := range []error{
		&sandbox.Answer{Status: http.StatusTooManyRequests, Message: "throttled"},
		errors.New("no reply"),
		fmt.Errorf("provider: %w", context.DeadlineExceeded),
	} {
		k := e2bKit(t)
		e := newEnv(t, k)
		id := e.wake(ids.New("evt")).SandboxID
		k.e2b.Expire(id)
		k.provider.FailResume(cause)
		e.advance(time.Second)
		if r := e.record(); !r.ResumeOwed || r.Failures != 1 || !r.KeepaliveAt.Equal(e.clock.Now().Add(time.Minute)) {
			t.Fatalf("backoff after %v: %+v", cause, r)
		}
		k.provider.FailResume(nil)
		before := len(k.e2b.Calls())
		e.advance(time.Minute)
		if r := e.record(); r.ResumeOwed || e.calls(before) != "resume "+id || r.Resumes != 1 {
			t.Fatalf("automatic recovery after %v: %+v", cause, r)
		}
	}
}

func TestPausedAtTheRunEndResumedByTheKeepalive(t *testing.T) {
	k, e, _ := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	creds := rules(t, e, r.SandboxID, e.clock.Now())
	k.e2b.Expire(r.SandboxID)
	if k.e2b.Box(r.SandboxID).State != e2b.StatePaused {
		t.Fatal("the fake did not pause the sandbox")
	}
	e.advance(10 * time.Minute)
	r = e.settle("resumed", func(r *lifecycle.View) bool { return r.StartedAt.Equal(e.clock.Now()) })
	if !strings.HasSuffix(e.calls(0), "resume "+r.SandboxID) || strings.Contains(e.calls(0), "resume-disk") {
		t.Fatalf("not resumed with memory: %s", e.calls(0))
	}
	if r.State != lifecycle.Awake || r.ResumeOwed || r.Resumes != 1 || !r.MissingSince.IsZero() || k.e2b.Box(r.SandboxID).State != e2b.StateRunning || len(e.gw.Events()) != 0 {
		t.Fatalf("after the resume: %+v, events %v", r, eventTypes(e.gw.Events()))
	}
	if again := rules(t, e, r.SandboxID, e.clock.Now()); maps.Equal(again, creds) {
		t.Fatal("the resume wrote no new credentials")
	}
}

func TestKeepaliveNotFoundOfARunningSandbox(t *testing.T) {
	k, e, _ := cappedEnv(t)
	e.wake(ids.New("evt"))
	notFoundOn(k, "timeout")
	e.advance(time.Second)
	r := e.settle("backed off", func(r *lifecycle.View) bool { return r.KeepaliveAt.After(e.clock.Now()) })
	if r.State != lifecycle.Awake || !r.MissingSince.IsZero() || r.ResumeOwed || !r.KeepaliveAt.Equal(e.clock.Now().Add(time.Minute)) {
		t.Fatalf("a keepalive not found of a sandbox found running: %+v", r)
	}
}

func TestPausedAtTheRunEndResumedByTheCheck(t *testing.T) {
	k, e, _ := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	notFoundOn(k, "timeout", "get", "list")
	e.advance(10 * time.Minute)
	e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
	k.e2b.Fail = nil
	k.e2b.Expire(r.SandboxID)
	e.advance(30 * time.Second)
	r = e.settle("found again", func(r *lifecycle.View) bool { return r.MissingSince.IsZero() && r.StartedAt.Equal(e.clock.Now()) })
	if r.State != lifecycle.Awake || k.e2b.Box(r.SandboxID).State != e2b.StateRunning || strings.Contains(e.calls(0), "resume-disk") || len(e.gw.Events()) != 0 {
		t.Fatalf("after the check: %+v, calls %s, events %v", r, e.calls(0), eventTypes(e.gw.Events()))
	}
}

func TestOwedResumeFinishedByTheCheck(t *testing.T) {
	k, e, sec := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	k.e2b.Expire(r.SandboxID)
	sec.fail(errors.New("the api is restarting"))
	e.advance(time.Second)
	e.settle("a failed resume", func(r *lifecycle.View) bool { return r.Failures == 1 && r.ResumeOwed })
	notFoundOn(k, "get")
	e.advance(time.Minute)
	r = e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
	if r.State != lifecycle.Awake || !r.ResumeOwed {
		t.Fatalf("a resume not found: %+v", r)
	}
	k.e2b.Fail = nil
	sec.fail(nil)
	e.advance(30 * time.Second)
	r = e.settle("found again", func(r *lifecycle.View) bool { return r.MissingSince.IsZero() && !r.ResumeOwed })
	if r.State != lifecycle.Awake || !r.StartedAt.Equal(e.clock.Now()) || len(e.gw.Events()) != 0 {
		t.Fatalf("after the check: %+v, events %v", r, eventTypes(e.gw.Events()))
	}
}

func TestRebootOfAPausedSandboxResumesIt(t *testing.T) {
	k, e, _ := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	k.e2b.Expire(r.SandboxID)
	if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
		t.Fatal(err)
	}
	r = e.settle("resumed", func(r *lifecycle.View) bool { return r.State == lifecycle.Awake && r.StartedAt.Equal(e.clock.Now()) })
	if len(e.gw.Events()) != 0 || len(r.Reboots) != 0 || r.ResumeOwed || strings.Contains(e.calls(0), "resume-disk") || k.e2b.Box(r.SandboxID).State != e2b.StateRunning {
		t.Fatalf("a paused sandbox was rebooted: %+v, calls %s, events %v", r, e.calls(0), eventTypes(e.gw.Events()))
	}
	rules(t, e, r.SandboxID, e.clock.Now())
}

func TestRebootOfAPausedSandboxWhoseResumeFails(t *testing.T) {
	k, e, sec := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	k.e2b.Expire(r.SandboxID)
	sec.fail(errors.New("the api is restarting"))
	if err := e.svc.Reboot(e.ctx, e.agent, "daemon_hung"); err != nil {
		t.Fatal(err)
	}
	r = e.settle("a failed resume", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if r.State != lifecycle.Awake || !r.ResumeOwed || len(r.Reboots) != 0 || len(e.gw.Events()) != 0 || strings.Contains(e.calls(0), "resume-disk") {
		t.Fatalf("after the failed resume: %+v, calls %s, events %v", r, e.calls(0), eventTypes(e.gw.Events()))
	}
	e.rebootIgnored()
	sec.fail(nil)
	e.advance(time.Minute)
	r = e.settle("resumed", func(r *lifecycle.View) bool { return !r.ResumeOwed })
	if r.State != lifecycle.Awake || !r.StartedAt.Equal(e.clock.Now()) || len(e.gw.Events()) != 0 || strings.Contains(e.calls(0), "resume-disk") {
		t.Fatalf("after the retry: %+v, calls %s, events %v", r, e.calls(0), eventTypes(e.gw.Events()))
	}
}

func TestRebootingRecordOwingAResumeResumes(t *testing.T) {
	k, e, _ := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	k.e2b.Expire(r.SandboxID)
	e.set(map[string]any{"hung": true, "ready": false, "op": map[string]any{"id": "op_gone", "owner": "rt_gone", "until": e.clock.Now().Add(-time.Second)}})
	e.advance(time.Second)
	r = e.settle("resumed", func(r *lifecycle.View) bool { return !r.ResumeOwed })
	if r.State != lifecycle.Awake || len(e.gw.Events()) != 0 || strings.Contains(e.calls(0), "resume-disk") || k.e2b.Box(r.SandboxID).State != e2b.StateRunning {
		t.Fatalf("a rebooting record owing a resume: %+v, calls %s, events %v", r, e.calls(0), eventTypes(e.gw.Events()))
	}
}

func TestColdBootAtAResume(t *testing.T) {
	k, e, sec := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	id := r.SandboxID
	k.e2b.Expire(id)
	k.e2b.SetGuestUnresponsive(id)
	sec.fail(errors.New("the api is restarting"))
	e.advance(time.Second)
	r = e.settle("a failed resume", func(r *lifecycle.View) bool { return r.Failures == 1 })
	evs := e.gw.Events()
	if !r.ResumeOwed || len(evs) != 0 {
		t.Fatalf("a cold boot at a resume: %+v, events %v", r, evs)
	}
	sec.fail(nil)
	e.advance(time.Minute)
	r = e.settle("resumed", func(r *lifecycle.View) bool { return !r.ResumeOwed })
	if len(e.gw.Events()) != 0 || strings.Count(e.calls(0), "resume-disk") != 1 {
		t.Fatalf("the retry: %+v, calls %s, events %v", r, e.calls(0), eventTypes(e.gw.Events()))
	}
	k.e2b.Expire(id)
	k.e2b.SetGuestUnresponsive(id)
	e.advance(time.Second)
	e.settle("resumed again", func(r *lifecycle.View) bool { return !r.ResumeOwed && r.StartedAt.Equal(e.clock.Now()) })
	if evs = e.gw.Events(); len(evs) != 0 || strings.Count(e.calls(0), "resume-disk") != 2 {
		t.Fatalf("a later cold boot: calls %s, events %v", e.calls(0), evs)
	}
}

func TestSleepEndsAnOwedResume(t *testing.T) {
	k, e, sec := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	k.e2b.Expire(r.SandboxID)
	k.e2b.SetGuestUnresponsive(r.SandboxID)
	sec.fail(errors.New("the api is restarting"))
	e.advance(time.Second)
	e.settle("a failed resume", func(r *lifecycle.View) bool { return r.Failures == 1 && r.ResumeOwed })
	r = e.sleep()
	if r.ResumeOwed {
		t.Fatalf("a sleep leaves %+v", r)
	}
	sec.fail(nil)
	r = e.wake(ids.New("evt"))
	if st := e.gw.Staged(); r.WakeNumber != 2 || r.ResumeOwed || st[len(st)-1].GetType() != "agent.sandbox.woke" {
		t.Fatalf("the wake after the sleep: %+v, staged %v", r, eventTypes(st))
	}
	if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) {
		t.Fatalf("events %v", got)
	}
}

func TestRollbackAtAResume(t *testing.T) {
	k, e, _ := cappedEnv(t)
	r := e.wake(ids.New("evt"))
	id := r.SandboxID
	e.clock.Advance(time.Minute)
	slept := e.clock.Now()
	e.sleep()
	e.wake(ids.New("evt"))
	if err := os.WriteFile(wakeFile(k.e2b.Root(id)), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	k.e2b.Expire(id)
	e.advance(time.Second)
	r = e.settle("resumed", func(r *lifecycle.View) bool { return r.StartedAt.Equal(e.clock.Now()) })
	st := e.gw.Staged()
	last := st[len(st)-1]
	if len(st) != 3 || last.GetType() != "agent.sandbox.rolled_back" || last.GetData().GetAgentSandboxRolledBack().GetSnapshotAt() != corejson.FormatTime(slept) || r.WakeNumber != 2 {
		t.Fatalf("staged %v, record %+v", eventTypes(st), r)
	}
	k.e2b.Expire(id)
	e.advance(time.Second)
	e.settle("resumed again", func(r *lifecycle.View) bool { return r.StartedAt.Equal(e.clock.Now()) })
	if st := e.gw.Staged(); len(st) != 3 {
		t.Fatalf("a resume that finds its wake number staged %v", eventTypes(st))
	}
}

func TestRotationAtTheRunEndOfEachKind(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		e := newEnv(t, k)
		tick := func(d time.Duration) {
			e.clock.Advance(d)
			e.svc.Tick(e.ctx)
			e.svc.Wait()
		}
		r := e.wake(ids.New("evt"))
		id := r.SandboxID
		start := e.clock.Now()
		k.provider.SetRunEnd(start.Add(20 * time.Minute))
		tick(10 * time.Minute)
		r = e.settle("kept alive", inState(lifecycle.Awake))
		if !r.KeepaliveAt.Equal(start.Add(15*time.Minute)) || r.StartedAt.Equal(e.clock.Now()) {
			t.Fatalf("the keepalive before the run's end: %+v", r)
		}
		tick(5 * time.Minute)
		r = e.settle("rotated", func(r *lifecycle.View) bool { return r.StartedAt.Equal(e.clock.Now()) })
		k.provider.SetRunEnd(time.Time{})
		if r.State != lifecycle.Awake || r.ResumeOwed || r.WakeNumber != 1 || !r.StartedAt.Equal(e.clock.Now()) || len(e.gw.Events()) != 0 {
			t.Fatalf("the record after the rotation: %+v, events %v\n%s", r, eventTypes(e.gw.Events()), e.logs)
		}
		if sb, err := k.provider.KeepAlive(e.ctx, id); err != nil || sb.State != sandbox.StateRunning {
			t.Fatalf("the sandbox after the rotation: %+v, %v", sb, err)
		}
		tick(time.Second)
		if r := e.settle("kept alive", inState(lifecycle.Awake)); !r.KeepaliveAt.Equal(e.clock.Now().Add(10 * time.Minute)) {
			t.Fatalf("the keepalive after the rotation: %+v", r)
		}
	})
}

// runningServices reaches a sandbox's service only while E2B runs the
// sandbox, as E2B's port proxy does.
type runningServices struct {
	e2b     *e2bfake.Fake
	service *sandboxfake.Fake
	dialed  chan struct{}
	mu      sync.Mutex
	conns   map[string]*grpc.ClientConn
}

func (p *runningServices) close() {
	for _, c := range p.conns {
		c.Close()
	}
	p.service.Close()
}

func (p *runningServices) Conn(_ context.Context, id string) (grpc.ClientConnInterface, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.conns[id]; c != nil {
		return c, nil
	}
	lis := bufconn.Listen(1 << 20)
	p.service.Serve(id, lis)
	c, err := grpc.NewClient("passthrough:///sandbox", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.Config{BaseDelay: 10 * time.Millisecond, Multiplier: 1, MaxDelay: 10 * time.Millisecond}}),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			select {
			case p.dialed <- struct{}{}:
			default:
			}
			if b := p.e2b.Box(id); b == nil || b.State != e2b.StateRunning {
				return nil, errors.New("the sandbox was not found")
			}
			return lis.DialContext(ctx)
		}))
	if err != nil {
		return nil, err
	}
	p.conns[id] = c
	return c, nil
}

func pausedSandbox(t *testing.T) (*kit, *env, *runningServices, string) {
	t.Helper()
	k := e2bKit(t)
	sv := &runningServices{e2b: k.e2b, service: sandboxfake.New(), conns: map[string]*grpc.ClientConn{}}
	t.Cleanup(sv.close)
	e := newEnvWith(t, k, apiFake{}, func(o *lifecycle.Options) {
		o.Sandboxes = sv
		o.Timings.ServiceProbe = 100 * time.Millisecond
	})
	r := e.wake(ids.New("evt"))
	id := r.SandboxID
	k.e2b.Expire(id)
	if k.e2b.Box(id).State != e2b.StatePaused {
		t.Fatal("the fake did not pause the sandbox")
	}
	return k, e, sv, id
}

func TestAccessWaitsForTheResumeStartedByItsProbe(t *testing.T) {
	k, e, sv, id := pausedSandbox(t)
	k.provider.FailResume(&sandbox.Refused{Reason: "invalid release"})
	if st, info := wakeFailedInfo(e.list()); info == nil || st.Code() != codes.Unavailable {
		t.Fatalf("access during a failed probe resume: %v (%v)", st, info)
	}
	if h := sv.service.Sandbox(id).Holds(); len(h) != 0 || !e.record().ResumeOwed {
		t.Fatalf("the operation reached an unready service: %v", h)
	}
}

func TestPausedSandboxResumedByAnOperation(t *testing.T) {
	k, e, sv, id := pausedSandbox(t)
	before := len(k.e2b.Calls())
	if _, err := e.rt.ListEntries(e.ctx, &svcv1.ListEntriesRequest{AgentId: e.agent, Path: "/home/user"}); err != nil {
		t.Fatalf("an operation on an awake sandbox E2B paused: %v\n%s", err, e.logs)
	}
	r := e.settle("resumed", func(r *lifecycle.View) bool { return r.StartedAt.Equal(e.clock.Now()) })
	if got := e.calls(before); got != "resume "+id {
		t.Fatalf("not resumed with its memory: %s", got)
	}
	if r.State != lifecycle.Awake || r.WakeNumber != 1 || r.ResumeOwed || !r.MissingSince.IsZero() || k.e2b.Box(id).State != e2b.StateRunning || len(e.gw.Events()) != 0 {
		t.Fatalf("after the resume: %+v, events %v", r, eventTypes(e.gw.Events()))
	}
	if h := sv.service.Sandbox(id).Holds(); !slices.Equal(h, []string{"file ListEntries"}) {
		t.Fatalf("holds %v", h)
	}
}
