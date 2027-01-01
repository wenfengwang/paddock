// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

type trace struct {
	mu    sync.Mutex
	calls []string
	at    []time.Time
	on    func(string)
}

func (t *trace) add(c string) {
	t.mu.Lock()
	t.calls = append(t.calls, c)
	t.at = append(t.at, time.Now())
	on := t.on
	t.mu.Unlock()
	if on != nil {
		on(c)
	}
}

func (t *trace) set(on func(string)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.on = on
}

func (t *trace) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls, t.at = nil, nil
}

func (t *trace) when(c string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := slices.Index(t.calls, c); i >= 0 {
		return t.at[i]
	}
	return time.Time{}
}

func (t *trace) list() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.calls)
}

func (t *trace) index(c string) int { return slices.Index(t.list(), c) }

func (t *trace) count(prefix string) int {
	n := 0
	for _, c := range t.list() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

type forkEnv struct {
	*env
	tr      *trace
	source  *lifecycle.View
	stop    string
	checks  *checksFake
	service *atomic.Pointer[sandbox.RunResult]
	stall   *atomic.Pointer[stall]
	slow    *atomic.Pointer[slowSync]
}

type slowSync struct {
	id    string
	delay time.Duration
}

type stall struct {
	skip     string
	entered  chan struct{}
	release  chan struct{}
	released sync.Once
}

func (s *stall) free() { s.released.Do(func() { close(s.release) }) }

// newForkEnv has a source that is awake. The options are for what comes after that.
func newForkEnv(t *testing.T, opts ...func(*lifecycle.Options)) *forkEnv {
	k := e2bKit(t)
	tr := &trace{}
	service := &atomic.Pointer[sandbox.RunResult]{}
	service.Store(&sandbox.RunResult{})
	stalls := &atomic.Pointer[stall]{}
	slow := &atomic.Pointer[slowSync]{}
	run := k.e2b.OnRun
	k.e2b.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		cmd := argv[len(argv)-1]
		if sl := slow.Load(); sl != nil && sl.id == id && cmd == "sync" {
			time.Sleep(sl.delay)
		}
		switch {
		case strings.Contains(cmd, "paddockd sandbox"):
			tr.add("sandbox-service " + id)
			if st := stalls.Load(); st != nil && id != st.skip {
				select {
				case st.entered <- struct{}{}:
				default:
				}
				<-st.release
			}
			return *service.Load(), true
		case wakeFlag.MatchString(cmd):
			c := "supervise " + id
			if strings.Contains(cmd, " restart") {
				c += " restart"
			}
			tr.add(c)
		}
		return run(id, user, argv)
	}
	checks := &checksFake{}
	e := newEnvWith(t, k, apiFake{checks: checks})
	e.gw.forkSet(func(h *forkHolds) {
		h.trace = tr.add
		h.sessions = map[string]string{"ses_1": "ses_2"}
	})
	e.sandboxes.OnTree = func(id, call string) { tr.add(call + " " + id) }
	src := e.wake("")
	e.sandboxes.Sandbox(src.SandboxID).SetTree([][]byte{[]byte("ho"), []byte("me")}, nil, nil)
	e.redeploy(func(o *lifecycle.Options) {
		for _, opt := range opts {
			opt(o)
		}
	})
	tr.reset()
	return &forkEnv{env: e, tr: tr, source: src, stop: ids.New("evt"), checks: checks, service: service, stall: stalls, slow: slow}
}

func (f *forkEnv) fork(agentID, claim string) error {
	_, err := f.rt.ForkAgent(f.ctx, &svcv1.ForkAgentRequest{SourceAgentId: f.source.AgentID, AgentId: agentID, ClaimToken: claim, StopEventId: f.stop})
	return err
}

func (f *forkEnv) recordOf(agentID string) *lifecycle.View {
	f.t.Helper()
	r, err := f.svc.View(f.ctx, agentID)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *forkEnv) gone(agentID string) {
	f.t.Helper()
	deadline := time.Now().Add(wait)
	for f.recordOf(agentID) != nil {
		if time.Now().After(deadline) {
			f.t.Fatalf("the record of %s is left: %+v", agentID, f.recordOf(agentID))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *forkEnv) settleOn(svc *lifecycle.Service, agentID, desc string, match func(r *lifecycle.View) bool) *lifecycle.View {
	f.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		r := f.recordOf(agentID)
		if r != nil && r.OpID == "" && match(r) {
			svc.Wait()
			if r = f.recordOf(agentID); r != nil && r.OpID == "" && match(r) {
				return r
			}
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%s: record %+v", desc, r)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *forkEnv) waitTrace(prefix string) {
	f.t.Helper()
	deadline := time.Now().Add(wait)
	for f.tr.count(prefix) == 0 {
		if time.Now().After(deadline) {
			f.t.Fatalf("no %q in %v", prefix, f.tr.list())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type run struct{ start, end time.Time }

func (f *forkEnv) runs(agentID string) []run {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT started_at, ended_at FROM runtime_usage_runs WHERE agent_id = $1 ORDER BY started_at`, agentID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []run
	for rows.Next() {
		var r run
		if err := rows.Scan(&r.start, &r.end); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (f *forkEnv) boxOf(agentID string) string {
	for _, id := range f.kit.e2b.Boxes() {
		if b := f.kit.e2b.Box(id); b != nil && b.Metadata[sandboxlayout.AgentIDMetadata] == agentID {
			return id
		}
	}
	return ""
}

func (f *forkEnv) lostEvents() []*svcv1.SandboxEvent {
	var out []*svcv1.SandboxEvent
	for _, e := range f.gw.Events() {
		if e.GetType() == "agent.sandbox.lost" {
			out = append(out, e)
		}
	}
	return out
}

func (f *forkEnv) forkWokes() int {
	n := 0
	for _, e := range f.gw.Staged() {
		if e.GetData().GetAgentSandboxWoke().GetTrigger() == lifecycle.TriggerFork {
			n++
		}
	}
	return n
}

func (f *forkEnv) sourceReleased(desc string) *lifecycle.View {
	f.t.Helper()
	src := f.settleOn(f.svc, f.source.AgentID, desc+": source released", inState(lifecycle.Sleeping))
	if src.PauseOwed || !src.ForkRunAt.IsZero() || f.kit.provider.Running(src.SandboxID) {
		f.t.Fatalf("%s: the source is not paused: %+v", desc, src)
	}
	if h := f.gw.hold(f.source.AgentID); h != "" {
		f.t.Fatalf("%s: the source's hold is %s", desc, h)
	}
	return src
}

func isBusy(err error) bool {
	st := status.Convert(err)
	if st.Code() != codes.Unavailable {
		return false
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == "busy" {
			return true
		}
	}
	return false
}

func TestForkWakesTheNewAgentAfterTheCopy(t *testing.T) {
	f := newForkEnv(t)
	f.tr.set(func(string) { f.clock.Advance(time.Minute) })
	agent, claim := ids.New("agt"), ids.New("evt")
	if err := f.fork(agent, claim); err != nil {
		t.Fatal(err)
	}
	b := f.settleOn(f.svc, agent, "fork", inState(lifecycle.Awake))
	if b.ClaimToken != claim || b.ForkSource != "" || b.ForkOp != "" || b.ForkPhase != "" || b.WakeNumber != 1 || b.Lost {
		t.Fatalf("new record %+v", b)
	}
	f.tr.set(nil)
	src := f.sourceReleased("fork")
	if h := f.gw.hold(agent); h != "" {
		t.Fatalf("the new agent's hold is %s", h)
	}
	var stopped bool
	for _, e := range f.gw.Events() {
		stopped = stopped || (e.GetEventId() == f.stop && e.GetType() == "agent.sandbox.rebooted")
	}
	if !stopped || f.tr.count("append agent.sandbox.slept") != 1 || f.forkWokes() != 1 {
		t.Fatalf("events %v staged %v", eventTypes(f.gw.Events()), eventTypes(f.gw.Staged()))
	}
	header, data := f.sandboxes.Sandbox(b.SandboxID).TreeWritten()
	if string(data) != "home" || !header.GetRequireEmpty() || header.GetMaxBytes() != 50<<30 ||
		header.GetRenames()[".paddock/sessions/ses_1"] != ".paddock/sessions/ses_2" {
		t.Fatalf("write header %v data %q", header, data)
	}
	read := f.sandboxes.Sandbox(src.SandboxID).TreeRead()
	if read.GetMaxBytes() != 50<<30 || !slices.Equal(read.GetExclude(), []string{".paddock/README.md", ".paddock/status"}) {
		t.Fatalf("read %v", read)
	}

	order := []string{"BeginFork " + agent, "append agent.sandbox.rebooted", "CopyLog " + agent, "sandbox-service " + b.SandboxID,
		"sandbox-service " + src.SandboxID, "ReadTree " + src.SandboxID, "WriteTree " + b.SandboxID,
		"EndFork " + agent, "supervise " + b.SandboxID + " restart", "stage agent.sandbox.woke"}
	last := -1
	for _, c := range order {
		i := f.tr.index(c)
		if i <= last {
			t.Fatalf("%q out of order in %v", c, f.tr.list())
		}
		last = i
	}
	if f.tr.index("EndFork "+f.source.AgentID) < f.tr.index("WriteTree "+b.SandboxID) {
		t.Fatalf("the source was given back before its files were copied: %v", f.tr.list())
	}
	if n := f.tr.count("supervise " + b.SandboxID); n != 1 {
		t.Fatalf("the new daemon was started %d times: %v", n, f.tr.list())
	}
	if n := f.tr.count("supervise " + src.SandboxID); n != 0 {
		t.Fatalf("the source's daemon was started during the fork: %v", f.tr.list())
	}
	ended, started := f.tr.when("EndFork "+agent), f.tr.when("supervise "+b.SandboxID+" restart")
	if d := started.Sub(ended); ended.IsZero() || started.IsZero() || d < 0 || d >= time.Second {
		t.Fatalf("the new daemon started %v after EndFork", d)
	}

	until := f.source.RunStartedAt
	for _, r := range f.runs(f.source.AgentID) {
		if !r.start.Equal(until) || !r.end.After(r.start) {
			t.Fatalf("source runs %v, awake from %v", f.runs(f.source.AgentID), f.source.RunStartedAt)
		}
		until = r.end
	}
	if !until.After(f.source.RunStartedAt) || !src.RunStartedAt.IsZero() {
		t.Fatalf("the source's time ends at %v: %+v", until, src)
	}
	if newRuns := f.runs(agent); len(newRuns) != 0 || !b.RunStartedAt.Before(b.StartedAt) {
		t.Fatalf("new agent runs %v, its run from %v, awake from %v", newRuns, b.RunStartedAt, b.StartedAt)
	}

	if err := f.fork(agent, claim); err != nil {
		t.Fatalf("a retry with the same claim: %v", err)
	}
	if f.tr.count("BeginFork") != 1 || f.tr.count("append agent.sandbox.rebooted") != 1 {
		t.Fatalf("a retry started again: %v", f.tr.list())
	}
	if err := f.fork(agent, ids.New("evt")); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("another claim on the agent: %v", err)
	}
}

func TestForkRefusalsLeaveNothing(t *testing.T) {
	f := newForkEnv(t)
	src := f.source.AgentID
	untouched := func(desc, agent string) {
		t.Helper()
		if r := f.recordOf(agent); r != nil {
			t.Fatalf("%s: a record is left: %+v", desc, r)
		}
		if r := f.recordOf(src); r.OpID != "" || r.State != lifecycle.Awake {
			t.Fatalf("%s: the source is %+v", desc, r)
		}
		if n := f.tr.count("append agent.sandbox.rebooted"); n != 0 {
			t.Fatalf("%s: the source was stopped", desc)
		}
	}
	for _, req := range []*svcv1.ForkAgentRequest{
		{SourceAgentId: src, AgentId: src, ClaimToken: ids.New("evt"), StopEventId: f.stop},
		{SourceAgentId: src, AgentId: "nope", ClaimToken: ids.New("evt"), StopEventId: f.stop},
		{SourceAgentId: src, AgentId: ids.New("agt"), ClaimToken: "", StopEventId: f.stop},
		{SourceAgentId: src, AgentId: ids.New("agt"), ClaimToken: ids.New("evt"), StopEventId: "x"},
	} {
		if _, err := f.rt.ForkAgent(f.ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%v: %v", req, err)
		}
	}

	for fact, code := range map[string]codes.Code{"lost": codes.FailedPrecondition, "deleted": codes.NotFound} {
		f.set(map[string]any{fact: true})
		agent := ids.New("agt")
		if err := f.fork(agent, ids.New("evt")); status.Code(err) != code {
			t.Fatalf("%s: %v", fact, err)
		}
		f.set(map[string]any{fact: false})
		untouched(fact, agent)
		if f.tr.count("BeginFork") != 0 {
			t.Fatalf("%s: the gateway was asked", fact)
		}
	}

	f.gw.forkSet(func(h *forkHolds) { h.holds = map[string]string{src: "op_other"} })
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); !isBusy(err) {
		t.Fatalf("held by the gateway: %v", err)
	}
	f.svc.Wait()
	untouched("held by the gateway", agent)
	if h := f.gw.hold(src); h != "op_other" {
		t.Fatalf("the other op's hold is %q", h)
	}
	f.gw.forkSet(func(h *forkHolds) { h.holds = nil })

	gate := make(chan struct{})
	f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("home")}, gate, nil)
	first := ids.New("agt")
	if err := f.fork(first, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.waitTrace("ReadTree ")
	op := f.recordOf(first).ForkOp
	second := ids.New("agt")
	if err := f.fork(second, ids.New("evt")); !isBusy(err) {
		t.Fatalf("a second fork of the source: %v", err)
	}
	if r := f.recordOf(second); r != nil {
		t.Fatalf("the second fork left %+v", r)
	}
	if _, err := f.rt.ForkAgent(f.ctx, &svcv1.ForkAgentRequest{SourceAgentId: first, AgentId: ids.New("agt"), ClaimToken: ids.New("evt"), StopEventId: ids.New("evt")}); !isBusy(err) {
		t.Fatalf("a fork of the agent mid-fork: %v", err)
	}
	if h := f.gw.hold(src); h != op {
		t.Fatalf("the source's hold is %q, want %q", h, op)
	}
	close(gate)
	f.settleOn(f.svc, first, "first fork", inState(lifecycle.Awake))
	f.sourceReleased("first fork")
}

func TestForkEndForkFailureIsRecovered(t *testing.T) {
	f := newForkEnv(t)
	agent := ids.New("agt")
	f.gw.forkSet(func(h *forkHolds) { h.endErr = map[string]error{agent: status.Error(codes.Unavailable, "down")} })
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.svc.Wait()
	b := f.recordOf(agent)
	if b.Lost || b.OpID != "" || b.State != lifecycle.Sleeping || f.gw.hold(agent) == "" || f.tr.count("supervise ") != 0 {
		t.Fatalf("after the failed EndFork: %+v hold %q calls %v", b, f.gw.hold(agent), f.tr.list())
	}
	f.sourceReleased("before the gateway answers")
	f.gw.forkSet(func(h *forkHolds) { h.endErr = nil })
	f.clock.Advance(5 * time.Second)
	f.svc.Tick(f.ctx)
	b = f.settleOn(f.svc, agent, "recovered", inState(lifecycle.Awake))
	if b.ForkSource != "" || f.gw.hold(agent) != "" || f.forkWokes() != 1 {
		t.Fatalf("recovered: %+v hold %q", b, f.gw.hold(agent))
	}
	if n := len(f.lostEvents()); n != 0 {
		t.Fatalf("%d lost events", n)
	}
	f.wake("")
}

func (f *forkEnv) interruptedMidCopy(t *testing.T, stop func() *lifecycle.Service) (agent string, gate chan struct{}) {
	gate = make(chan struct{})
	f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("home")}, gate, nil)
	agent = ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.waitTrace("ReadTree " + f.source.SandboxID)
	newBox := f.recordOf(agent).SandboxID
	svc := stop()
	f.clock.Advance(3 * time.Minute)
	svc.Tick(f.ctx)
	b := f.settleOn(svc, agent, "recovered", func(r *lifecycle.View) bool { return r.Lost })
	if b.State != lifecycle.Sleeping || b.SandboxID != "" || f.kit.e2b.Box(newBox) != nil || f.gw.hold(agent) != "" {
		t.Fatalf("recovered: %+v hold %q", b, f.gw.hold(agent))
	}
	lost := f.lostEvents()
	if len(lost) != 1 || !strings.Contains(lost[0].GetData().GetAgentSandboxLost().GetMessage(), "interrupted") {
		t.Fatalf("lost events %v", lost)
	}
	f.settleOn(svc, f.source.AgentID, "source", inState(lifecycle.Sleeping))
	f.sourceReleased("recovered")
	if n := f.tr.count("supervise " + f.source.SandboxID); n != 0 {
		t.Fatalf("the source's daemon started during the fork: %v", f.tr.list())
	}
	return agent, gate
}

func TestForkStoppedMidCopyEndsLost(t *testing.T) {
	f := newForkEnv(t)
	f.interruptedMidCopy(t, func() *lifecycle.Service {
		f.svc.Close()
		f.redeploy(func(*lifecycle.Options) {})
		return f.svc
	})
}

func TestForkStalledInstanceIsTakenOver(t *testing.T) {
	f := newForkEnv(t)
	other, err := lifecycle.New(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	agent, gate := f.interruptedMidCopy(t, func() *lifecycle.Service { return other })
	before := f.recordOf(agent)
	events := len(f.gw.Events())
	close(gate)
	f.svc.Wait()
	after := f.recordOf(agent)
	if after.OpID != "" || !after.Lost || after.SandboxID != "" || after.WakeNumber != before.WakeNumber || len(f.gw.Events()) != events || f.forkWokes() != 0 {
		t.Fatalf("the stalled instance wrote: %+v, events %v", after, eventTypes(f.gw.Events()))
	}
}

func TestForkFailuresDeleteTheNewSandbox(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.ForkCopy = 500 * time.Millisecond })
	for _, c := range []struct {
		desc, reason string
		set, reset   func()
	}{
		{"refused", "the deployment refused to start the sandbox: no more sandboxes", func() {
			f.checks.set("no more sandboxes", nil)
		}, func() { f.checks.set("", nil) }},
		{"create", "create sandbox", func() { f.kit.provider.FailNextCreate() }, func() {}},
		{"stream", "boom", func() {
			f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("x")}, nil, errors.New("boom"))
		}, func() { f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("home")}, nil, nil) }},
		{"deadline", "took longer than", func() {
			f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("x")}, make(chan struct{}), nil)
		}, func() { f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("home")}, nil, nil) }},
		{"log", "copy the log", func() {
			f.gw.forkSet(func(h *forkHolds) { h.copyErr = status.Error(codes.FailedPrecondition, "no stop event") })
		}, func() { f.gw.forkSet(func(h *forkHolds) { h.copyErr = nil }) }},
		{"sandbox lost", "the sandbox was lost", func() {
			f.kit.provider.FailNextCreateWith(fmt.Errorf("the sandbox was lost: %w", sandbox.ErrNotFound))
		}, func() {}},
		{"provider in use", "the sandbox provider is in use", func() {
			f.kit.provider.FailNextCreateWith(&sandbox.Refused{Reason: "the sandbox provider is in use"})
		}, func() {}},
		{"tools", "needs setpriv", func() {
			f.service.Store(&sandbox.RunResult{ExitCode: 3, Stderr: "the sandbox service needs setpriv\n"})
		}, func() { f.service.Store(&sandbox.RunResult{}) }},
	} {
		c.set()
		agent := ids.New("agt")
		f.stop = ids.New("evt")
		if err := f.fork(agent, ids.New("evt")); err != nil {
			t.Fatalf("%s: %v", c.desc, err)
		}
		b := f.settleOn(f.svc, agent, c.desc, func(r *lifecycle.View) bool { return r.Lost })
		c.reset()
		if b.SandboxID != "" || b.State != lifecycle.Sleeping || f.boxOf(agent) != "" || f.gw.hold(agent) != "" {
			t.Fatalf("%s: %+v box %q hold %q", c.desc, b, f.boxOf(agent), f.gw.hold(agent))
		}
		lost := f.lostEvents()
		if msg := lost[len(lost)-1].GetData().GetAgentSandboxLost().GetMessage(); !strings.Contains(msg, c.reason) {
			t.Fatalf("%s: lost message %q", c.desc, msg)
		}
		f.sourceReleased(c.desc)
	}
	if n := len(f.lostEvents()); n != 8 {
		t.Fatalf("%d lost events", n)
	}
}

func TestForkAnswersBeforeTheSourceReboots(t *testing.T) {
	f := newForkEnv(t)
	gate := make(chan struct{})
	f.kit.provider.BlockReboot(gate)
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	if r := f.recordOf(agent); r == nil || r.ForkSource != f.source.AgentID {
		t.Fatalf("the new record is %+v", r)
	}
	deadline := time.Now().Add(wait)
	for f.kit.provider.Reboots(f.source.SandboxID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the source was not rebooted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if f.tr.count("append agent.sandbox.rebooted") != 0 {
		t.Fatalf("the reboot finished before the answer: %v", f.tr.list())
	}
	f.kit.provider.BlockReboot(nil)
	close(gate)
	f.settleOn(f.svc, agent, "fork", inState(lifecycle.Awake))
	f.sourceReleased("fork")
}

func (f *forkEnv) heldMidWrite(t *testing.T) (agent string) {
	gate := make(chan struct{})
	f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("ho"), []byte("me")}, gate, nil)
	agent = ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	gate <- struct{}{}
	f.waitTrace("WriteTreeOpen ")
	return agent
}

func TestForkDeletedMidCopyReleasesTheSource(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.LeaseRenew = 50 * time.Millisecond })
	agent := f.heldMidWrite(t)
	if err := f.svc.DeleteSandbox(f.ctx, agent); err != nil {
		t.Fatal(err)
	}
	f.gone(agent)
	if h := f.gw.hold(agent); h != "" || f.boxOf(agent) != "" {
		t.Fatalf("the new agent's hold %q, box %q", h, f.boxOf(agent))
	}
	src := f.sourceReleased("deleted")
	if src.ForkOp != "" {
		t.Fatalf("the source keeps the fork op: %+v", src)
	}
	f.wake("")
}

func TestForkSourceDeletedMidCopyEndsLost(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.LeaseRenew = 50 * time.Millisecond })
	agent := f.heldMidWrite(t)
	if err := f.svc.DeleteSandbox(f.ctx, f.source.AgentID); err != nil {
		t.Fatal(err)
	}
	f.gone(f.source.AgentID)
	f.clock.Advance(3 * time.Minute)
	f.svc.Tick(f.ctx)
	b := f.settleOn(f.svc, agent, "lost", func(r *lifecycle.View) bool { return r.Lost })
	if b.SandboxID != "" || f.boxOf(agent) != "" || f.gw.hold(agent) != "" || f.gw.hold(f.source.AgentID) != "" {
		t.Fatalf("lost: %+v box %q holds %q %q", b, f.boxOf(agent), f.gw.hold(agent), f.gw.hold(f.source.AgentID))
	}
}

func TestForkCleanupFailureStillReleasesTheSource(t *testing.T) {
	f := newForkEnv(t)
	for _, c := range []struct {
		desc       string
		set, reset func(agent string)
	}{
		{"kill", func(string) { f.kit.provider.FailKill(errors.New("unreachable")) }, func(string) { f.kit.provider.FailKill(nil) }},
		{"lost append", func(agent string) {
			f.gw.forkSet(func(h *forkHolds) { h.appendErr = map[string]error{agent: status.Error(codes.Unavailable, "down")} })
		}, func(string) { f.gw.forkSet(func(h *forkHolds) { h.appendErr = nil }) }},
	} {
		agent := ids.New("agt")
		f.stop = ids.New("evt")
		c.set(agent)
		f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("x")}, nil, errors.New("boom"))
		if err := f.fork(agent, ids.New("evt")); err != nil {
			t.Fatalf("%s: %v", c.desc, err)
		}
		f.sourceReleased(c.desc)
		f.svc.Wait()
		b := f.recordOf(agent)
		seen, err := f.svc.SandboxStates(f.ctx, []string{agent})
		if err != nil || seen[agent] != lifecycle.Sleeping || b.OpID != "" || f.gw.hold(agent) == "" {
			t.Fatalf("%s: %+v, seen as %v, hold %q: %v", c.desc, b, seen, f.gw.hold(agent), err)
		}
		c.reset(agent)
		f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("home")}, nil, nil)
		f.clock.Advance(3 * time.Minute)
		f.svc.Tick(f.ctx)
		b = f.settleOn(f.svc, agent, c.desc+": recovered", func(r *lifecycle.View) bool { return r.Lost })
		if b.SandboxID != "" || f.boxOf(agent) != "" || f.gw.hold(agent) != "" {
			t.Fatalf("%s: recovered %+v box %q hold %q", c.desc, b, f.boxOf(agent), f.gw.hold(agent))
		}
		f.sourceReleased(c.desc + ": recovered")
	}
	if n := len(f.lostEvents()); n != 2 {
		t.Fatalf("%d lost events", n)
	}
}

func TestForkRetryWithTheSameClaim(t *testing.T) {
	f := newForkEnv(t)
	src := f.source.SandboxID
	for _, c := range []struct {
		desc string
		set  func(h *forkHolds)
	}{
		{"refused", func(h *forkHolds) { h.beginErr = status.Error(codes.Unavailable, "down") }},
		{"reply lost", func(h *forkHolds) { h.beginLost = true }},
	} {
		agent, claim := ids.New("agt"), ids.New("evt")
		f.stop = ids.New("evt")
		f.gw.forkSet(c.set)
		if err := f.fork(agent, claim); status.Code(err) != codes.Unavailable {
			t.Fatalf("%s: %v", c.desc, err)
		}
		f.gw.forkSet(func(h *forkHolds) { h.beginErr = nil })
		f.svc.Wait()
		if r := f.recordOf(agent); r != nil || f.gw.hold(agent) != "" || f.gw.hold(f.source.AgentID) != "" {
			t.Fatalf("%s: left %+v holds %q %q", c.desc, r, f.gw.hold(agent), f.gw.hold(f.source.AgentID))
		}
		reboots := f.kit.provider.Reboots(src)
		if err := f.fork(agent, claim); err != nil {
			t.Fatalf("%s: retry: %v", c.desc, err)
		}
		f.settleOn(f.svc, agent, c.desc, inState(lifecycle.Awake))
		f.sourceReleased(c.desc)
		if n := f.kit.provider.Reboots(src) - reboots; n != 1 {
			t.Fatalf("%s: the source was rebooted %d times", c.desc, n)
		}
	}

	agent, claim := ids.New("agt"), ids.New("evt")
	f.stop = ids.New("evt")
	f.gw.forkSet(func(h *forkHolds) { h.copyErr = status.Error(codes.Unavailable, "down") })
	if err := f.fork(agent, claim); err != nil {
		t.Fatal(err)
	}
	before := f.settleOn(f.svc, agent, "copy failed", func(r *lifecycle.View) bool { return r.Lost })
	f.gw.forkSet(func(h *forkHolds) { h.copyErr = nil })
	f.tr.reset()
	reboots := f.kit.provider.Reboots(src)
	if err := f.fork(agent, claim); err != nil {
		t.Fatalf("a retry after the copy failed: %v", err)
	}
	f.svc.Wait()
	after := f.recordOf(agent)
	if after.OpID != "" || !after.Lost || after.WakeNumber != before.WakeNumber || len(f.tr.list()) != 0 || f.kit.provider.Reboots(src) != reboots {
		t.Fatalf("the retry started again: %+v calls %v", after, f.tr.list())
	}
}

func TestForkWakesTheSourceForAMessageSentMidFork(t *testing.T) {
	f := newForkEnv(t)
	arrived, release := f.gw.holdFork()
	agent := ids.New("agt")
	done := make(chan error, 1)
	go func() { done <- f.fork(agent, ids.New("evt")) }()
	<-arrived
	if err := f.svc.Wake(f.ctx, f.source.AgentID, "message", ""); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, agent, "fork", inState(lifecycle.Awake))
	src := f.settleOn(f.svc, f.source.AgentID, "source woken", inState(lifecycle.Awake))
	if src.WakeNumber <= f.source.WakeNumber || src.WakeTrigger != "" || src.ForkOp != "" {
		t.Fatalf("the source is %+v, was %+v", src, f.source)
	}
}

func TestForkUndoKeepsTheClaimWhenEndForkFails(t *testing.T) {
	for _, failing := range []string{"agent", "source"} {
		f := newForkEnv(t)
		agent, claim := ids.New("agt"), ids.New("evt")
		end := agent
		if failing == "source" {
			end = f.source.AgentID
		}
		f.gw.forkSet(func(h *forkHolds) {
			h.beginLost = true
			h.endErr = map[string]error{end: status.Error(codes.Unavailable, "down")}
		})
		if err := f.fork(agent, claim); status.Code(err) != codes.Unavailable {
			t.Fatalf("%s: %v", failing, err)
		}
		f.svc.Wait()
		b, src := f.recordOf(agent), f.recordOf(f.source.AgentID)
		if kept := b != nil && b.ForkPhase == "claimed"; kept != (failing == "agent") || src.State != lifecycle.Awake || src.OpID != "" {
			t.Fatalf("%s: the record is %+v, the source %+v", failing, b, src)
		}
		if f.gw.hold(end) == "" {
			t.Fatalf("%s: its hold ended", failing)
		}
		f.gw.forkSet(func(h *forkHolds) { h.endErr = nil })
		f.clock.Advance(3 * time.Minute)
		f.svc.Tick(f.ctx)
		f.nothingLeft(failing, agent)
		next := ids.New("agt")
		f.stop = ids.New("evt")
		if err := f.fork(next, ids.New("evt")); err != nil {
			t.Fatalf("%s: a fork after the recovery: %v", failing, err)
		}
		f.settleOn(f.svc, next, failing+": next fork", inState(lifecycle.Awake))
		f.sourceReleased(failing + ": next fork")
	}
}

// nothingLeft says that a fork which the gateway did not confirm ended as if nobody had asked for it.
func (f *forkEnv) nothingLeft(desc, agent string) {
	f.t.Helper()
	f.gone(agent)
	f.settleOn(f.svc, f.source.AgentID, desc+": source", inState(lifecycle.Awake))
	if f.gw.hold(agent) != "" || f.gw.hold(f.source.AgentID) != "" || len(f.lostEvents()) != 0 || f.boxOf(agent) != "" {
		f.t.Fatalf("%s: holds %q %q, lost %v, box %q", desc, f.gw.hold(agent), f.gw.hold(f.source.AgentID), f.lostEvents(), f.boxOf(agent))
	}
	if n := f.kit.provider.Reboots(f.source.SandboxID); n != 0 {
		f.t.Fatalf("%s: the source was rebooted %d times", desc, n)
	}
}

func TestForkDeleteFailureIsRecoveredByTick(t *testing.T) {
	for _, failing := range []string{"source", "agent"} {
		f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.LeaseRenew = 50 * time.Millisecond })
		agent := f.heldMidWrite(t)
		end := agent
		if failing == "source" {
			end = f.source.AgentID
		}
		f.gw.forkSet(func(h *forkHolds) { h.endErr = map[string]error{end: status.Error(codes.Unavailable, "down")} })
		if err := f.svc.DeleteSandbox(f.ctx, agent); err != nil {
			t.Fatalf("%s: %v", failing, err)
		}
		if failing == "source" {
			f.gone(agent)
			f.svc.Wait()
		} else if b := f.settleOn(f.svc, agent, failing+": failed", func(r *lifecycle.View) bool { return r.DeleteError != "" }); b.State !=
			lifecycle.Deleting || b.Failures != 1 || !b.RetryAt.After(f.clock.Now()) {
			t.Fatalf("%s: after the failure %+v", failing, b)
		}
		if f.gw.hold(end) == "" {
			t.Fatalf("%s: the hold of %s ended", failing, end)
		}
		f.gw.forkSet(func(h *forkHolds) { h.endErr = nil })
		f.clock.Advance(3 * time.Minute)
		f.svc.Tick(f.ctx)
		f.gone(agent)
		if f.gw.hold(agent) != "" || f.boxOf(agent) != "" {
			t.Fatalf("%s: hold %q box %q", failing, f.gw.hold(agent), f.boxOf(agent))
		}
		f.sourceReleased(failing + ": recovered")
		f.wake("")
	}
}

func TestForkGatewayOutageAtTheClaim(t *testing.T) {
	f := newForkEnv(t)
	agent, claim := ids.New("agt"), ids.New("evt")
	f.gw.forkSet(func(h *forkHolds) {
		h.beginErr = status.Error(codes.Unavailable, "down")
		h.endErr = map[string]error{agent: status.Error(codes.Unavailable, "down"), f.source.AgentID: status.Error(codes.Unavailable, "down")}
	})
	if err := f.fork(agent, claim); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	for range 3 {
		if b := f.recordOf(agent); b == nil || b.ForkPhase != "claimed" || b.Lost {
			t.Fatalf("the record is %+v", b)
		}
		f.clock.Advance(3 * time.Minute)
		f.svc.Tick(f.ctx)
		f.svc.Wait()
	}
	f.gw.forkSet(func(h *forkHolds) { h.beginErr, h.endErr = nil, nil })
	f.clock.Advance(10 * time.Minute)
	f.svc.Tick(f.ctx)
	f.nothingLeft("the gateway is back", agent)
	next := ids.New("agt")
	f.stop = ids.New("evt")
	if err := f.fork(next, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, next, "next fork", inState(lifecycle.Awake))
}

func TestDeleteKeepsItsLease(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.LeaseRenew = 50 * time.Millisecond })
	agent := f.heldMidWrite(t)
	block := make(chan struct{})
	f.kit.provider.BlockKill(block)
	if err := f.svc.DeleteSandbox(f.ctx, agent); err != nil {
		t.Fatal(err)
	}
	f.until("the delete did not reach the provider", func() bool { return slices.Contains(f.gw.Purged(), agent) })
	op := f.recordOf(agent).OpID
	f.clock.Advance(3 * time.Minute)
	time.Sleep(300 * time.Millisecond)
	f.svc.Tick(f.ctx)
	if r := f.recordOf(agent); r == nil || r.OpID != op {
		t.Fatalf("a tick took over the delete: %+v, the delete's op %s", r, op)
	}
	f.kit.provider.BlockKill(nil)
	close(block)
	f.gone(agent)
	f.sourceReleased("deleted")
}

func TestForkStalledClaimWhileRecoveryRuns(t *testing.T) {
	for _, beginFails := range []bool{false, true} {
		f := newForkEnv(t)
		hold := make(chan struct{})
		f.gw.forkSet(func(h *forkHolds) { h.beginHold, h.beginLost = hold, beginFails })
		agent := ids.New("agt")
		done := make(chan error, 1)
		go func() { done <- f.fork(agent, ids.New("evt")) }()
		deadline := time.Now().Add(wait)
		for f.gw.hold(agent) == "" {
			if time.Now().After(deadline) {
				t.Fatal("no BeginFork")
			}
			time.Sleep(5 * time.Millisecond)
		}
		op := f.gw.hold(agent)
		f.gw.forkSet(func(h *forkHolds) {
			h.beginHold, h.endErr = nil, map[string]error{agent: status.Error(codes.Unavailable, "down")}
		})
		f.clock.Advance(3 * time.Minute)
		f.svc.Tick(f.ctx)
		f.until("recovery did not reach the end of the fork", func() bool { r := f.recordOf(agent); return r != nil && r.Failures == 1 })
		close(hold)
		if err := <-done; err == nil || !beginFails && !isBusy(err) {
			t.Fatalf("beginFails=%v: the stalled request: %v", beginFails, err)
		}
		r := f.recordOf(agent)
		if r == nil || r.ForkOp != op || r.ForkPhase != "claimed" || r.Failures != 1 || f.gw.hold(agent) != op {
			t.Fatalf("beginFails=%v: the stalled request touched the recovery: %+v hold %q", beginFails, r, f.gw.hold(agent))
		}
		f.gw.forkSet(func(h *forkHolds) { h.endErr = nil })
		f.clock.Advance(time.Minute)
		f.svc.Tick(f.ctx)
		f.nothingLeft(fmt.Sprintf("beginFails=%v", beginFails), agent)
		if ends := f.tr.count("EndFork " + agent); ends != 1 {
			t.Fatalf("beginFails=%v: %d EndFork calls of the new agent", beginFails, ends)
		}
		next := ids.New("agt")
		f.stop = ids.New("evt")
		if err := f.fork(next, ids.New("evt")); err != nil {
			t.Fatalf("beginFails=%v: a fork after the recovery: %v", beginFails, err)
		}
		f.settleOn(f.svc, next, "next fork", inState(lifecycle.Awake))
	}
}

func TestForkSameKeyAnswersByPhase(t *testing.T) {
	f := newForkEnv(t)
	arrived, release := f.gw.holdFork()
	agent, claim := ids.New("agt"), ids.New("evt")
	done := make(chan error, 1)
	go func() { done <- f.fork(agent, claim) }()
	<-arrived
	if err := f.fork(agent, claim); !isBusy(err) {
		t.Fatalf("claimed: %v", err)
	}
	if h := f.gw.hold(agent); h != "" {
		t.Fatalf("claimed: the retry began the fork: hold %q", h)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, agent, "claimed fork", inState(lifecycle.Awake))
	f.sourceReleased("claimed fork")

	copyGate := make(chan struct{})
	f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("ho"), []byte("me")}, copyGate, nil)
	running, runningClaim := ids.New("agt"), ids.New("evt")
	f.stop = ids.New("evt")
	if err := f.fork(running, runningClaim); err != nil {
		t.Fatal(err)
	}
	copyGate <- struct{}{}
	f.waitTrace("WriteTreeOpen ")
	before := f.recordOf(running)
	if before.ForkPhase != "running" {
		t.Fatalf("running: %+v", before)
	}
	if err := f.fork(running, runningClaim); err != nil {
		t.Fatalf("running: %v", err)
	}
	if r := f.recordOf(running); r.OpID != before.OpID {
		t.Fatalf("running: the retry changed the op: %+v", r)
	}
	close(copyGate)
	f.settleOn(f.svc, running, "running fork", inState(lifecycle.Awake))
	f.sourceReleased("running fork")

	begins := f.tr.count("BeginFork ")
	if err := f.fork(running, runningClaim); err != nil {
		t.Fatalf("done: %v", err)
	}
	f.svc.Wait()
	if r := f.recordOf(running); r.State != lifecycle.Awake || f.tr.count("BeginFork ") != begins {
		t.Fatalf("done: the retry started again: %+v", r)
	}

	f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("home")}, nil, nil)
	lost, lostClaim := ids.New("agt"), ids.New("evt")
	f.stop = ids.New("evt")
	f.gw.forkSet(func(h *forkHolds) { h.copyErr = status.Error(codes.Unavailable, "down") })
	if err := f.fork(lost, lostClaim); err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, lost, "lost", func(r *lifecycle.View) bool { return r.Lost })
	f.gw.forkSet(func(h *forkHolds) { h.copyErr = nil })
	if err := f.fork(lost, lostClaim); err != nil {
		t.Fatalf("lost: %v", err)
	}
	f.svc.Wait()
	if r := f.recordOf(lost); !r.Lost || r.OpID != "" || f.tr.count("BeginFork ") != begins+1 {
		t.Fatalf("lost: the retry started again: %+v", r)
	}
}

func TestForkRequestStalledPastTheLeaseGoesOn(t *testing.T) {
	for _, beginFails := range []bool{false, true} {
		f := newForkEnv(t)
		hold := make(chan struct{})
		f.gw.forkSet(func(h *forkHolds) { h.beginHold, h.beginLost = hold, beginFails })
		agent := ids.New("agt")
		done := make(chan error, 1)
		go func() { done <- f.fork(agent, ids.New("evt")) }()
		deadline := time.Now().Add(wait)
		for f.gw.hold(agent) == "" {
			if time.Now().After(deadline) {
				t.Fatal("no BeginFork")
			}
			time.Sleep(5 * time.Millisecond)
		}
		f.gw.forkSet(func(h *forkHolds) { h.beginHold = nil })
		f.clock.Advance(3 * time.Minute)
		close(hold)
		if err := <-done; (err != nil) != beginFails {
			t.Fatalf("beginFails=%v: the stalled request: %v", beginFails, err)
		}
		if beginFails {
			f.nothingLeft("the reply was lost", agent)
			continue
		}
		f.settleOn(f.svc, agent, "fork", inState(lifecycle.Awake))
		f.sourceReleased("fork")
		if f.gw.hold(agent) != "" || f.tr.count("CopyLog ") != 1 || len(f.lostEvents()) != 0 {
			t.Fatalf("hold %q, calls %v", f.gw.hold(agent), f.tr.list())
		}
	}
}

func TestForkLateBeginForkAfterRecoveryIsRefused(t *testing.T) {
	f := newForkEnv(t)
	arrived, release := f.gw.holdFork()
	agent := ids.New("agt")
	done := make(chan error, 1)
	go func() { done <- f.fork(agent, ids.New("evt")) }()
	<-arrived
	f.clock.Advance(3 * time.Minute)
	f.svc.Tick(f.ctx)
	f.nothingLeft("recovered", agent)
	ends := f.tr.count("EndFork ")
	release()
	if err := <-done; status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the late BeginFork: %v", err)
	}
	if f.gw.hold(agent) != "" || f.gw.hold(f.source.AgentID) != "" || f.tr.count("EndFork ") != ends {
		t.Fatalf("after the late BeginFork: holds %q %q, calls %v", f.gw.hold(agent), f.gw.hold(f.source.AgentID), f.tr.list())
	}
	f.nothingLeft("after the late request", agent)
}

func TestForkHangingKillStillReleasesTheSource(t *testing.T) {
	f := newForkEnv(t)
	block := make(chan struct{})
	f.kit.provider.BlockKill(block)
	f.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("x")}, nil, errors.New("boom"))
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(wait)
	for {
		src := f.recordOf(f.source.AgentID)
		if src.OpID == "" && src.State == lifecycle.Sleeping && !src.PauseOwed && f.gw.hold(f.source.AgentID) == "" && !f.kit.provider.Running(src.SandboxID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source is not released while the kill hangs: %+v hold %q", src, f.gw.hold(f.source.AgentID))
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.kit.provider.BlockKill(nil)
	close(block)
	f.settleOn(f.svc, agent, "lost", func(r *lifecycle.View) bool { return r.Lost })
}

func TestForkEndedOpKeepsItsReason(t *testing.T) {
	f := newForkEnv(t)
	agent, claim := ids.New("agt"), ids.New("evt")
	ended, err := status.New(codes.FailedPrecondition, "the fork operation has ended").WithDetails(&errdetails.ErrorInfo{Reason: "fork_ended"})
	if err != nil {
		t.Fatal(err)
	}
	f.gw.forkSet(func(h *forkHolds) { h.beginErr = ended.Err() })
	st := status.Convert(f.fork(agent, claim))
	reason := ""
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			reason = info.GetReason()
		}
	}
	if st.Code() != codes.FailedPrecondition || reason != "fork_ended" {
		t.Fatalf("%s %q", st.Code(), reason)
	}
	if r := f.recordOf(agent); r != nil || f.gw.hold(agent) != "" || f.gw.hold(f.source.AgentID) != "" {
		t.Fatalf("left %+v holds %q %q", r, f.gw.hold(agent), f.gw.hold(f.source.AgentID))
	}
	f.settleOn(f.svc, f.source.AgentID, "source", inState(lifecycle.Awake))
}

func (f *forkEnv) stallNewSandboxService() *stall {
	st := &stall{skip: f.source.SandboxID, entered: make(chan struct{}, 1), release: make(chan struct{})}
	f.stall.Store(st)
	f.t.Cleanup(st.free)
	return st
}

func TestForkStalledStepEndsLost(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.Step = time.Second })
	st := f.stallNewSandboxService()
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st.entered:
	case <-time.After(wait):
		t.Fatal("the new sandbox's service was never started")
	}
	b := f.settleOn(f.svc, agent, "lost", func(r *lifecycle.View) bool { return r.Lost })
	if b.SandboxID != "" || f.boxOf(agent) != "" || f.gw.hold(agent) != "" || f.gw.hold(f.source.AgentID) != "" {
		t.Fatalf("lost: %+v box %q holds %q %q", b, f.boxOf(agent), f.gw.hold(agent), f.gw.hold(f.source.AgentID))
	}
	f.sourceReleased("deadline")
	if msg := f.lostEvents()[0].GetData().GetAgentSandboxLost().GetMessage(); !strings.Contains(msg, "took longer than") {
		t.Fatalf("the fork did not fail on its step's deadline: %s", msg)
	}
	st.free()
	f.stall.Store(nil)
	f.wake("")
	next := ids.New("agt")
	f.stop = ids.New("evt")
	if err := f.fork(next, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, next, "next fork", inState(lifecycle.Awake))
	f.sourceReleased("next fork")
}

func TestWhatASandboxWroteIsOnItsDiskBeforeAPause(t *testing.T) {
	f := newForkEnv(t)
	id := f.source.SandboxID
	said := filepath.Join(f.kit.root(id), "home/user/said")
	run, fail := f.kit.e2b.OnRun, f.kit.e2b.Fail
	f.kit.e2b.OnRun = func(of, user string, argv []string) (sandbox.RunResult, bool) {
		if of == id && slices.Equal(argv, []string{"sync"}) {
			f.tr.add("box sync")
		}
		return run(of, user, argv)
	}
	f.kit.e2b.Fail = func(op, of string) error {
		if of == id && slices.Contains([]string{"pause", "resume", "resume-disk"}, op) {
			f.tr.add("box " + op)
		}
		return fail(op, of)
	}
	for _, step := range []struct {
		name, writes string
		do           func()
		calls        []string
	}{
		{"a reboot", "before the reboot", func() {
			if err := f.svc.Reboot(f.ctx, f.agent, "daemon_hung"); err != nil {
				t.Fatal(err)
			}
			f.settle("reboot", inState(lifecycle.Awake))
		}, []string{"box sync", "box pause", "box resume-disk", "box resume"}},
		{"a sleep", "before the sleep", func() { f.sleep() }, []string{"box sync", "box pause"}},
		{"a fork of the sleeping agent", "", func() {
			agent := ids.New("agt")
			if err := f.fork(agent, ids.New("evt")); err != nil {
				t.Fatal(err)
			}
			f.settleOn(f.svc, agent, "fork", inState(lifecycle.Awake))
			f.sourceReleased("fork")
		}, []string{"box pause", "box resume-disk", "box resume", "box sync", "box pause"}},
	} {
		if step.writes != "" {
			if err := os.WriteFile(said, []byte(step.writes), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		written, _ := os.ReadFile(said)
		f.tr.reset()
		step.do()
		calls := slices.DeleteFunc(f.tr.list(), func(c string) bool { return !strings.HasPrefix(c, "box ") })
		if !slices.Equal(calls, step.calls) {
			t.Errorf("%s: calls %q, want %q", step.name, calls, step.calls)
		}
		if left, err := os.ReadFile(said); err != nil || string(left) != string(written) {
			t.Errorf("%s left %q, %v; want %q", step.name, left, err, written)
		}
	}
}

func TestASourceWakesAfterItsFork(t *testing.T) {
	for _, mk := range []func(*testing.T) *kit{e2bKit, instaboxKit, localKit} {
		for _, asleep := range []bool{false, true} {
			k := mk(t)
			t.Run(fmt.Sprintf("%s, asleep %v", k.name, asleep), func(t *testing.T) {
				e := newEnvWith(t, k, apiFake{checks: &checksFake{}})
				f := &forkEnv{env: e, source: e.wake(ids.New("evt")), stop: ids.New("evt")}
				e.sandboxes.Sandbox(f.source.SandboxID).SetTree([][]byte{[]byte("home")}, nil, nil)
				if asleep {
					e.sleep()
				}
				agent := ids.New("agt")
				if err := f.fork(agent, ids.New("evt")); err != nil {
					t.Fatal(err)
				}
				if b := f.settleOn(e.svc, agent, "fork", func(r *lifecycle.View) bool { return r.State == lifecycle.Awake || r.Lost }); b.Lost {
					t.Errorf("the copy is lost: %s", e.logs)
				}
				f.sourceReleased("fork")
				if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
					t.Fatal(err)
				}
				if r := e.settle("the wake", func(r *lifecycle.View) bool { return r.State == lifecycle.Awake || r.Failures > 0 }); r.Failures > 0 {
					t.Errorf("the source does not wake: %s", e.logs)
				}
			})
		}
	}
}

func TestForkSlowSourceRebootStillEndsAwake(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.Step = time.Second })
	f.slow.Store(&slowSync{id: f.source.SandboxID, delay: 600 * time.Millisecond})
	f.gw.forkSet(func(h *forkHolds) { h.endDelay = map[string]time.Duration{f.source.AgentID: 600 * time.Millisecond} })
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, agent, "awake", func(r *lifecycle.View) bool { return r.State == lifecycle.Awake || r.Lost })
	if b := f.recordOf(agent); b.Lost {
		t.Fatalf("a slow reboot of the source ended the fork lost: %+v", b)
	}
	f.sourceReleased("slow reboot")
}

func TestForkLogCopyLongerThanAStepEndsAwake(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) {
		o.Timings.Step = time.Second
		o.Timings.ForkCopy = 10 * time.Second
	})
	f.gw.forkSet(func(h *forkHolds) { h.copyDelay = 2500 * time.Millisecond })
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	b := f.settleOn(f.svc, agent, "awake", func(r *lifecycle.View) bool { return r.State == lifecycle.Awake || r.Lost })
	if b.Lost {
		t.Fatalf("a log copy longer than a step ended the fork lost: %+v\n%s", b, f.logs.String())
	}
	f.sourceReleased("slow log copy")
	if logs := f.logs.String(); strings.Contains(logs, "took longer than") {
		t.Fatalf("the slow log copy hit a step bound: %s", logs)
	}
}

func TestForkSandboxCreatedAfterTheLeaseWasLostIsKilled(t *testing.T) {
	f := newForkEnv(t)
	agent := ids.New("agt")
	var created atomic.Bool
	f.kit.e2b.Fail = func(op, id string) error {
		if op == "create" && id == agent && created.CompareAndSwap(false, true) {
			taken := map[string]any{"id": "op_other", "until": f.clock.Now().Add(time.Hour)}
			if err := f.svc.Set(f.ctx, agent, map[string]any{"op": taken}); err != nil {
				t.Error(err)
			}
		}
		return nil
	}
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.until("the sandbox created after the lease was lost is left", func() bool {
		return created.Load() && f.boxOf(agent) == ""
	})
	f.svc.Wait()
	if b := f.recordOf(agent); b == nil || b.OpID != "op_other" || b.SandboxID != "" || b.Lost {
		t.Fatalf("the record was touched after the lease was lost: %+v", b)
	}
	if f.boxOf(agent) != "" {
		t.Fatalf("the late sandbox %s is left", f.boxOf(agent))
	}
}

func TestForkFailureWithASlowSourcePauseStillReleasesTheSource(t *testing.T) {
	f := newForkEnv(t, func(o *lifecycle.Options) { o.Timings.Step = time.Second })
	var copying atomic.Bool
	trace := f.sandboxes.OnTree
	f.sandboxes.OnTree = func(id, call string) {
		copying.Store(true)
		trace(id, call)
	}
	src := f.source.SandboxID
	f.kit.e2b.Fail = func(op, id string) error {
		if op == "pause" && id == src && copying.Load() {
			time.Sleep(600 * time.Millisecond)
		}
		return nil
	}
	f.gw.forkSet(func(h *forkHolds) { h.endDelay = map[string]time.Duration{f.source.AgentID: 50 * time.Millisecond} })
	f.sandboxes.Sandbox(src).SetTree([][]byte{[]byte("x")}, nil, errors.New("boom"))
	agent := ids.New("agt")
	if err := f.fork(agent, ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	f.settleOn(f.svc, agent, "lost", func(r *lifecycle.View) bool { return r.Lost })
	if h := f.gw.hold(agent); h != "" {
		t.Fatalf("the new agent's hold is %s", h)
	}
	f.sourceReleased("slow pause")
}

func TestForkRecoveryWithASlowReleaseEndsLostInOneRound(t *testing.T) {
	f := newForkEnv(t)
	var agent string
	f.interruptedMidCopy(t, func() *lifecycle.Service {
		f.svc.Close()
		src := f.source.SandboxID
		for _, id := range f.kit.e2b.Boxes() {
			if a := f.kit.e2b.Box(id).Metadata[sandboxlayout.AgentIDMetadata]; a != f.source.AgentID {
				agent = a
			}
		}
		f.kit.e2b.Fail = func(op, id string) error {
			if op == "kill" && id != src {
				time.Sleep(600 * time.Millisecond)
			}
			return nil
		}
		f.gw.forkSet(func(h *forkHolds) {
			h.endDelay = map[string]time.Duration{f.source.AgentID: 600 * time.Millisecond, agent: 600 * time.Millisecond}
		})
		f.redeploy(func(o *lifecycle.Options) { o.Timings.Step = time.Second })
		return f.svc
	})
}
