// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
)

func refusedEvents(e *env) []*svcv1.SandboxEvent {
	var out []*svcv1.SandboxEvent
	for _, ev := range e.gw.Events() {
		if ev.GetType() == "agent.sandbox.failed" {
			out = append(out, ev)
		}
	}
	return out
}

func TestSandboxesRunAskedOnEveryStartAndWake(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		runs := &checksFake{}
		e := newEnvWith(t, k, apiFake{checks: runs})
		e.wake(ids.New("evt"))
		asked := runs.take()
		if len(asked) != 1 || asked[0].GetAction() != "sandboxes.run" || asked[0].GetAgentId() != e.agent {
			t.Fatalf("the first start asked %v", asked)
		}
		d := asked[0].GetDetails()
		if len(d) != 4 || d["provider"] != deployName || d["scope"] != "deployment" {
			t.Fatalf("the first start's details: %v", d)
		}
		if _, ok := d["vcpus"]; !ok {
			t.Fatalf("no vcpus in %v", d)
		}
		if _, ok := d["memoryGiB"]; !ok {
			t.Fatalf("no memoryGiB in %v", d)
		}
		if err := e.svc.Wake(e.ctx, e.agent, "exec", ""); err != nil {
			t.Fatal(err)
		}
		if n := len(runs.take()); n != 0 {
			t.Fatalf("an awake sandbox was asked about %d times", n)
		}
		e.sleep()
		e.wake(ids.New("evt"))
		if asked := runs.take(); len(asked) != 1 || asked[0].GetDetails()["provider"] != deployName {
			t.Fatalf("the wake asked %v", asked)
		}
	})
}

func TestSandboxesRunRefusal(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		runs := &checksFake{}
		e := newEnvWith(t, k, apiFake{checks: runs})
		runs.set("this project may not start sandboxes now", nil)
		cause := ids.New("evt")
		if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
			t.Fatal(err)
		}
		r := e.settle("a refused start", func(r *lifecycle.View) bool { return r.Held == lifecycle.HeldRefused })
		if r.State != lifecycle.Sleeping || r.SandboxID != "" || r.WakeError != "this project may not start sandboxes now" {
			t.Fatalf("a refused start: %+v", r)
		}
		ev := refusedEvents(e)
		if len(ev) != 1 || ev[0].GetData().GetAgentSandboxFailed().GetMessage() != "this project may not start sandboxes now" || ev[0].GetCause() != cause {
			t.Fatalf("refused events %v", ev)
		}
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		if n := len(runs.take()); n != 1 {
			t.Fatalf("a tick asked again: %d questions", n)
		}

		_, err := e.rt.ListEntries(e.ctx, &svcv1.ListEntriesRequest{AgentId: e.agent, Path: "/home/user"})
		st := status.Convert(err)
		refused := false
		for _, d := range st.Details() {
			if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == sandboxerr.ReasonRefused {
				refused = true
			}
		}
		if !refused || st.Message() != "this project may not start sandboxes now" {
			t.Fatalf("a file operation on a refused sandbox: %v", err)
		}
		if n := len(runs.take()); n != 1 {
			t.Fatalf("the file operation asked %d times", n)
		}

		runs.set("", nil)
		e.wake(ids.New("evt"))
		if n := len(runs.take()); n != 1 {
			t.Fatalf("the allowed wake asked %d times", n)
		}
		if r := e.record(); r.Held == lifecycle.HeldRefused || r.WakeError != "" {
			t.Fatalf("an allowed wake kept the refusal: %+v", r)
		}
		runs.set("refused while awake", nil)
		if _, err := e.rt.ListEntries(e.ctx, &svcv1.ListEntriesRequest{AgentId: e.agent, Path: "/home/user"}); err != nil {
			t.Fatalf("a file operation on an awake sandbox: %v", err)
		}
		if r := e.record(); r.State != lifecycle.Awake || !k.provider.Running(r.SandboxID) {
			t.Fatalf("a running sandbox was stopped: %+v", r)
		}
		if n := len(runs.take()); n != 0 {
			t.Fatalf("an awake sandbox was asked about %d times", n)
		}

		e.clock.Advance(15 * time.Second)
		e.sleep()
		if err := e.svc.Wake(e.ctx, e.agent, "pty", ""); err != nil {
			t.Fatal(err)
		}
		r = e.settle("a refused wake", func(r *lifecycle.View) bool { return r.Held == lifecycle.HeldRefused })
		if r.State != lifecycle.Sleeping || k.provider.Running(r.SandboxID) {
			t.Fatalf("a refused wake: %+v", r)
		}
		if ev := refusedEvents(e); len(ev) != 3 {
			t.Fatalf("refused events after the refused wake: %v", ev)
		}
	})
}

func TestSandboxesRunFailsOpen(t *testing.T) {
	runs := &checksFake{}
	e := newEnvWith(t, e2bKit(t), apiFake{checks: runs})
	runs.set("", errors.New("api unreachable"))
	e.wake(ids.New("evt"))
	if len(runs.take()) != 1 {
		t.Fatal("not asked")
	}
}

func TestRefusedWakeNotRetriedBySweep(t *testing.T) {
	runs := &checksFake{}
	e := newEnvWith(t, e2bKit(t), apiFake{checks: runs})
	runs.set("no sandboxes now", nil)
	cause := ids.New("evt")
	if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
		t.Fatal(err)
	}
	e.settle("a refused start", func(r *lifecycle.View) bool { return r.Held == lifecycle.HeldRefused })
	runs.take()
	for range 3 {
		if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: cause, Retry: true}); err != nil {
			t.Fatal(err)
		}
		e.svc.Tick(e.ctx)
		e.svc.Wait()
	}
	if n := len(runs.take()); n != 0 {
		t.Fatalf("the sweep's retries asked %d times", n)
	}
	if ev := refusedEvents(e); len(ev) != 1 {
		t.Fatalf("refused events after the retries: %v", ev)
	}
	if _, err := e.rt.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: ids.New("evt")}); err != nil {
		t.Fatal(err)
	}
	e.settle("a new refused wake", func(r *lifecycle.View) bool { return r.Held == lifecycle.HeldRefused && r.OpID == "" })
	if n := len(runs.take()); n != 1 {
		t.Fatalf("a new wake request asked %d times", n)
	}
	if ev := refusedEvents(e); len(ev) != 2 {
		t.Fatalf("refused events after a new wake request: %v", ev)
	}
}

func TestRefusedRecreateCreatesNothing(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		runs := &checksFake{}
		e := newEnvWith(t, k, apiFake{checks: runs})
		r := e.wake(ids.New("evt"))
		e.sleep()
		e.lose(r)
		runs.take()
		creates := len(k.provider.Creates())
		runs.set("no new sandboxes", nil)
		requester := &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
		err := e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), requester)
		var refused *lifecycle.RunRefusedError
		if !errors.As(err, &refused) || refused.Reason != "no new sandboxes" {
			t.Fatalf("a refused recreate: %v", err)
		}
		if got := e.record(); !got.Lost || got.SandboxID != r.SandboxID || got.OpID != "" {
			t.Fatalf("a refused recreate changed the record: %+v", got)
		}
		if n := len(k.provider.Creates()); n != creates {
			t.Fatalf("a refused recreate created a sandbox: %d creates, had %d", n, creates)
		}
		if ev := refusedEvents(e); len(ev) != 1 || ev[0].GetData().GetAgentSandboxFailed().GetMessage() != "no new sandboxes" {
			t.Fatalf("refused events %v", ev)
		}
		asked := runs.take()
		if len(asked) != 1 || asked[0].GetDetails()["vcpus"] != "" || asked[0].GetDetails()["provider"] != deployName {
			t.Fatalf("the recreate asked %v", asked)
		}

		runs.set("", nil)
		runs.mu.Lock()
		runs.on = func() { e.clock.Advance(time.Minute) }
		runs.mu.Unlock()
		if err := e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), requester); err != nil {
			t.Fatal(err)
		}
		e.settle("the recreated sandbox", inState(lifecycle.Awake))
		evs, now := e.gw.Events(), corejson.FormatTime(e.clock.Now())
		if last := evs[len(evs)-1]; last.GetType() != "agent.sandbox.recreated" || last.GetOccurredAt() != now {
			t.Fatalf("recreated %v, want it at %s, when the sandbox was there", last, now)
		}
		if n := len(runs.take()); n != 1 {
			t.Fatalf("an allowed recreate and its wake asked %d times", n)
		}
	})
}

func TestSandboxesRunScopeOfAProjectInstance(t *testing.T) {
	runs := &checksFake{}
	k, other := e2bKit(t), e2bKit(t)
	inst := newInstances()
	inst.add("sbp_1", "e2b", instanceConfig)
	e := newEnvWith(t, k, apiFake{checks: runs, instances: inst}, withProvider(instanceConfig, other, "t1"))
	inst.name(e.agent, "sbp_1")
	e.wake(ids.New("evt"))
	e.sleep()
	e.wake(ids.New("evt"))
	asked := runs.take()
	if len(asked) != 2 {
		t.Fatalf("asked %v", asked)
	}
	for _, a := range asked {
		if d := a.GetDetails(); d["provider"] != "sbp_1" || d["scope"] != "project" {
			t.Fatalf("the details of a start on a project instance: %v", d)
		}
	}
}
