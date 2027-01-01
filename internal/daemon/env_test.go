// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const agentID = "agt_test"

var t0 = time.Date(2026, 12, 3, 14, 2, 0, 0, time.UTC)

type env struct {
	t      *testing.T
	gw     *fakegateway.Gateway
	op     *fakeadapter.Opener
	clk    *sleeper
	d      *Daemon
	cancel context.CancelFunc
	errc   chan error
	// previous is the next boot's Config.PreviousVersion.
	previous string
	// setup is the next boot's Config.Setup.
	setup Setup
	// arrive runs before the next boots' fake directory uses a version.
	arrive func(context.Context, *linkv1.AgentLive) error
	dir    *fakeDirectory
	// install is the next boot's Config.Install.
	install         func(context.Context, *linkv1.DaemonRelease) (func() error, error)
	tools           func() net.Listener
	holds           func() net.Listener
	opener          OpenFunc
	workspace       string
	userHome        string
	homeRoot        string
	memory          string
	credential      string
	modelCredential func() string
	secretEnv       string
	probeTimeout    time.Duration
	functions       Functions
	logs            logBuffer
}

// sleeper is the clock of a sandbox: while it sleeps the time goes on, and no timer does.
type sleeper struct {
	*clock.Fake
	slept atomic.Int64
}

func (c *sleeper) Now() time.Time { return c.Fake.Now().Add(time.Duration(c.slept.Load())) }

// fakeDirectory is a Directory whose versions need no files: a version's
// config is the frame's, and its instructions are the text itself.
type fakeDirectory struct {
	news   chan struct{}
	arrive func(context.Context, *linkv1.AgentLive) error
	mu     sync.Mutex
	latest *linkv1.AgentLive
	host   directory.Host
	look   func(context.Context) (*directory.NotLive, error)
	told   []*directory.NotLive

	sending atomic.Bool
}

func (f *fakeDirectory) Run(ctx context.Context, h directory.Host) {
	f.mu.Lock()
	f.host = h
	f.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.news:
		}
		f.mu.Lock()
		al := f.latest
		f.mu.Unlock()
		if f.arrive != nil {
			if err := f.arrive(ctx, al); err != nil {
				if ctx.Err() == nil {
					h.Failed(al, err)
				}
				continue
			}
		}
		u := &directory.InUse{Live: fakeVersion(al.GetLive()), Frame: al}
		if good := al.GetLastGood(); good.GetCommit() == u.Live.Commit {
			u.Good = u.Live
		} else if good != nil {
			u.Good = fakeVersion(good)
		}
		h.Use(u)
	}
}

func fakeVersion(v *linkv1.Version) *directory.Version {
	d := v.GetDefinition()
	out := &directory.Version{Commit: v.GetCommit(), Message: v.GetMessage(), Config: &corev1.Config{}, Instructions: d.GetInstructions(), Setup: d.GetSetup()}
	proto.Merge(out.Config, d.GetConfig())
	return out
}

func (f *fakeDirectory) Live(al *linkv1.AgentLive, _ bool) {
	f.mu.Lock()
	f.latest = al
	f.mu.Unlock()
	select {
	case f.news <- struct{}{}:
	default:
	}
}

func (f *fakeDirectory) Tidy() {}

func (f *fakeDirectory) Sending() bool { return f.sending.Load() }

func (f *fakeDirectory) Keep(string) bool { return true }

func (f *fakeDirectory) WritableDirs() []string { return nil }

func (f *fakeDirectory) Check(context.Context, string, []byte) (*linkv1.LoadedEntries, error) {
	return &linkv1.LoadedEntries{}, nil
}

func (f *fakeDirectory) NotLive(ctx context.Context) (*directory.NotLive, error) {
	f.mu.Lock()
	look := f.look
	f.mu.Unlock()
	if look == nil {
		return nil, nil
	}
	return look(ctx)
}

func (f *fakeDirectory) Told(n *directory.NotLive) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.told = append(f.told, n)
}

func newEnv(t *testing.T, caps types.Capabilities) *env {
	e := newEnvOnly(t, caps)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	return e
}

// newEnvOnly sets up the gateway and the opener; the test boots.
func newEnvOnly(t *testing.T, caps types.Capabilities) *env {
	return &env{t: t, gw: fakegateway.New(t, agentID), op: fakeadapter.NewOpener(caps), clk: &sleeper{Fake: clock.NewFake(t0)},
		workspace: "/workspace", homeRoot: t.TempDir(), memory: t.TempDir()}
}

// boot starts a new daemon process, after stopping the running one.
func (e *env) boot(start linkv1.Start) {
	e.t.Helper()
	e.stop()
	welcomes := e.gw.Welcomes()
	open, token := e.opener, e.modelCredential
	if token == nil {
		token = func() string { return e.credential }
	}
	credential := testCredential{token: token}
	var tools net.Listener
	if e.tools != nil {
		tools = e.tools()
	} else {
		tools = listenOn(e.t, "127.0.0.1:0")
	}
	if open == nil {
		open = e.op.Open
	}
	e.dir = &fakeDirectory{news: make(chan struct{}, 1), arrive: e.arrive}
	e.d = New(Config{User: account.Current(), AgentID: agentID, Version: "0.1.0", Start: start, PreviousVersion: e.previous,
		Gateway: e.gw.Client(), ModelCredential: credential, Open: open, Directory: e.dir, Setup: e.setup, Install: e.install, Workspace: e.workspace, UserHome: e.userHome, HomeRoot: e.homeRoot, Memory: e.memory, Clock: e.clk,
		Log: slog.New(slog.NewTextHandler(io.MultiWriter(testOut(), &e.logs), nil)), Tools: tools, ToolKey: []byte("tool-key"), SecretEnv: e.secretEnv, Functions: e.functions})
	if e.holds != nil {
		e.d.cfg.Holds = e.holds()
	}
	if e.probeTimeout != 0 {
		e.d.probeTimeout = e.probeTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.errc = make(chan error, 1)
	d := e.d
	go func() { e.errc <- d.Run(ctx) }()
	e.t.Cleanup(e.stop)
	e.gw.Wait(func() bool {
		return e.gw.Welcomes() > welcomes && e.daemonWelcomes() > 0 && (e.arrive != nil || e.inUse() != nil)
	})
}

func (e *env) inUse() *directory.InUse {
	var u *directory.InUse
	done := make(chan struct{})
	if e.d.post(func() { u = e.d.inUse; close(done) }) {
		<-done
	}
	return u
}

// waitUse waits until the daemon uses the version of the frame.
func (e *env) waitUse(al *linkv1.AgentLive) {
	e.t.Helper()
	e.gw.Wait(func() bool { return e.inUse() != nil && e.inUse().Live.Commit == al.GetLive().GetCommit() })
}

func (e *env) stop() {
	if e.cancel == nil {
		return
	}
	e.cancel()
	<-e.errc
	e.cancel = nil
	e.gw.Retire(e.d.instance)
}

// exited waits until Run returns on its own, advancing the daemon's clock
// by step meanwhile when step is not 0, and returns Run's error.
func (e *env) exited(step time.Duration) error {
	e.t.Helper()
	deadline := time.After(time.Minute)
	for {
		select {
		case err := <-e.errc:
			e.cancel()
			e.cancel = nil
			e.gw.Retire(e.d.instance)
			return err
		case <-deadline:
			e.t.Fatal("the daemon did not exit")
		case <-time.After(10 * time.Millisecond):
			if step != 0 {
				e.clk.Advance(step)
			}
		}
	}
}

// runningStill reports whether Run has not returned, after the loop has handled
// everything posted so far.
func (e *env) runningStill() bool {
	e.t.Helper()
	if !e.d.post(func() {}) {
		return false
	}
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-e.errc:
		e.errc <- err
		return false
	default:
		return true
	}
}

func (e *env) daemonWelcomes() int {
	e.t.Helper()
	n := make(chan int, 1)
	if e.d.post(func() { n <- e.d.welcomes }) {
		select {
		case got := <-n:
			return got
		case <-e.d.ctx.Done():
		}
	}
	e.t.Fatal("the daemon has exited")
	return 0
}

// sync returns once the daemon has handled everything that was posted before.
func (e *env) sync() {
	e.t.Helper()
	e.d.post(func() {})
}

// settle waits until the gateway has appended every stored frame.
func (e *env) settle() {
	e.t.Helper()
	e.sync()
	e.gw.Wait(func() bool { return e.d.link.Unacked() == 0 })
}

// open opens a session and sends it a first message, and returns the
// session's adapter and the StartTurn call.
func (e *env) open(sid string) (*fakeadapter.Adapter, *fakeadapter.Call, string) {
	e.t.Helper()
	e.gw.OpenSession(sid, "be brief")
	m := e.gw.UserText(sid, "hello")
	a := e.op.Next(e.t)
	c := a.NextCall(e.t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m}) {
		e.t.Fatalf("call %s %v, want StartTurn [%s]", c.Method, c.IDs(), m)
	}
	return a, c, m
}

// running opens a session with a running main turn.
func (e *env) running(sid string) (*fakeadapter.Adapter, string) {
	e.t.Helper()
	a, c, m := e.open(sid)
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.gw.WaitLog(sid, "message.accepted main "+m)
	return a, m
}

// sessionLog is the session's log without session.config.applied, which
// every adapter open writes; the config tests read it with configLog.
func (e *env) sessionLog(sid string) []string {
	return slices.DeleteFunc(e.gw.SessionLog(sid), func(l string) bool { return strings.HasPrefix(l, "session.config.applied") })
}

// configLog is the session's session.config.applied lines.
func (e *env) configLog(sid string) []string {
	return slices.DeleteFunc(e.gw.SessionLog(sid), func(l string) bool { return !strings.HasPrefix(l, "session.config.applied") })
}

func (e *env) log(sid string) []string {
	e.settle()
	return e.sessionLog(sid)
}

func (e *env) wantLog(sid string, want ...string) {
	e.t.Helper()
	e.gw.Wait(func() bool { return len(e.sessionLog(sid)) >= len(want) })
	got := e.log(sid)
	if !slices.Equal(got, want) {
		e.t.Fatalf("log of %s:\n  %s\nwant:\n  %s", sid, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// noCall checks that the daemon makes no adapter call.
func (e *env) noCall(a *fakeadapter.Adapter) {
	e.t.Helper()
	e.sync()
	time.Sleep(30 * time.Millisecond)
	a.NoCall(e.t)
}

var (
	on            = fakeadapter.On
	over          = fakeadapter.Over
	message       = fakeadapter.Message
	finished      = fakeadapter.Finished
	threadStarted = fakeadapter.Conversation
	turnStarted   = fakeadapter.Began
)

func turnEnded(o types.Outcome) adapter.Event { return over(types.MainThreadID, o) }

func textMessage(thread, text string) adapter.Event {
	return finished(thread, fakeadapter.Text("", text))
}

var errBoom = errors.New("boom")

const minute = time.Minute

// reconnect breaks the link and waits until the daemon has its next Welcome.
func (e *env) reconnect() {
	e.t.Helper()
	e.welcomedAfter(e.gw.Disconnect)
}

// comesBack ends a SetDown and waits until the daemon has its next Welcome. To break the link here too could end the
// connection of that very Welcome.
func (e *env) comesBack() {
	e.t.Helper()
	e.welcomedAfter(func() { e.gw.SetDown(false) })
}

func (e *env) welcomedAfter(change func()) {
	e.t.Helper()
	w := e.daemonWelcomes()
	change()
	e.gw.Wait(func() bool {
		if e.daemonWelcomes() > w {
			return true
		}
		e.clk.Advance(time.Second)
		return false
	})
	e.sync()
}

// logBuffer keeps every daemon's log of a test.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// logged reports whether a line of the daemons' log contains every one of parts.
func (e *env) logged(parts ...string) bool {
	e.logs.mu.Lock()
	defer e.logs.mu.Unlock()
	for l := range strings.Lines(e.logs.b.String()) {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(l, p) }) {
			return true
		}
	}
	return false
}

func testOut() io.Writer {
	if os.Getenv("DAEMON_TEST_LOG") != "" {
		return os.Stderr
	}
	return io.Discard
}

type testCredential struct {
	token func() string
}

func (c testCredential) Token() string { return c.token() }

func (e *env) realOpener() OpenFunc {
	return func(ctx context.Context, h harnesses.Harness, l harnesses.Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
		if o.Probe {
			return e.op.Open(ctx, h, l, o, now, last)
		}
		return harnesses.Open(ctx, h, l, o, now, last)
	}
}
