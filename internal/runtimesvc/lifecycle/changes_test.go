// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

const (
	configA = `{"apiKey":"ka","image":"t1"}`
	configB = `{"apiKey":"kb","image":"t1"}`
	configC = `{"apiKey":"kc","image":"t1"}`
)

func accountsEnv(t *testing.T) (e *env, inst *instancesFake, accounts map[string]*kit) {
	accounts = map[string]*kit{configA: e2bKit(t), configB: e2bKit(t), configC: e2bKit(t)}
	for _, k := range accounts {
		k.e2b.Skip()
	}
	inst = newInstances()
	inst.add("sbp_1", "e2b", configA)
	e = newEnvWith(t, e2bKit(t), apiFake{instances: inst}, withProvider(configA, accounts[configA], "t1"),
		withProvider(configB, accounts[configB], "t1"), withProvider(configC, accounts[configC], "t1"))
	inst.name(e.agent, "sbp_1")
	return e, inst, accounts
}

func (e *env) change(inst *instancesFake, config string) {
	e.t.Helper()
	inst.add("sbp_1", "e2b", config)
	if _, err := e.rt.SandboxProviderChanged(e.ctx, &svcv1.SandboxProviderChangedRequest{SandboxProvider: "sbp_1"}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) proveLost() *lifecycle.View {
	e.t.Helper()
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		e.t.Fatal(err)
	}
	e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
	for _, wait := range []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute} {
		e.clock.Advance(wait)
		e.svc.Tick(e.ctx)
		e.svc.Wait()
	}
	r := e.record()
	if !r.Lost {
		e.t.Fatalf("not lost: %+v", r)
	}
	return r
}

func TestChangeToAnotherBackend(t *testing.T) {
	e, inst, accounts := accountsEnv(t)
	r := e.wake(ids.New("evt"))
	e.sleep()
	paused(accounts[configA])
	if on := e.sandboxesOn(accounts[configA]); len(on) != 1 || on[0] != r.SandboxID {
		t.Fatalf("sandboxes on a: %v", on)
	}

	e.change(inst, configB)
	lost := e.proveLost()
	if lost.Provider != "sbp_1" {
		t.Fatalf("the lost record: %+v", lost)
	}
	if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept", "agent.sandbox.lost"}) {
		t.Fatalf("events %v", got)
	}

	e.change(inst, configA)
	e.clock.Advance(time.Hour)
	e.svc.Tick(e.ctx)
	e.svc.Wait()
	if r = e.record(); !r.Lost || e.visible() != "lost" {
		t.Fatalf("a change undone after the loss: %+v shows %s", r, e.visible())
	}
	if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept", "agent.sandbox.lost"}) {
		t.Fatalf("events %v", got)
	}
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); !errors.Is(err, lifecycle.ErrLost) {
		t.Fatalf("a wake while lost: %v", err)
	}

	if err := e.svc.RecreateSandbox(e.ctx, e.agent, ids.New("evt"), &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}); err != nil {
		t.Fatal(err)
	}
	r = e.record()
	if r.Lost || r.State != lifecycle.Awake || r.SandboxID == lost.SandboxID || e.visible() != "awake" {
		t.Fatalf("after recreate: %+v", r)
	}
	if on := e.sandboxesOn(accounts[configA]); !slices.Contains(on, r.SandboxID) || slices.Contains(on, lost.SandboxID) {
		t.Fatalf("sandboxes on a after recreate: %v", on)
	}
	if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept", "agent.sandbox.lost", "agent.sandbox.recreated"}) {
		t.Fatalf("events %v", got)
	}
}

func TestChangeUndoneWithinTheProof(t *testing.T) {
	e, inst, _ := accountsEnv(t)
	e.wake(ids.New("evt"))
	e.sleep()
	e.change(inst, configB)
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() })
	e.change(inst, configA)
	e.clock.Advance(30 * time.Second)
	e.svc.Tick(e.ctx)
	r := e.settle("found again", inState(lifecycle.Awake))
	if r.Lost || !r.MissingSince.IsZero() {
		t.Fatalf("%+v", r)
	}
	if got := eventTypes(e.gw.Events()); !slices.Equal(got, []string{"agent.sandbox.slept"}) {
		t.Fatalf("events %v", got)
	}
}

func TestRunningOperationKeepsItsConfiguration(t *testing.T) {
	e, inst, accounts := accountsEnv(t)
	a := accounts[configA]
	r := e.wake(ids.New("evt"))
	a.pauseGate = make(chan struct{})
	if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.paused:
	case <-time.After(wait):
		t.Fatal("the pause did not start")
	}
	e.change(inst, configB)
	close(a.pauseGate)
	if s := e.settle("slept", inState(lifecycle.Sleeping)); !s.MissingSince.IsZero() || s.SandboxID != r.SandboxID {
		t.Fatalf("the sleep across a change: %+v", s)
	}
	a.pauseGate = nil
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	if s := e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() }); s.State == lifecycle.Awake {
		t.Fatalf("the wake after the change: %+v", s)
	}
}

func TestMarkWithoutAChange(t *testing.T) {
	e, _, accounts := accountsEnv(t)
	r := e.wake(ids.New("evt"))
	e.sleep()
	if err := e.svc.ProviderChanged(e.ctx, "sbp_1"); err != nil {
		t.Fatal(err)
	}
	if w := e.wake(ids.New("evt")); w.SandboxID != r.SandboxID || !w.MissingSince.IsZero() {
		t.Fatalf("the wake after a mark: %+v", w)
	}
	if on := e.sandboxesOn(accounts[configA]); len(on) != 1 {
		t.Fatalf("sandboxes on a: %v", on)
	}
	for _, id := range []string{"", deployName, "builtin"} {
		if err := e.svc.ProviderChanged(e.ctx, id); !errors.Is(err, lifecycle.ErrInvalid) {
			t.Fatalf("a mark of %q: %v", id, err)
		}
	}
}

func TestProviderSandboxes(t *testing.T) {
	e, inst, _ := accountsEnv(t)
	list := func() []string {
		res, err := e.rt.GetProviderSandboxes(e.ctx, &svcv1.GetProviderSandboxesRequest{SandboxProviders: []string{"sbp_1"}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, sb := range res.GetSandboxes() {
			if sb.GetSandboxProvider() != "sbp_1" || sb.GetDeleting() {
				t.Fatalf("a record: %v", sb)
			}
			out = append(out, sb.GetAgentId())
		}
		return out
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("before a sandbox: %v", got)
	}
	e.wake(ids.New("evt"))
	e.sleep()
	if got := list(); !slices.Equal(got, []string{e.agent}) {
		t.Fatalf("with a sandbox: %v", got)
	}
	e.change(inst, configB)
	e.proveLost()
	if got := list(); !slices.Equal(got, []string{e.agent}) {
		t.Fatalf("with a lost sandbox: %v", got)
	}
	if err := e.svc.DeleteSandbox(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if got := list(); len(got) != 0 {
		t.Fatalf("after the delete: %v", got)
	}
}

func TestChangeReachesEveryProcess(t *testing.T) {
	e, inst, accounts := accountsEnv(t)
	first := e.svc
	second, err := lifecycle.New(e.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	r := e.wake(ids.New("evt"))
	e.sleep()
	e.svc = second
	e.wake(ids.New("evt"))
	e.sleep()
	e.svc = first
	e.change(inst, configB)
	e.svc = second
	if err := second.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	if s := e.settle("suspect", func(r *lifecycle.View) bool { return !r.MissingSince.IsZero() }); s.State == lifecycle.Awake {
		t.Fatalf("the second process's wake after the change: %+v", s)
	}
	if on := e.sandboxesOn(accounts[configA]); len(on) != 1 || on[0] != r.SandboxID {
		t.Fatalf("sandboxes on a: %v", on)
	}
	e.svc = first
}

// dial is one connection that the runtime opened through a provider of its own.
type dial struct {
	net.Conn
	sandbox.Provider
	config string
	closed atomic.Bool
}

func (d *dial) Connect(ctx context.Context, id string) (net.Conn, error) {
	var err error
	d.Conn, err = d.Provider.Connect(ctx, id)
	return d.Conn, err
}

func (d *dial) Close() { d.closed.Store(true) }

func TestSandboxAccessFollowsAProviderChange(t *testing.T) {
	a := e2bKit(t)
	inst := newInstances()
	inst.add("sbp_1", "e2b", configA)
	var mu sync.Mutex
	var dials []*dial
	base := e2bKit(t)
	base.viaProvider = true
	e := newEnvWith(t, base, apiFake{instances: inst}, func(o *lifecycle.Options) {
		o.Open = func(kind, config string) (lifecycle.Opened, error) {
			d := &dial{Provider: a.provider, config: config}
			mu.Lock()
			dials = append(dials, d)
			mu.Unlock()
			return lifecycle.Opened{Provider: d, Kind: kind, BaseImage: "t1"}, nil
		}
	})
	connected := func() (out []*dial) {
		mu.Lock()
		defer mu.Unlock()
		for _, d := range dials {
			if d.Conn != nil {
				out = append(out, d)
			}
		}
		return out
	}
	e.sandboxes.Unblock = make(chan struct{})
	inst.name(e.agent, "sbp_1")
	r := e.wake(ids.New("evt"))
	e.sandboxes.Serve(r.SandboxID, a.listen(t, r.SandboxID))
	exec := func(command string) (int32, error) {
		stream, err := e.rt.Exec(e.ctx, &svcv1.ExecRequest{AgentId: e.agent, Command: []string{command}})
		if err != nil {
			return 0, err
		}
		for {
			f, err := stream.Recv()
			if err != nil {
				return 0, err
			}
			if x := f.GetExit(); x != nil {
				return x.GetExitCode(), nil
			}
		}
	}
	if _, err := exec("echo"); err != nil {
		t.Fatal(err)
	}
	starts := func() int {
		n := 0
		for _, h := range e.sandbox().Holds() {
			if h == "exec start" {
				n++
			}
		}
		return n
	}
	blocked := make(chan error, 1)
	go func() {
		code, err := exec("block")
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		blocked <- err
	}()
	e.await("the blocked exec did not reach the sandbox service", func() bool { return starts() == 2 })

	e.change(inst, configB)
	if _, err := exec("echo"); err != nil {
		t.Fatalf("exec after the change: %v", err)
	}
	select {
	case err := <-blocked:
		t.Fatalf("the running exec ended before it was released: %v", err)
	default:
	}
	close(e.sandboxes.Unblock)
	if err := <-blocked; err != nil {
		t.Fatalf("the exec running across the change: %v", err)
	}
	got := connected()
	if len(got) != 1 || got[0].config != configA || got[0].closed.Load() {
		t.Fatalf("connections before the first one broke: %+v", got)
	}

	got[0].Conn.Close()
	if _, err := exec("echo"); err != nil {
		t.Fatalf("exec after the connection broke: %v", err)
	}
	e.await("the provider of the broken connection stayed open", got[0].closed.Load)
	if got = connected(); len(got) != 2 || got[1].config != configB || got[1].closed.Load() {
		t.Fatalf("connections after the first one broke: %+v", got)
	}
}

func TestLostRecordWithARetryIsNotDue(t *testing.T) {
	e, inst, _ := accountsEnv(t)
	e.wake(ids.New("evt"))
	e.sleep()
	e.change(inst, configB)
	e.proveLost()
	e.set(map[string]any{"at": e.clock.Now().Add(-time.Hour), "failures": 3})
	due, err := e.svc.Due(e.ctx, e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(due, e.agent) {
		t.Fatalf("a lost record with a past retry is due: %v", due)
	}
}
