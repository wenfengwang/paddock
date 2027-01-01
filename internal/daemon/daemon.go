// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	"github.com/wenfengwang/paddock/internal/daemon/setup"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const HeartbeatInterval = 15 * time.Second

// asleep is how long no heartbeat comes when the sandbox has slept.
const asleep = 8 * HeartbeatInterval

type Credential interface {
	Token() string
}

type noCredential struct{}

func (noCredential) Token() string { return EgressPlaceholder }

const NativeCommand = harnesses.NativeCommand

func RunNative() error { return harnesses.RunNative() }

type OpenFunc func(ctx context.Context, h harnesses.Harness, l harnesses.Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error)

type Config struct {
	AgentID         string
	Version         string
	Start           linkv1.Start
	PreviousVersion string
	Gateway         linkv1.DaemonGatewayClient
	Redialed        <-chan struct{}
	ModelCredential Credential
	Open            OpenFunc
	Root            string
	UserHome        string
	Workspace       string
	HomeRoot        string
	Memory          string
	Directory       Directory
	User            *account.User
	Setup           Setup
	Install         func(ctx context.Context, rel *linkv1.DaemonRelease) (commit func() error, err error)
	Clock           clock.Clock
	Log             *slog.Logger
	Tools           net.Listener
	ToolKey         []byte
	Holds           net.Listener
	SecretEnv       string
	GitCredential   string
	Functions       Functions
}

type Directory interface {
	Run(ctx context.Context, h directory.Host)
	Live(al *linkv1.AgentLive, welcome bool)
	Tidy()
	Sending() bool
	Keep(dir string) bool
	WritableDirs() []string
	Check(ctx context.Context, commit string, pack []byte) (*linkv1.LoadedEntries, error)
	NotLive(ctx context.Context) (*directory.NotLive, error)
	Told(n *directory.NotLive)
}

type phase int

const (
	phaseConnecting phase = iota
	phaseRunning
	phaseExiting
	phaseDone
)

type Daemon struct {
	cfg     Config
	env     *secretenv.Process
	secrets atomic.Pointer[secretenv.Values]
	link    *link.Client
	dir     Directory
	log     *slog.Logger
	now     func() time.Time

	mu      sync.Mutex
	changed *sync.Cond
	steps   uint64
	ctx     context.Context
	end     context.CancelCauseFunc
	bg      sync.WaitGroup

	models  *http.Transport
	resumes uint64

	phase     phase
	welcomes  int
	awake     time.Time // every sleep of the sandbox before this had its Welcome
	instance  string
	inUse     *directory.InUse
	announced *linkv1.AgentLive
	arriving  *linkv1.AgentLive
	verdict   verdict
	trial     context.CancelFunc
	found     *linkv1.ReportVersionRequest
	endpoints map[string]*linkv1.ModelEndpoint
	release   *linkv1.DaemonRelease
	refused   bool
	fetched   string
	install   func() error
	sessions  map[string]*session

	settingUp bool
	setup     setup.Result

	runLimit time.Duration
	leaving  bool

	holders      map[string]holdreport.Report
	holdUntil    time.Time
	tools        *toolServer
	probes       map[harnesses.Harness]*probeState
	probeTimeout time.Duration
	probeOnIdle  bool
	looking      bool
	undecided    bool
	decisions    int
	workMoves    int

	status  *statusWriter
	servers map[string]seenServer
	usage   *linkv1.AgentUsage
}

var errNoToolKey = errors.New("daemon: the tool server needs a key to derive the session tokens")

func New(cfg Config) *Daemon {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Open == nil {
		cfg.Open = harnesses.Open
	}
	if cfg.ModelCredential == nil {
		cfg.ModelCredential = noCredential{}
	}
	d := &Daemon{
		cfg:          cfg,
		dir:          cfg.Directory,
		models:       http.DefaultTransport.(*http.Transport).Clone(),
		env:          secretenv.NewProcess(cfg.SecretEnv, cfg.GitCredential),
		log:          cfg.Log,
		now:          cfg.Clock.Now,
		sessions:     map[string]*session{},
		holders:      map[string]holdreport.Report{},
		probes:       map[harnesses.Harness]*probeState{},
		instance:     ids.New("dmn"),
		probeTimeout: liveTimeout,
		status:       newStatusWriter(cfg),
		servers:      map[string]seenServer{},
	}
	d.changed = sync.NewCond(&d.mu)
	d.ctx, d.end = context.WithCancelCause(context.Background())
	if cfg.Setup != nil {
		d.setup = cfg.Setup.Result()
	}
	if cfg.Tools != nil {
		d.tools = &toolServer{base: "http://" + cfg.Tools.Addr().String(), key: cfg.ToolKey}
	}
	d.secrets.Store(&secretenv.Values{})
	hello := &linkv1.Hello{AgentId: cfg.AgentID, DaemonVersion: cfg.Version, InstanceId: d.instance, Start: cfg.Start}
	if cfg.Start == linkv1.Start_START_UPDATE {
		hello.PreviousVersion = cfg.PreviousVersion
	}
	lc := link.Config{Client: cfg.Gateway, Redialed: cfg.Redialed, Hello: hello, Clock: cfg.Clock, Log: cfg.Log}
	if cfg.Functions != nil {
		lc.Runs = cfg.Functions.Runs
		cfg.Functions.Idle(func() { d.post(func() {}) })
	}
	d.link = link.New(lc)
	return d
}

func (d *Daemon) Run(ctx context.Context) error {
	if d.tools == nil {
		return errors.New("daemon: the model forwarder needs a tool server listener")
	}
	if len(d.cfg.ToolKey) == 0 {
		return errNoToolKey
	}
	defer context.AfterFunc(ctx, func() { d.end(context.Cause(ctx)) })()
	defer d.end(nil)
	ctx = d.ctx
	d.serveTools(ctx, d.cfg.Tools)
	if d.cfg.Holds != nil {
		d.bg.Go(func() {
			if err := holdreport.Serve(ctx, d.cfg.Holds, d); err != nil {
				d.log.Error("daemon: the hold socket stopped", "err", err)
			}
		})
	}
	d.bg.Go(func() {
		d.dir.Run(ctx, directory.Host{
			Connected: d.link.Connected,
			Use:       func(u *directory.InUse) { d.post(func() { d.use(u) }) },
			Failed:    func(al *linkv1.AgentLive, err error) { d.post(func() { d.unusable(al, err) }) },
			Decided:   func() { d.post(d.decided) },
		})
	})
	d.bg.Go(func() {
		d.link.Run(ctx, func(in link.Inbound) { d.post(func() { d.inbound(in) }) })
	})
	d.bg.Go(d.tryVersions)
	d.bg.Go(d.tellVersions)
	d.bg.Go(d.keepCurrent)
	d.bg.Go(d.showStatus)
	hb := d.cfg.Clock.AfterFunc(HeartbeatInterval, d.heartbeat)
	defer func() { hb.Stop() }()
	<-ctx.Done()
	d.mu.Lock()
	d.changed.Broadcast()
	d.mu.Unlock()
	d.bg.Wait()
	d.models.CloseIdleConnections()
	return context.Cause(ctx)
}

// post runs f under the lock that guards the daemon's state, unless the daemon has ended.
func (d *Daemon) post(f func()) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx.Err() != nil {
		return false
	}
	f()
	d.stepped()
	return true
}

// off gives up the lock while f runs.
func (d *Daemon) off(f func()) {
	d.stepped()
	d.mu.Unlock()
	defer d.mu.Lock()
	f()
}

// until waits until ok, which it asks under the lock, and says whether the daemon still runs.
func (d *Daemon) until(ok func() bool) bool {
	for d.ctx.Err() == nil && !ok() {
		d.changed.Wait()
	}
	return d.ctx.Err() == nil
}

func (d *Daemon) within(limit time.Duration, ok func() bool) bool {
	over := false
	defer d.cfg.Clock.AfterFunc(limit, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		over = true
		d.changed.Broadcast()
	}).Stop()
	return d.until(func() bool { return over || ok() }) && !over
}

func (d *Daemon) stepped() {
	d.steps++
	d.maybeSetup()
	d.look()
	if d.probeOnIdle && d.phase == phaseRunning && d.idleNow() {
		d.probeOnIdle = false
		d.probeAll()
	}
	d.changed.Broadcast()
}

func (d *Daemon) heartbeat() {
	d.post(func() {
		if now := d.now().Round(0); now.Sub(d.awake) < asleep {
			d.awake = now
		}
		d.cfg.Clock.AfterFunc(HeartbeatInterval, d.heartbeat)
		d.link.Send(d.beat())
	})
}

func (d *Daemon) inbound(in link.Inbound) {
	if d.ignoreIfExiting(in) {
		return
	}
	switch x := in.(type) {
	case link.Welcome:
		d.welcome(x)
	case link.Frame:
		d.frame(x.Frame)
	}
}

func (d *Daemon) frame(f *linkv1.GatewayFrame) {
	switch x := f.GetFrame().(type) {
	case *linkv1.GatewayFrame_Refused:
		d.refused, d.release = true, x.Refused.GetDaemonRelease()
	case *linkv1.GatewayFrame_SessionChanged:
		st := x.SessionChanged.GetSession()
		s := d.sessions[st.GetSessionId()]
		if s == nil {
			s = d.addSession(st)
		} else if cause := x.SessionChanged.ConfigCause; cause != nil {
			s.state.Config = st.GetConfig()
			s.configChanged(*cause)
		}
		for _, q := range st.GetQueued() {
			d.queued(s, q)
		}
		d.answerAll(s, st.GetAnswers())
	case *linkv1.GatewayFrame_SessionDeleted:
		if s := d.sessions[x.SessionDeleted.GetSessionId()]; s != nil {
			d.deleteSession(s)
		}
	case *linkv1.GatewayFrame_ModelEndpoints:
		d.endpoints = x.ModelEndpoints.GetEndpoints()
		for _, s := range d.sessions {
			s.rev++
		}
	case *linkv1.GatewayFrame_AgentLive:
		d.agentLive(x.AgentLive, false)
	case *linkv1.GatewayFrame_AgentUsage:
		d.usage = x.AgentUsage
	case *linkv1.GatewayFrame_Request:
		d.request(x.Request)
	case *linkv1.GatewayFrame_Update:
		d.update()
	case *linkv1.GatewayFrame_InboxEvent:
		d.runFunction(x.InboxEvent)
	case *linkv1.GatewayFrame_InboxState:
		if d.cfg.Functions != nil {
			d.cfg.Functions.State(x.InboxState)
		}
	}
}

func (d *Daemon) welcome(w link.Welcome) {
	first := d.welcomes == 0
	if !first && w.GetSandboxResumes() > d.resumes {
		d.models.CloseIdleConnections()
		d.models = d.models.Clone()
	}
	d.resumes = max(d.resumes, w.GetSandboxResumes())
	d.welcomes++
	d.awake = d.now().Round(0)
	if d.phase == phaseConnecting {
		d.phase = phaseRunning
	}
	before := map[string]*corev1.Config{}
	for id, s := range d.sessions {
		if s.h != nil {
			before[id] = d.config(s, d.version(s))
		}
	}
	d.endpoints = w.GetModelEndpoints()
	d.refused, d.release = false, w.GetDaemonRelease()
	if d.cfg.Functions != nil {
		d.cfg.Functions.Limits(w.GetRunLimits())
	}
	d.runLimit = time.Duration(w.GetRunLimits().GetDurationMs()) * time.Millisecond
	d.agentLive(w.GetAgentLive(), true)
	reboot := d.startedBy(w.Welcome, first)
	live, unacked := map[string]bool{}, d.link.UnackedEvents()
	for _, st := range w.Sessions {
		live[st.GetSessionId()] = true
		s := d.sessions[st.GetSessionId()]
		if s == nil {
			s = d.addSession(st)
		} else {
			s.replaceState(st)
		}
		s.unblock()
		t := d.takeOver(s)
		s.held = slices.DeleteFunc(s.held, func(h *held) bool {
			return h.given == "" && !unacked[h.q.GetEventId()] && !slices.ContainsFunc(st.GetQueued(), func(q *linkv1.Queued) bool { return q.GetEventId() == h.q.GetEventId() })
		})
		for _, q := range st.GetQueued() {
			d.queued(s, q)
		}
		for _, h := range s.held {
			h.inherited = h.inherited || first
		}
		d.answerAll(s, st.GetAnswers())
		if t != nil {
			d.goOn(s, t, reboot)
		}
	}
	for id, s := range d.sessions {
		if !live[id] {
			d.deleteSession(s)
		}
	}
	for id, want := range before {
		if s := d.sessions[id]; s != nil && s.h != nil && !proto.Equal(want, d.config(s, d.version(s))) {
			s.due = true
		}
	}
	d.resendHarnessReports()
	if !first {
		d.reportAllLive()
		d.link.Send(d.beat())
	}
}

// startedBy is the reboot that this daemon started after, which it logs when nobody else has.
func (d *Daemon) startedBy(w *linkv1.Welcome, first bool) *linkv1.Reboot {
	if !first || d.cfg.Start != linkv1.Start_START_REBOOT {
		return nil
	}
	if w.GetReboot() != nil {
		return w.GetReboot()
	}
	e := d.event(nil, nil, nil, systemActor, nil, &corev1.AgentSandboxRebootedData{Reason: "cold_boot"})
	d.store(e)
	return &linkv1.Reboot{EventId: e.GetId(), Reason: "cold_boot"}
}

func (s *session) replaceState(st *linkv1.SessionState) {
	s.rev++
	last, conversation := s.state.GetLastApplied(), s.state.HarnessSessionId
	s.state = st
	if conversation != nil {
		s.state.HarnessSessionId = conversation
	}
	if last != nil {
		s.state.LastApplied = last
	}
}

func (d *Daemon) addSession(st *linkv1.SessionState) *session {
	s := newSession(st)
	d.sessions[s.id] = s
	s.ctx, s.cancel = context.WithCancel(d.ctx)
	d.bg.Go(func() { d.drive(s) })
	return s
}

func (d *Daemon) deleteSession(s *session) {
	s.cancel()
	delete(d.sessions, s.id)
}

func (d *Daemon) store(evs ...*linkv1.Event) {
	if len(evs) == 0 {
		return
	}
	for _, ev := range evs {
		if s := d.sessions[ev.GetSessionId()]; s != nil {
			s.stored = &ev.Id
		}
	}
	if err := d.link.Store(evs...); err != nil {
		d.end(fmt.Errorf("daemon: %w", err))
	}
}

func (s *session) harness() harnesses.Harness { return harnesses.Harness(s.state.GetHarness()) }

func (d *Daemon) hiddenNames() map[string]bool {
	return maps.Clone(d.env.Names())
}

func (d *Daemon) applySecretEnv() {
	if d.cfg.SecretEnv == "" {
		return
	}
	if err := d.env.Apply(); err != nil {
		d.log.Error("daemon: the secret variables", "err", err)
	}
	values := d.env.Values()
	d.secrets.Store(&values)
}

func (d *Daemon) redactor(m *errorMask) func(string) string {
	return func(text string) string { return d.secrets.Load().Redact(text, m.values()) }
}

func (d *Daemon) launch(st *linkv1.SessionState) harnesses.Launch {
	l := harnesses.Launch{WorkDir: d.cfg.Workspace, Home: filepath.Join(d.cfg.HomeRoot, st.GetSessionId()), User: d.cfg.User.Harness()}
	if st.Cwd != nil {
		l.WorkDir = sessionCwd(d.cfg.Root, d.cfg.Workspace, st.GetCwd())
	}
	if e := d.endpoints[st.GetHarness()]; e != nil {
		l.Model = d.modelEndpoint(e, st.GetSessionId())
	}
	l.ToolServer = d.toolServerFor(st.GetSessionId())
	l.WritableDirs = d.dir.WritableDirs()
	l.Env = map[string]string{directory.SessionEnv: st.GetSessionId()}
	return l
}

func workDirError(st *linkv1.SessionState, dir string) error {
	if st.Cwd == nil {
		return nil
	}
	info, err := os.Stat(dir)
	if err == nil && info.IsDir() {
		return nil
	}
	cwd := st.GetCwd()
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(sandboxlayout.Workspace, cwd)
	}
	switch {
	case err == nil:
		return fmt.Errorf("the session's working directory %s is not a directory", cwd)
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("the session's working directory %s does not exist", cwd)
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return fmt.Errorf("the session's working directory %s: %w", cwd, err)
}

func sessionCwd(root, workspace, cwd string) string {
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(workspace, cwd)
	}
	return sandboxlayout.HostPath(root, cwd)
}
