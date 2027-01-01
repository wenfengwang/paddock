// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type instancesRuntime struct {
	svcv1.RuntimeClient
	mu    sync.Mutex
	calls int
	resp  *svcv1.GetDeploymentInstancesResponse
	err   error
}

func (r *instancesRuntime) GetDeploymentInstances(context.Context, *svcv1.GetDeploymentInstancesRequest, ...grpc.CallOption) (*svcv1.GetDeploymentInstancesResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.resp, r.err
}

func (r *instancesRuntime) answer(resp *svcv1.GetDeploymentInstancesResponse, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resp, r.err = resp, err
}

func (r *instancesRuntime) asked() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stepClock) step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func instancesOf(list ...*svcv1.DeploymentInstance) *svcv1.GetDeploymentInstancesResponse {
	return &svcv1.GetDeploymentInstancesResponse{Instances: list}
}

func TestAnAgentThatNamesNoProviderGetsTheDefaultOne(t *testing.T) {
	list := []*svcv1.DeploymentInstance{{Name: "a", Kind: "e2b"}, {Name: "b", Kind: "instabox", Default: true}}
	given := func(list ...*svcv1.DeploymentInstance) (string, error) {
		rt := &instancesRuntime{resp: instancesOf(list...)}
		return New(Options{Runtime: rt, Now: time.Now}).agentSandboxProvider(context.Background(), nil, "prj_1", "", nil)
	}
	if id, err := given(list...); err != nil || id != "b" {
		t.Fatalf("the default provider = %q, %v", id, err)
	}
	var ae *apierror.Error
	if _, err := given(list[:1]...); !errors.As(err, &ae) || ae.Status != 400 || ae.Details.GetField() != "sandboxProvider" {
		t.Fatalf("no default: %v", err)
	}
}

func TestInstancesComeFromTheRuntimeAndAreReusedFor30Seconds(t *testing.T) {
	rt := &instancesRuntime{}
	rt.answer(instancesOf(&svcv1.DeploymentInstance{Name: "ibox", Kind: "instabox"}, &svcv1.DeploymentInstance{Name: "e2b", Kind: "e2b", Default: true}), nil)
	clock := &stepClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := New(Options{Runtime: rt, Now: clock.Now})
	ctx := context.Background()

	got, err := s.deployed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].GetName() != "ibox" || got[1].GetName() != "e2b" {
		t.Fatalf("instances = %+v", got)
	}

	rt.answer(instancesOf(&svcv1.DeploymentInstance{Name: "next", Kind: "e2b", Default: true}), nil)
	clock.step(29 * time.Second)
	if got, err = s.deployed(ctx); err != nil || len(got) != 2 || rt.asked() != 1 {
		t.Fatalf("within 30 s: %+v, %v, %d calls", got, err, rt.asked())
	}
	clock.step(time.Second)
	if got, err = s.deployed(ctx); err != nil || len(got) != 1 || got[0].Name != "next" || rt.asked() != 2 {
		t.Fatalf("after 30 s: %+v, %v, %d calls", got, err, rt.asked())
	}
}

func TestAFailedInstanceFetchIsNotCached(t *testing.T) {
	rt := &instancesRuntime{}
	clock := &stepClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := New(Options{Runtime: rt, Now: clock.Now})
	ctx := context.Background()
	rt.answer(nil, status.Error(codes.Unavailable, "connection refused"))
	if _, err := s.deployed(ctx); err == nil {
		t.Fatal("a failed fetch answered")
	}
	rt.answer(instancesOf(&svcv1.DeploymentInstance{Name: "e2b", Kind: "e2b", Default: true}), nil)
	if got, err := s.deployed(ctx); err != nil || len(got) != 1 || rt.asked() != 2 {
		t.Fatalf("after a failure: %+v, %v, %d calls", got, err, rt.asked())
	}

	clock.step(31 * time.Second)
	rt.answer(nil, status.Error(codes.Unavailable, "connection refused"))
	if _, err := s.deployed(ctx); err == nil {
		t.Fatal("a stale list answered after the runtime failed")
	}
}
