// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func (k *kit) failList(fail *atomic.Bool) {
	prev := k.e2b.Fail
	k.e2b.Fail = func(op, id string) error {
		if op == "list" && fail.Load() {
			return errors.New("dial tcp 203.0.113.9:443: i/o timeout")
		}
		return prev(op, id)
	}
}

func (e *env) gone(desc string) {
	e.t.Helper()
	deadline := time.Now().Add(wait)
	for e.record() != nil {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s: the record is left: %+v", desc, e.record())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *env) purged() []string {
	e.gw.mu.Lock()
	defer e.gw.mu.Unlock()
	return slices.Clone(e.gw.purged)
}

func TestDeleteReturnsAndRetriesWithBackoff(t *testing.T) {
	k := e2bKit(t)
	var down atomic.Bool
	k.failList(&down)
	e := newEnv(t, k)
	r := e.wake(ids.New("evt"))
	down.Store(true)
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	for n, backoff := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		failed := e.settle("a failed delete", func(r *lifecycle.View) bool { return r.Failures == n+1 })
		if failed.State != lifecycle.Deleting || !strings.Contains(failed.DeleteError, "i/o timeout") ||
			!failed.RetryAt.Equal(e.clock.Now().Add(backoff)) {
			t.Fatalf("failure %d: %+v", n+1, failed)
		}
		if n < 2 {
			e.clock.Advance(backoff)
			e.svc.Tick(e.ctx)
		}
	}
	if logs := e.logs.String(); !strings.Contains(logs, `"failures":3,`) || !strings.Contains(logs, `"alert":true`) {
		t.Fatalf("no alert after three failures: %s", logs)
	}
	if got := e.purged(); !slices.Equal(got, []string{e.agent, e.agent, e.agent}) {
		t.Fatalf("purges %v: the log is purged before the provider answers", got)
	}
	if e.visible() != "" {
		t.Fatalf("the deleted agent's sandbox is visible: %q", e.visible())
	}

	down.Store(false)
	e.clock.Advance(4 * time.Minute)
	e.svc.Tick(e.ctx)
	e.gone("the delete once the provider answers")
	if _, err := k.provider.KeepAlive(e.ctx, r.SandboxID); err == nil {
		t.Fatal("the sandbox is still there")
	}
}

func TestDeleteWaitsForAProviderChange(t *testing.T) {
	e, inst, accounts := accountsEnv(t)
	k := accounts[configA]
	id := e.wake(ids.New("evt")).SandboxID
	k.e2b.Fail = func(op, _ string) error {
		if op == "list" {
			return &sandbox.Answer{Status: 401, Message: "refused credential"}
		}
		return nil
	}
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if r := e.record(); r.State != lifecycle.Deleting || !r.RetryAt.IsZero() || r.DeleteError == "" || r.OpID != "" || e.visible() != "" {
		t.Fatalf("a rejected delete: %+v", r)
	}
	if logs := e.logs.String(); !strings.Contains(logs, `"alert":true`) || !strings.Contains(logs, "requires a change") {
		t.Fatalf("no operator alert: %s", logs)
	}
	if err := e.svc.CheckInstances(e.ctx); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.clock.Advance(24 * time.Hour)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
	}
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); !errors.Is(err, lifecycle.ErrNotFound) {
		t.Fatalf("a deleted agent woke: %v", err)
	}
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	res, err := e.rt.GetProviderSandboxes(e.ctx, &svcv1.GetProviderSandboxesRequest{SandboxProviders: []string{"sbp_1"}})
	orphans := res.GetSandboxes()
	if err != nil || len(orphans) != 1 || !orphans[0].GetDeleting() || orphans[0].GetDeleteError() != e.record().DeleteError || len(e.purged()) != 1 {
		t.Fatalf("orphans %v, purges %v, error %v", orphans, e.purged(), err)
	}
	k.e2b.Fail = nil
	if _, err := k.provider.KeepAlive(e.ctx, id); err != nil {
		t.Fatalf("the provider's sandbox was lost: %v", err)
	}
	e.change(inst, configA)
	e.gone("the repaired provider")
}

func TestDeleteBacksOffOnUncertainResults(t *testing.T) {
	for _, cause := range []error{fmt.Errorf("provider: %w", context.DeadlineExceeded), errors.New("unable to authenticate"),
		&sandbox.Answer{Status: http.StatusTooManyRequests, Message: "slow down"}} {
		k := e2bKit(t)
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		k.provider.FailKill(cause)
		if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		if err := e.svc.CheckInstances(e.ctx); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		if r := e.record(); r.Failures != 1 || !r.RetryAt.Equal(e.clock.Now().Add(time.Minute)) {
			t.Fatalf("a delete with %v: %+v", cause, r)
		}
		k.provider.FailKill(nil)
		e.clock.Advance(time.Minute)
		e.svc.Tick(e.ctx)
		e.gone("after the uncertain delete")
	}
}

func (e *env) duringRejectedDelete(k *kit, f func()) {
	e.t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var called atomic.Bool
	k.e2b.Fail = func(op, _ string) error {
		if op == "list" && !called.Swap(true) {
			close(entered)
			<-release
			return &sandbox.Answer{Status: 403}
		}
		return nil
	}
	defer close(release)
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		e.t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(wait):
		e.t.Fatal("cleanup never reached the provider")
	}
	f()
	if r := e.record(); r == nil || r.OpID == "" || len(e.purged()) != 1 {
		e.t.Fatalf("another cleanup took a live lease: %+v", r)
	}
}

func TestProviderChangeDuringDeleteSurvivesTheOldFailure(t *testing.T) {
	for _, removed := range []bool{false, true} {
		e, inst, accounts := accountsEnv(t)
		e.wake(ids.New("evt"))
		peer, err := lifecycle.New(e.opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(peer.Close)
		e.duringRejectedDelete(accounts[configA], func() {
			if removed {
				inst.remove("sbp_1")
			}
			if err := peer.ProviderChanged(e.ctx, "sbp_1"); err != nil {
				t.Fatal(err)
			}
			peer.Tick(e.ctx)
		})
		e.svc.Wait()
		if r := e.record(); r != nil {
			t.Fatalf("cleanup missed the change: %+v", r)
		}
		if left := e.sandboxesOn(accounts[configA]); (len(left) == 1) != removed {
			t.Fatalf("removed=%t, sandboxes left %v", removed, left)
		}
	}
}

func TestDeploymentStartRetriesBlockedCleanup(t *testing.T) {
	for _, removed := range []bool{false, true} {
		k := e2bKit(t)
		e := newEnv(t, k)
		e.wake(ids.New("evt"))
		k.provider.FailKill(&sandbox.Refused{Reason: "blocked"})
		if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		e.clock.Advance(time.Hour)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		if r := e.record(); !r.RetryAt.IsZero() || len(e.purged()) != 1 {
			t.Fatalf("scheduled despite a block: %+v", r)
		}
		k.provider.FailKill(nil)
		e.redeploy(func(o *lifecycle.Options) {
			if removed {
				o.Deployment = nil
			}
		})
		if err := e.svc.CheckInstances(e.ctx); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		if r := e.record(); r != nil || len(e.purged()) != 2 {
			t.Fatalf("the deployment did not retry exactly once: %+v, purges %v", r, e.purged())
		}
		if left := e.sandboxesOn(k); (len(left) == 1) != removed {
			t.Fatalf("removed=%t, sandboxes left %v", removed, left)
		}
	}
}

func TestDeploymentStartKeepsTheBackoffOfACleanup(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	k.provider.FailKill(errors.New("no answer"))
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	k.provider.FailKill(nil)
	e.redeploy(func(*lifecycle.Options) {})
	if err := e.svc.CheckInstances(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if r := e.record(); r == nil || r.Failures != 1 || !r.RetryAt.Equal(e.clock.Now().Add(time.Minute)) {
		t.Fatalf("the start did not leave the cleanup to its backoff: %+v", r)
	}
	e.clock.Advance(time.Minute)
	e.svc.Tick(e.ctx)
	e.gone("the cleanup after its backoff")
}

func TestDeploymentStartDoesNotWaitForTheOldCleanup(t *testing.T) {
	k := e2bKit(t)
	e := newEnv(t, k)
	e.wake(ids.New("evt"))
	peer, err := lifecycle.New(e.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	e.duringRejectedDelete(k, func() {
		ctx, cancel := context.WithTimeout(e.ctx, wait)
		defer cancel()
		if err := peer.CheckInstances(ctx); err != nil {
			t.Fatalf("startup waited on the old lease: %v", err)
		}
	})
	e.svc.Wait()
	peer.Wait()
	if r := e.record(); r != nil || len(e.purged()) != 2 {
		t.Fatalf("the new process missed a concurrent rejection: %+v, purges %v", r, e.purged())
	}
}

func TestExpiredDeleteLeaseIsReclaimedWithoutARetryTime(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	e.wake(ids.New("evt"))
	e.set(map[string]any{"deleted": true, "op": map[string]any{"id": "stale", "until": e.clock.Now().Add(-time.Second)}})
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if r := e.record(); r != nil || len(e.purged()) != 1 {
		t.Fatalf("cleanup did not reclaim the lease: %+v", r)
	}
}

func TestARequestThatComesAfterTheAgentIsGone(t *testing.T) {
	k, api := e2bKit(t), apiFake{deleted: &sync.Map{}}
	e := newEnvWith(t, k, api)
	e.wake(ids.New("evt"))
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.gone("the delete")
	api.deleted.Store(e.agent, true)
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	e.gone("a message that came late")
	if err := e.list(); status.Code(err) != codes.NotFound {
		t.Fatalf("a file request that came late: %v", err)
	}
	e.gone("a file request that came late")
	if err := e.svc.ForkAgent(e.ctx, e.agent, ids.New("agt"), ids.New("evt"), ids.New("evt")); status.Code(err) != codes.NotFound {
		t.Fatalf("a fork that came late: %v", err)
	}
	e.gone("a fork that came late")
	if n := len(k.e2b.Boxes()); n != 0 || len(e.gw.Staged()) != 1 || strings.Contains(e.logs.String(), `"alert":true`) {
		t.Fatalf("%d sandboxes, the wakes %v, the log\n%s", n, eventTypes(e.gw.Staged()), e.logs)
	}
}

func TestDeleteOfAnInstanceGone(t *testing.T) {
	e, inst, accounts := accountsEnv(t)
	var down atomic.Bool
	accounts[configA].failList(&down)
	e.wake(ids.New("evt"))
	e.sleep()
	down.Store(true)
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	failed := e.settle("a failed delete", func(r *lifecycle.View) bool { return r.Failures == 1 })
	res, err := e.rt.GetProviderSandboxes(e.ctx, &svcv1.GetProviderSandboxesRequest{SandboxProviders: []string{"sbp_1"}})
	if err != nil {
		t.Fatal(err)
	}
	if sbs := res.GetSandboxes(); len(sbs) != 1 || sbs[0].GetAgentId() != e.agent || !sbs[0].GetDeleting() ||
		sbs[0].GetDeleteError() != failed.DeleteError {
		t.Fatalf("the instance's records: %v", sbs)
	}

	e.change(inst, configA)
	e.settle("the retried delete", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if n := len(e.purged()); n != 2 {
		t.Fatalf("a change does not retry the delete at once: %d attempts", n)
	}

	inst.remove("sbp_1")
	if err := e.svc.CheckInstances(e.ctx); err != nil {
		t.Fatalf("a deleted agent's record on a deleted instance stops the start: %v", err)
	}
	if _, err := e.rt.SandboxProviderChanged(e.ctx, &svcv1.SandboxProviderChangedRequest{SandboxProvider: "sbp_1"}); err != nil {
		t.Fatal(err)
	}
	e.svc.Tick(e.ctx)
	e.gone("the delete on a deleted instance")
	e.svc.Wait()
	if !strings.Contains(e.logs.String(), "its sandbox provider is gone") {
		t.Fatalf("the ops log does not say the sandbox is left: %s", e.logs.String())
	}
	down.Store(false)
	if on := e.sandboxesOn(accounts[configA]); len(on) != 1 {
		t.Fatalf("the sandbox left on the deleted instance: %v", on)
	}
}

func TestDeleteOfALostSandboxIsRetried(t *testing.T) {
	e, inst, accounts := accountsEnv(t)
	e.wake(ids.New("evt"))
	e.sleep()
	e.change(inst, configB)
	e.proveLost()
	var down atomic.Bool
	accounts[configB].failList(&down)
	down.Store(true)
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.settle("a failed delete", func(r *lifecycle.View) bool { return r.Failures == 1 && r.Lost })
	down.Store(false)
	e.clock.Advance(time.Minute)
	e.svc.Tick(e.ctx)
	e.gone("the retried delete of a lost sandbox")
}

func TestARecordThatADeletionTakesUnderAnUpdate(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	ctx, stop := context.WithCancel(e.ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for ctx.Err() == nil {
			e.pool.Exec(ctx, `INSERT INTO runtime_sandboxes (agent_id, record) VALUES ($1, '{}') ON CONFLICT DO NOTHING`, e.agent)
			e.pool.Exec(ctx, `DELETE FROM runtime_sandboxes WHERE agent_id = $1`, e.agent)
		}
	}()
	for range 1000 {
		if err := e.svc.Sleep(e.ctx, e.agent); !errors.Is(err, lifecycle.ErrNotAwake) {
			t.Error(err)
			break
		}
	}
	stop()
	<-stopped
}
