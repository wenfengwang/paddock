// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox/instaboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle/sandboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const wait = time.Minute

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// gateway is a fake of the gateway's Sandboxes service: it keeps the
// appended events, once per id, and the staged wake events.
type gateway struct {
	mu      sync.Mutex
	events  []*svcv1.SandboxEvent
	staged  []*svcv1.SandboxEvent
	resumes int
	// lostReply, when set, fails the next AppendSandboxEvent after it
	// appended, as a reply lost on the way back does.
	lostReply bool
	// resumeErr fails ResumeDelivery.
	resumeErr error
	// stageGate, when set, is waited on by every StageWake; staging
	// receives on each call before the wait.
	stageGate chan struct{}
	staging   chan struct{}
	// stageErr fails StageWake.
	stageErr error
	appended func(*svcv1.SandboxEvent)
	calls    []string
	idleErr  error
	fork     forkHolds
	purgeErr error
	purged   []string
	// logs has the events of each agent, appended or staged, each once.
	logs map[string][]*svcv1.SandboxEvent
	// paused has the agents that a sleep holds the delivery to back.
	paused map[string]bool
}

type forkHolds struct {
	holds     map[string]string
	sessions  map[string]string
	beginErr  error
	arrived   chan struct{}
	beginGate chan struct{}
	beginHold chan struct{}
	beginLost bool
	appendErr map[string]error
	copyErr   error
	copyDelay time.Duration
	endErr    map[string]error
	endDelay  map[string]time.Duration
	ended     map[string]bool
	copied    map[string]bool
	project   string
	trace     func(string)
}

func (g *gateway) note(call string) {
	g.calls = append(g.calls, call)
	if g.fork.trace != nil {
		g.fork.trace(call)
	}
}

// holdFork holds the next fork that arrives, and only that.
func (g *gateway) holdFork() (arrived <-chan struct{}, release func()) {
	came, gate := make(chan struct{}), make(chan struct{})
	g.forkSet(func(h *forkHolds) { h.arrived, h.beginGate = came, gate })
	return came, func() { close(gate) }
}

func (g *gateway) unknown(agentID string) error {
	if slices.Contains(g.purged, agentID) {
		return status.Error(codes.NotFound, "no such agent")
	}
	return nil
}

func (g *gateway) log(agentID string, e *svcv1.SandboxEvent) {
	if g.logs == nil {
		g.logs = map[string][]*svcv1.SandboxEvent{}
	}
	if !slices.ContainsFunc(g.logs[agentID], func(h *svcv1.SandboxEvent) bool { return h.GetEventId() == e.GetEventId() }) {
		g.logs[agentID] = append(g.logs[agentID], e)
	}
}

func (g *gateway) BeginFork(_ context.Context, in *svcv1.BeginForkRequest, _ ...grpc.CallOption) (*svcv1.BeginForkResponse, error) {
	g.mu.Lock()
	arrived, gate := g.fork.arrived, g.fork.beginGate
	g.fork.arrived, g.fork.beginGate = nil, nil
	g.mu.Unlock()
	if gate != nil {
		close(arrived)
		<-gate
	}
	g.mu.Lock()
	hold := g.fork.beginHold
	defer func() {
		if hold != nil {
			<-hold
		}
	}()
	defer g.mu.Unlock()
	if err := cmp.Or(g.fork.beginErr, g.unknown(in.GetSourceAgentId())); err != nil {
		return nil, err
	}
	if g.fork.ended[in.GetAgentId()+"/"+in.GetOpId()] || g.fork.ended[in.GetSourceAgentId()+"/"+in.GetOpId()] {
		return nil, status.Error(codes.FailedPrecondition, "the fork operation has ended")
	}
	if g.fork.holds == nil {
		g.fork.holds = map[string]string{}
	}
	if op := g.fork.holds[in.GetSourceAgentId()]; op != "" && op != in.GetOpId() {
		st, _ := status.New(codes.Unavailable, "the source is held").WithDetails(&errdetails.ErrorInfo{Reason: "busy"})
		return nil, st.Err()
	}
	g.fork.holds[in.GetSourceAgentId()], g.fork.holds[in.GetAgentId()] = in.GetOpId(), in.GetOpId()
	g.fork.project = in.GetProjectId()
	g.note("BeginFork " + in.GetAgentId())
	if g.fork.beginLost {
		g.fork.beginLost = false
		return nil, status.Error(codes.Unavailable, "the reply was lost")
	}
	return &svcv1.BeginForkResponse{}, nil
}

func (g *gateway) CopyLog(ctx context.Context, in *svcv1.CopyLogRequest, _ ...grpc.CallOption) (*svcv1.CopyLogResponse, error) {
	g.mu.Lock()
	delay := g.fork.copyDelay
	g.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fork.copyErr != nil {
		return nil, g.fork.copyErr
	}
	found := false
	for _, e := range g.events {
		found = found || e.GetEventId() == in.GetStopEventId()
	}
	if !found {
		return nil, status.Error(codes.FailedPrecondition, "the snapshot lacks the stop event")
	}
	if g.fork.copied == nil {
		g.fork.copied = map[string]bool{}
	}
	g.fork.copied[in.GetAgentId()] = true
	g.note("CopyLog " + in.GetAgentId())
	return &svcv1.CopyLogResponse{Sessions: g.fork.sessions}, nil
}

func (g *gateway) EndFork(ctx context.Context, in *svcv1.EndForkRequest, _ ...grpc.CallOption) (*svcv1.EndForkResponse, error) {
	g.mu.Lock()
	delay := g.fork.endDelay[in.GetAgentId()]
	g.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.fork.endErr[in.GetAgentId()]; err != nil {
		return nil, err
	}
	if g.fork.holds[in.GetAgentId()] == in.GetOpId() {
		delete(g.fork.holds, in.GetAgentId())
	}
	if g.fork.ended == nil {
		g.fork.ended = map[string]bool{}
	}
	g.fork.ended[in.GetAgentId()+"/"+in.GetOpId()] = true
	g.note("EndFork " + in.GetAgentId())
	return &svcv1.EndForkResponse{}, nil
}

func (g *gateway) PurgeAgent(_ context.Context, in *svcv1.PurgeAgentRequest, _ ...grpc.CallOption) (*svcv1.PurgeAgentResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.purgeErr != nil {
		return nil, g.purgeErr
	}
	g.purged = append(g.purged, in.GetAgentId())
	delete(g.fork.holds, in.GetAgentId())
	delete(g.logs, in.GetAgentId())
	delete(g.paused, in.GetAgentId())
	return &svcv1.PurgeAgentResponse{}, nil
}

func (g *gateway) Purged() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.purged)
}

func (g *gateway) hold(agentID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fork.holds[agentID]
}

func (g *gateway) forkSet(f func(h *forkHolds)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(&g.fork)
}

func (g *gateway) SetInstanceIdleSleep(_ context.Context, in *svcv1.SetInstanceIdleSleepRequest, _ ...grpc.CallOption) (*svcv1.SetInstanceIdleSleepResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.idleErr != nil {
		return nil, g.idleErr
	}
	g.calls = append(g.calls, fmt.Sprintf("idle %d", in.GetIdleSleepSeconds()))
	return &svcv1.SetInstanceIdleSleepResponse{}, nil
}

func (g *gateway) failIdle(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.idleErr = err
}

func (g *gateway) Calls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

func (g *gateway) AppendSandboxEvent(_ context.Context, in *svcv1.AppendSandboxEventRequest, _ ...grpc.CallOption) (*svcv1.AppendSandboxEventResponse, error) {
	g.mu.Lock()
	if err := cmp.Or(g.fork.appendErr[in.GetAgentId()], g.unknown(in.GetAgentId())); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	g.log(in.GetAgentId(), in.GetEvent())
	for i, e := range g.events {
		if e.GetEventId() == in.GetEvent().GetEventId() {
			g.mu.Unlock()
			return &svcv1.AppendSandboxEventResponse{Seq: int64(i + 1)}, nil
		}
	}
	g.events = append(g.events, in.GetEvent())
	g.note("append " + in.GetEvent().GetType())
	seq, appended, lost := int64(len(g.events)), g.appended, g.lostReply
	g.lostReply = false
	g.mu.Unlock()
	if appended != nil {
		appended(in.GetEvent())
	}
	if lost {
		return nil, errors.New("the reply was lost")
	}
	return &svcv1.AppendSandboxEventResponse{Seq: seq}, nil
}

func (g *gateway) StageWake(_ context.Context, in *svcv1.StageWakeRequest, _ ...grpc.CallOption) (*svcv1.StageWakeResponse, error) {
	if g.staging != nil {
		g.staging <- struct{}{}
	}
	if g.stageGate != nil {
		<-g.stageGate
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := cmp.Or(g.stageErr, g.unknown(in.GetAgentId())); err != nil {
		return nil, err
	}
	g.log(in.GetAgentId(), in.GetEvent())
	delete(g.paused, in.GetAgentId())
	g.staged = append(g.staged, in.GetEvent())
	g.note("stage " + in.GetEvent().GetType())
	return &svcv1.StageWakeResponse{}, nil
}

// hello is the one of a daemon: from then on the gateway delivers to it.
func (g *gateway) hello(agentID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.paused, agentID)
}

func (g *gateway) ResumeDelivery(_ context.Context, in *svcv1.ResumeDeliveryRequest, _ ...grpc.CallOption) (*svcv1.ResumeDeliveryResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.resumeErr != nil {
		return nil, g.resumeErr
	}
	g.resumes++
	delete(g.paused, in.GetAgentId())
	return &svcv1.ResumeDeliveryResponse{}, nil
}

func (g *gateway) failStage(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stageErr = err
}

func (g *gateway) Resumes() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.resumes
}

func (g *gateway) Events() []*svcv1.SandboxEvent {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]*svcv1.SandboxEvent(nil), g.events...)
}

func (g *gateway) Staged() []*svcv1.SandboxEvent {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]*svcv1.SandboxEvent(nil), g.staged...)
}

func eventTypes(evs []*svcv1.SandboxEvent) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.GetType())
	}
	return out
}

type apiFake struct {
	svcv1.ApiClient
	secrets   *secretsFake
	instances *instancesFake
	runs      *runsFake
	checks    *checksFake
	// deleted has the agents that the api knows no more.
	deleted *sync.Map
}

func (a apiFake) unknown(agentID string) error {
	if a.deleted == nil {
		return nil
	}
	if _, gone := a.deleted.Load(agentID); gone {
		return status.Errorf(codes.NotFound, "no agent %s", agentID)
	}
	return nil
}

type runsFake struct {
	mu   sync.Mutex
	err  error
	runs []*svcv1.RecordSandboxRunRequest
}

func (f *runsFake) got() []*svcv1.RecordSandboxRunRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runs)
}

func (f *runsFake) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (a apiFake) RecordSandboxRun(_ context.Context, req *svcv1.RecordSandboxRunRequest, _ ...grpc.CallOption) (*svcv1.RecordSandboxRunResponse, error) {
	if a.runs == nil {
		return &svcv1.RecordSandboxRunResponse{}, nil
	}
	a.runs.mu.Lock()
	defer a.runs.mu.Unlock()
	if a.runs.err != nil {
		return nil, a.runs.err
	}
	a.runs.runs = append(a.runs.runs, req)
	return &svcv1.RecordSandboxRunResponse{}, nil
}

// checksFake answers sandboxes.run and records each question.
type checksFake struct {
	mu     sync.Mutex
	asked  []*svcv1.AllowUseRequest
	refuse string
	err    error
	// on runs at each question.
	on func()
}

func (f *checksFake) set(refuse string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse, f.err = refuse, err
}

func (f *checksFake) take() []*svcv1.AllowUseRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.asked
	f.asked = nil
	return out
}

func (a apiFake) AllowUse(_ context.Context, req *svcv1.AllowUseRequest, _ ...grpc.CallOption) (*svcv1.AllowUseResponse, error) {
	if err := a.unknown(req.GetAgentId()); err != nil {
		return nil, err
	}
	if a.checks == nil {
		return &svcv1.AllowUseResponse{Allowed: true}, nil
	}
	f := a.checks
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, req)
	if f.on != nil {
		f.on()
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.refuse != "" {
		return &svcv1.AllowUseResponse{Reason: f.refuse}, nil
	}
	return &svcv1.AllowUseResponse{Allowed: true}, nil
}

type instancesFake struct {
	mu     sync.Mutex
	agents map[string]string
	rows   map[string]*svcv1.GetSandboxProviderResponse
	err    error
	reads  int
}

func newInstances() *instancesFake {
	return &instancesFake{agents: map[string]string{}, rows: map[string]*svcv1.GetSandboxProviderResponse{}}
}

func (f *instancesFake) add(id, kind, config string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[id] = &svcv1.GetSandboxProviderResponse{Kind: kind, Config: config}
}

func (f *instancesFake) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, id)
}

func (f *instancesFake) name(agent, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agents[agent] = id
}

func (f *instancesFake) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *instancesFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (a apiFake) GetSandboxProvider(_ context.Context, req *svcv1.GetSandboxProviderRequest, _ ...grpc.CallOption) (*svcv1.GetSandboxProviderResponse, error) {
	if a.instances == nil {
		return nil, status.Error(codes.NotFound, "no such sandbox provider")
	}
	f := a.instances
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	row, ok := f.rows[req.GetId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such sandbox provider")
	}
	return row, nil
}

type secretsFake struct {
	mu      sync.Mutex
	list    []*svcv1.SandboxSecret
	err     error
	reads   int
	entered chan struct{}
	gate    chan struct{}
}

func (f *secretsFake) hold() (entered <-chan struct{}, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entered, f.gate = make(chan struct{}), make(chan struct{})
	gate := f.gate
	return f.entered, func() { close(gate) }
}

func (f *secretsFake) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *secretsFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *secretsFake) set(list ...*svcv1.SandboxSecret) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list = list
}

func (a apiFake) GetAgentSandboxSpec(_ context.Context, req *svcv1.GetAgentSandboxSpecRequest, _ ...grpc.CallOption) (*svcv1.GetAgentSandboxSpecResponse, error) {
	if err := a.unknown(req.GetAgentId()); err != nil {
		return nil, err
	}
	instance := deployName
	if a.instances != nil {
		a.instances.mu.Lock()
		if id, ok := a.instances.agents[req.GetAgentId()]; ok {
			instance = id
		}
		a.instances.mu.Unlock()
	}
	return &svcv1.GetAgentSandboxSpecResponse{ProjectId: "prj_1", SandboxProvider: instance}, nil
}

func (a apiFake) GetSandboxSecrets(_ context.Context, req *svcv1.GetSandboxSecretsRequest, _ ...grpc.CallOption) (*svcv1.GetSandboxSecretsResponse, error) {
	if err := a.unknown(req.GetAgentId()); err != nil {
		return nil, err
	}
	if a.secrets == nil {
		return &svcv1.GetSandboxSecretsResponse{}, nil
	}
	f := a.secrets
	f.mu.Lock()
	f.reads++
	list, err, entered, gate := f.list, f.err, f.entered, f.gate
	f.entered, f.gate = nil, nil
	f.mu.Unlock()
	if gate != nil {
		close(entered)
		<-gate
	}
	if err != nil {
		return nil, err
	}
	return &svcv1.GetSandboxSecretsResponse{Secrets: list}, nil
}

// kit is one provider against its fake, with the controls the tests use.
type kit struct {
	name     string
	provider *sandboxfake.Provider
	root     func(id string) string
	listen   func(t *testing.T, id string) net.Listener
	// viaProvider reaches the sandbox service through the provider, not
	// through the fake's in-process connections.
	viaProvider bool
	keys        signedtoken.Keys
	// failSupervise makes paddockd supervise exit 1.
	failSupervise *atomic.Bool
	// restarts counts the daemon restarts of wakes.
	restarts atomic.Int64
	// pauseGate, when set, is waited on by every pause; failPause fails it.
	pauseGate chan struct{}
	failPause atomic.Bool
	paused    chan struct{}
	// e2b only.
	e2b *e2bfake.Fake
	// instabox only.
	instabox     *instaboxfake.Fake
	setLocalFlag func(on bool)
}

var wakeFlag = regexp.MustCompile(sandboxlayout.WakeIDEnv + `=(\S+) .*--wake=(\d+)`)

func wakeFile(root string) string { return daemon.Paths{Root: root}.WakeFile() }

// emulateSupervise is daemonrelease.SuperviseScript on a sandbox whose disk
// is root: it prints the wake number it finds, then writes the runtime's. A
// supervisor runs once a wake number was written; the script's restart of
// its daemon is counted in restarts.
func (k *kit) emulateSupervise(root, command string) string {
	if _, err := os.Stat(wakeFile(root)); err == nil && strings.Contains(command, " restart") {
		k.restarts.Add(1)
	}
	m := wakeFlag.FindStringSubmatch(command)
	wake, _ := strconv.ParseInt(m[2], 10, 64)
	found, err := daemon.SwapWake(daemon.Paths{Root: root}, wake, m[1])
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("wake=%d\n", found)
}

func (k *kit) pauseHook() error {
	if k.paused != nil {
		select {
		case k.paused <- struct{}{}:
		default:
		}
	}
	if k.pauseGate != nil {
		<-k.pauseGate
	}
	if k.failPause.Load() {
		return errors.New("pause failed")
	}
	return nil
}

func e2bKit(t *testing.T) *kit {
	f := e2bfake.New()
	t.Cleanup(f.Close)
	k := &kit{name: "e2b", root: f.Root, failSupervise: &atomic.Bool{}, e2b: f, paused: make(chan struct{}, 1)}
	f.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		cmd := argv[len(argv)-1]
		if wakeFlag.MatchString(cmd) {
			if k.failSupervise.Load() {
				return sandbox.RunResult{ExitCode: 1, Stderr: "supervise failed"}, true
			}
			return sandbox.RunResult{Stdout: k.emulateSupervise(f.Root(id), cmd)}, true
		}
		return sandbox.RunResult{}, false
	}
	f.Fail = func(op, id string) error {
		if op == "pause" {
			return k.pauseHook()
		}
		return nil
	}
	k.listen = func(_ *testing.T, id string) net.Listener { return f.Listen(id) }
	k.provider = sandboxfake.Wrap(f.Provider())
	return k
}

func instaboxKit(t *testing.T) *kit {
	f := instaboxfake.New()
	t.Cleanup(f.Close)
	k := &kit{name: "instabox", root: f.Root, failSupervise: &atomic.Bool{}, paused: make(chan struct{}, 1), instabox: f}
	f.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		cmd := argv[len(argv)-1]
		switch {
		case wakeFlag.MatchString(cmd):
			if k.failSupervise.Load() {
				return sandbox.RunResult{ExitCode: 1, Stderr: "supervise failed"}, true
			}
			return sandbox.RunResult{Stdout: k.emulateSupervise(f.Root(id), cmd)}, true
		case strings.HasPrefix(cmd, "for p in $(ps -eo pid=)"):
			return sandbox.RunResult{}, user == "root"
		}
		return sandbox.RunResult{}, false
	}
	f.Fail = func(r *http.Request) *sandbox.Answer {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/suspend") {
			if err := k.pauseHook(); err != nil {
				return &sandbox.Answer{Status: http.StatusConflict, Code: "failed", Message: err.Error()}
			}
		}
		return nil
	}
	k.listen = func(_ *testing.T, id string) net.Listener { return f.Listen(id) }
	k.provider = sandboxfake.Wrap(f.Provider())
	return k
}

const daemonScript = `#!/bin/sh
[ -e %q ] && { echo "supervise failed" >&2; exit 1; }
[ "$1" = supervise ] || [ "$1" = restart ] || exit 0
w=""
for a in "$@"; do case "$a" in --wake=*) w="${a#--wake=}" ;; esac; done
f="$PADDOCK_ROOT/wake"
set -- 0; [ -f "$f" ] && set -- $(cat "$f")
[ "$3" = "$PADDOCK_WAKE_ID" ] && set -- "$2"
echo "wake=$1"
[ -n "$w" ] && echo "$w $1 $PADDOCK_WAKE_ID" > "$f"
l="$PADDOCK_ROOT/var/lib/paddock/run/supervisor.lock"
mkdir -p "${l%%/*}"
flock -n -s "$l" true || exit 0
( exec 9>>"$l"; flock -x 9; exec sleep 100000 ) </dev/null >/dev/null 2>&1 &
echo $! > "$l"
while flock -n -s "$l" true; do sleep 0.01; done
`

func localKit(t *testing.T) *kit {
	dir := t.TempDir()
	flag := filepath.Join(dir, "fail-supervise")
	script := filepath.Join(dir, "paddockd")
	if err := os.WriteFile(script, []byte(fmt.Sprintf(daemonScript, flag)), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	p, err := local.New(local.Config{Home: home, Daemon: script, PathDirs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		list, _ := p.List(context.Background(), nil)
		for _, id := range list {
			p.Pause(context.Background(), id)
		}
	})
	k := &kit{name: "local", provider: sandboxfake.Wrap(p), failSupervise: &atomic.Bool{},
		root: func(id string) string {
			return filepath.Join(local.AgentsDir(home), strings.TrimPrefix(id, local.IDPrefix))
		}}
	k.listen = func(t *testing.T, id string) net.Listener {
		path := local.SocketPath(local.SocketDir(os.Getenv), home, strings.TrimPrefix(id, local.IDPrefix), local.RoleSandbox)
		lis, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(path) })
		return lis
	}
	k.setLocalFlag = func(on bool) {
		if on {
			os.WriteFile(flag, nil, 0o644)
		} else {
			os.Remove(flag)
		}
	}
	return k
}

const sshDaemonScript = `#!/bin/sh
[ -e %q ] && { echo "supervise failed" >&2; exit 1; }
[ "$1" = supervise ] || [ "$1" = restart ] || exit 0
w=""
for a in "$@"; do case "$a" in --wake=*) w="${a#--wake=}" ;; esac; done
f="$PADDOCK_ROOT/var/lib/paddock/wake"
set -- 0; [ -f "$f" ] && set -- $(cat "$f")
[ "$3" = "$PADDOCK_WAKE_ID" ] && set -- "$2"
echo "wake=$1"
[ -n "$w" ] && echo "$w $1 $PADDOCK_WAKE_ID" > "$f"
l="$PADDOCK_ROOT/var/lib/paddock/run/supervisor.lock"
mkdir -p "${l%%/*}"
flock -n -s "$l" true || exit 0
setsid bash -c 'exec 9>>"$1"; flock -x 9; exec -a "$2" sleep 100000' hold "$l" "$0" </dev/null >/dev/null 2>&1 &
while flock -n -s "$l" true; do sleep 0.01; done
`

func sshKit(t *testing.T) *kit {
	s := sshtest.Start(t)
	root := t.TempDir()
	flag := filepath.Join(t.TempDir(), "fail-supervise")
	dir := filepath.Join(root, sandboxlayout.BinDir, releasefake.Version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "paddockd"), []byte(fmt.Sprintf(sshDaemonScript, flag)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(releasefake.Version, filepath.Join(root, sandboxlayout.BinDir, "current")); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(releasefake.Binary)
	s.SetEnv("PADDOCK_ROOT=" + root)
	s.Replace("(for i in $(seq 50); do pkill -KILL -u user || exit 0; sleep 0.1; done; exit 1)", "true", daemonrelease.CheckScript, "printf '%s\\n' "+releasefake.Version+" "+hex.EncodeToString(sum[:]))
	host, port := s.Endpoint()
	p, err := ssh.New(ssh.Config{Host: host, Port: port, User: "root", PrivateKey: s.UserKey(), HostKey: s.AuthorizedHostKey()},
		releasefake.Releases(), (&net.Dialer{}).DialContext)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Shell("/bin/bash -c '"+daemonrelease.StopScript+"'", nil, nil, nil)
		p.Close()
	})
	k := &kit{name: "ssh", provider: sandboxfake.Wrap(p), failSupervise: &atomic.Bool{}, root: func(string) string { return root }}
	k.listen = func(t *testing.T, id string) net.Listener {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s.SetForward(func(addr string) string {
			if addr == ssh.SandboxAddr {
				return lis.Addr().String()
			}
			return addr
		})
		return lis
	}
	k.setLocalFlag = func(on bool) {
		if on {
			os.WriteFile(flag, nil, 0o644)
		} else {
			os.Remove(flag)
		}
	}
	return k
}

func (k *kit) readRoot(id, path string) ([]byte, error) {
	return os.ReadFile(filepath.Join(k.root(id), path))
}

func (k *kit) setFailEnsure(on bool) {
	k.failSupervise.Store(on)
	if k.setLocalFlag != nil {
		k.setLocalFlag(on)
	}
}

func eachKit(t *testing.T, f func(t *testing.T, k *kit)) {
	for name, mk := range map[string]func(t *testing.T) *kit{"e2b": e2bKit, "instabox": instaboxKit, "local": localKit, "ssh": sshKit} {
		t.Run(name, func(t *testing.T) { f(t, mk(t)) })
	}
}

// logs collects the ops log.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type env struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	clock *clock
	gw    *gateway
	kit   *kit
	svc   *lifecycle.Service
	opts  lifecycle.Options
	// sandboxes is the fake sandbox service; rt is the Runtime service's
	// client.
	sandboxes *sandboxfake.Fake
	rt        svcv1.RuntimeClient
	logs      *logs
	agent     string
}

func newEnv(t *testing.T, k *kit) *env {
	return newEnvWith(t, k, apiFake{})
}

const deployName = "main"

// withProvider lets the runtime open k's provider for this configuration.
func withProvider(config string, k *kit, baseImage string) func(*lifecycle.Options) {
	return func(o *lifecycle.Options) {
		open := o.Open
		o.Open = func(kind, c string) (lifecycle.Opened, error) {
			if c != config {
				return open(kind, c)
			}
			return lifecycle.Opened{Provider: k.provider, Kind: kind, BaseImage: baseImage}, nil
		}
	}
}

func withModels(u string) func(*lifecycle.Options) {
	return func(o *lifecycle.Options) { o.ModelEndpoint = u }
}

func newEnvWith(t *testing.T, k *kit, api apiFake, opts ...func(*lifecycle.Options)) *env {
	ctx := context.Background()
	url := pgtest.URL(t)
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Apply(ctx, pool, lifecycle.MigrationService, lifecycle.Migrations()); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, pool: pool, clock: &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}, gw: &gateway{}, kit: k, logs: &logs{},
		agent: ids.New("agt"), sandboxes: sandboxfake.New()}
	t.Cleanup(e.sandboxes.Close)
	if k.keys.Empty() {
		k.keys = testKeys(t)
	}
	var services lifecycle.SandboxServices = e.sandboxes
	if k.viaProvider {
		services = nil
	}
	e.opts = lifecycle.Options{
		Pool: pool, Deployment: map[string]lifecycle.Instance{deployName: {Kind: k.name}},
		Open: noProvider, Check: noChecks, Gateway: e.gw, Api: api, Sandboxes: services,
		Env: "test", Keys: k.keys, DaemonGatewayAddr: "gateway.example.com:443",
		Now: e.clock.Now, Timings: lifecycle.Timings{FilePoll: 10 * time.Millisecond, FileWait: wait},
		Logger: slog.New(slog.NewJSONHandler(e.logs, nil)),
	}
	for _, o := range append([]func(*lifecycle.Options){withProvider("", k, "paddock-claude-code")}, opts...) {
		o(&e.opts)
	}
	e.start()
	return e
}

// redeploy replaces the runtime with one of the changed configuration, on
// the same database and provider, as a deploy does.
func (e *env) redeploy(change func(*lifecycle.Options)) {
	e.t.Helper()
	e.svc.Wait()
	change(&e.opts)
	e.start()
}

func (e *env) start() {
	t := e.t
	svc, err := lifecycle.New(e.opts)
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	t.Cleanup(e.svc.Close)
	lis := bufconn.Listen(1 << 20)
	srv := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	e.svc.Register(srv)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///runtime", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	e.rt = svcv1.NewRuntimeClient(conn)
}

func (e *env) record() *lifecycle.View {
	e.t.Helper()
	r, err := e.svc.View(e.ctx, e.agent)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) set(facts map[string]any) {
	e.t.Helper()
	if err := e.svc.Set(e.ctx, e.agent, facts); err != nil {
		e.t.Fatal(err)
	}
}

// settle waits until no operation runs and the record matches.
func (e *env) settle(desc string, match func(r *lifecycle.View) bool) *lifecycle.View {
	e.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		r := e.record()
		if r != nil && r.OpID == "" && match(r) {
			e.svc.Wait()
			if r = e.record(); r != nil && r.OpID == "" && match(r) {
				return r
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s: record %+v", desc, r)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *env) until(desc string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(wait); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatal(desc)
		}
	}
}

func inState(state string) func(r *lifecycle.View) bool {
	return func(r *lifecycle.View) bool { return r.State == state }
}

func (e *env) wake(cause string) *lifecycle.View {
	e.t.Helper()
	if err := e.svc.Wake(e.ctx, e.agent, "message", cause); err != nil {
		e.t.Fatal(err)
	}
	return e.settle("wake", inState(lifecycle.Awake))
}

func (e *env) sleep() *lifecycle.View {
	e.t.Helper()
	if err := e.svc.Sleep(e.ctx, e.agent); err != nil {
		e.t.Fatal(err)
	}
	return e.settle("sleep", inState(lifecycle.Sleeping))
}

func (e *env) visible() string {
	e.t.Helper()
	st, err := e.svc.SandboxStates(e.ctx, []string{e.agent})
	if err != nil {
		e.t.Fatal(err)
	}
	return st[e.agent]
}

func noChecks(context.Context, string, string) error {
	return errors.New("no sandbox provider is checked here")
}

func noProvider(string, string) (lifecycle.Opened, error) {
	return lifecycle.Opened{}, errors.New("the configuration is refused")
}
