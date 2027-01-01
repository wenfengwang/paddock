// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
)

type span struct{ start, end string }

func spans(runs []*svcv1.RecordSandboxRunRequest) []span {
	var out []span
	for _, r := range runs {
		out = append(out, span{r.GetStartedAt().AsTime().Format("15:04"), r.GetEndedAt().AsTime().Format("15:04")})
	}
	return out
}

func equalSpans(a, b []span) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSandboxRunsToldWithTheKeepalive(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		runs := &runsFake{}
		e := newEnvWith(t, k, apiFake{runs: runs})
		e.clock.Advance(20 * time.Minute)
		e.wake(ids.New("evt"))
		e.clock.Advance(40 * time.Minute)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		e.clock.Advance(75 * time.Minute)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		e.svc.Tick(e.ctx)
		want := []span{{"10:20", "11:00"}, {"11:00", "12:15"}}
		if got := spans(runs.got()); !equalSpans(got, want) {
			t.Fatalf("runs while awake %v, want %v", got, want)
		}
		e.clock.Advance(35 * time.Minute)
		e.sleep()
		e.svc.Tick(e.ctx)
		want = append(want, span{"12:15", "12:50"})
		if got := spans(runs.got()); !equalSpans(got, want) {
			t.Fatalf("runs after sleep %v, want %v", got, want)
		}
		for _, r := range runs.got() {
			if r.GetAgentId() != e.agent || r.GetProvider() != deployName || r.GetScope() != "deployment" {
				t.Fatalf("run %v", r)
			}
		}
	})
}

func TestSandboxRunsKeptUntilTheApiTakesThem(t *testing.T) {
	runs := &runsFake{}
	e := newEnvWith(t, e2bKit(t), apiFake{runs: runs})
	runs.fail(errors.New("api down"))
	e.wake(ids.New("evt"))
	e.clock.Advance(10 * time.Minute)
	e.sleep()
	e.svc.Tick(e.ctx)
	if got := runs.got(); len(got) != 0 {
		t.Fatalf("runs %v", got)
	}
	runs.fail(nil)
	e.svc.Tick(e.ctx)
	e.svc.Tick(e.ctx)
	if got := spans(runs.got()); !equalSpans(got, []span{{"10:00", "10:10"}}) {
		t.Fatalf("runs %v", got)
	}
}

func TestSandboxRunsCarryTheReportedSize(t *testing.T) {
	eachKit(t, func(t *testing.T, k *kit) {
		runs := &runsFake{}
		e := newEnvWith(t, k, apiFake{runs: runs})
		e.clock.Advance(55 * time.Minute)
		e.wake(ids.New("evt"))
		e.clock.Advance(8 * time.Minute)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
		e.sleep()
		e.svc.Tick(e.ctx)
		e.svc.Tick(e.ctx)
		got := runs.got()
		if !equalSpans(spans(got), []span{{"10:55", "11:03"}}) {
			t.Fatalf("runs %v", spans(got))
		}
		for _, r := range got {
			if k.name == "e2b" {
				if r.Vcpus == nil || *r.Vcpus != e2bfake.VCPUs || r.MemoryGib == nil || *r.MemoryGib != e2bfake.MemoryGiB {
					t.Fatalf("size %v/%v, want %v/%v", r.Vcpus, r.MemoryGib, e2bfake.VCPUs, e2bfake.MemoryGiB)
				}
			} else if r.Vcpus != nil || r.MemoryGib != nil {
				t.Fatalf("size %v/%v, want none", r.Vcpus, r.MemoryGib)
			}
		}
	})
}

func TestSandboxRunsOnAProjectInstanceCarryItsScope(t *testing.T) {
	other := e2bKit(t)
	other.e2b.Skip()
	inst := newInstances()
	inst.add("sbp_1", "e2b", instanceConfig)
	runs := &runsFake{}
	e := newEnvWith(t, e2bKit(t), apiFake{instances: inst, runs: runs}, withProvider(instanceConfig, other, "t1"))
	inst.name(e.agent, "sbp_1")
	e.wake(ids.New("evt"))
	e.clock.Advance(10 * time.Minute)
	e.sleep()
	e.svc.Tick(e.ctx)
	got := runs.got()
	if len(got) != 1 || got[0].GetProvider() != "sbp_1" || got[0].GetScope() != "project" {
		t.Fatalf("runs %v", got)
	}
}
