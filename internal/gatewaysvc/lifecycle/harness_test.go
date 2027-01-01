// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection/projectiontest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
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

// runtime is a fake of the runtime's internal API that records the calls.
type runtime struct {
	svcv1.RuntimeClient
	agent    string
	mu       sync.Mutex
	calls    []string
	retries  []string
	state    string
	started  time.Time
	listErr  error
	sleepErr error
	wakeErr  error
	woken    []string
	// sleeping runs while the runtime is asked for a sleep.
	sleeping func()
}

// awake makes the fake hold the sandbox awake, started at the given time.
func (r *runtime) awake(started time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state, r.started = "awake", started
}

func (r *runtime) sleeps() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = "sleeping"
}

func (r *runtime) ListAwakeSandboxes(_ context.Context, _ *svcv1.ListAwakeSandboxesRequest, _ ...grpc.CallOption) (*svcv1.ListAwakeSandboxesResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != "awake" {
		return &svcv1.ListAwakeSandboxesResponse{}, r.listErr
	}
	sb := &svcv1.AwakeSandbox{AgentId: r.agent}
	if !r.started.IsZero() {
		sb.StartedAt = timestamppb.New(r.started)
	}
	return &svcv1.ListAwakeSandboxesResponse{Sandboxes: []*svcv1.AwakeSandbox{sb}}, r.listErr
}

func (r *runtime) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *runtime) Retries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.retries...)
}

func (r *runtime) Calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *runtime) Wake(_ context.Context, in *svcv1.WakeRequest, _ ...grpc.CallOption) (*svcv1.WakeResponse, error) {
	r.mu.Lock()
	err := r.wakeErr
	if in.GetRetry() {
		r.retries = append(r.retries, in.GetCause())
	}
	r.woken = append(r.woken, in.GetAgentId())
	r.mu.Unlock()
	what := in.GetCause()
	if in.GetTrigger() != "message" {
		what = strings.TrimSpace(in.GetTrigger() + " " + what)
	}
	r.record("wake " + what)
	if err != nil {
		return nil, err
	}
	return &svcv1.WakeResponse{}, nil
}

func (r *runtime) Sleep(_ context.Context, in *svcv1.SleepRequest, _ ...grpc.CallOption) (*svcv1.SleepResponse, error) {
	r.mu.Lock()
	err, during := r.sleepErr, r.sleeping
	r.mu.Unlock()
	r.record("sleep")
	if during != nil {
		during()
	}
	if err != nil {
		return nil, err
	}
	return &svcv1.SleepResponse{}, nil
}

func (r *runtime) Reboot(_ context.Context, in *svcv1.RebootRequest, _ ...grpc.CallOption) (*svcv1.RebootResponse, error) {
	r.record("reboot " + in.GetReason())
	return &svcv1.RebootResponse{}, nil
}

func (r *runtime) ProbeSandbox(_ context.Context, in *svcv1.ProbeSandboxRequest, _ ...grpc.CallOption) (*svcv1.ProbeSandboxResponse, error) {
	r.record("probe")
	return &svcv1.ProbeSandboxResponse{}, nil
}

func (r *runtime) GetSandboxStates(_ context.Context, in *svcv1.GetSandboxStatesRequest, _ ...grpc.CallOption) (*svcv1.GetSandboxStatesResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]string{}
	for _, id := range in.GetAgentIds() {
		if r.state != "" {
			out[id] = r.state
		}
	}
	return &svcv1.GetSandboxStatesResponse{States: out}, nil
}

type env struct {
	t       *testing.T
	ctx     context.Context
	db      *storetest.DB
	store   *eventstore.Store
	agent   string
	clock   *clock
	runtime *runtime
	// headHook, when set, runs once before the lifecycle's next read of
	// the log's head, or before the next of its statements that begin with hookAt.
	hookMu   sync.Mutex
	hookAt   string
	headHook func()
	link     *link.Server
	lis      *bufconn.Listener
	inbox    *inbox.Service
	svc      *lifecycle.Service
}

// wakes is the lifecycle as the inbox knows it, which is built after the inbox.
type wakes struct{ e *env }

func (w wakes) Wake(ctx context.Context, agentID, trigger, cause string) {
	w.e.svc.Wake(ctx, agentID, trigger, cause)
}

func (w wakes) EventWaits(ctx context.Context, agentID string) { w.e.svc.EventWaits(ctx, agentID) }

func newEnv(t *testing.T) *env { return newEnvWith(t, wait) }

func newEnvWith(t *testing.T, workDeadline time.Duration) *env {
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: livefacts.MigrationService, FS: livefacts.Migrations()},
		storetest.Migrations{Service: inbox.MigrationService, FS: inbox.Migrations()},
	)
	agent := ids.New("agt")
	e := &env{
		t: t, ctx: context.Background(), db: db,
		agent:   agent,
		clock:   &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)},
		runtime: &runtime{agent: agent, state: "awake"},
	}
	e.store = eventstore.New(e.hookedPool(), db.Pool, db.Changes, eventstore.Options{Now: e.clock.Now, Hooks: []eventstore.Hook{projection.Apply}})
	e.inbox = inbox.New(inbox.Options{Store: e.store, Pool: db.Pool, Lifecycle: wakes{e}, PublicURL: "https://paddock.example.com", Now: e.clock.Now})
	e.link = link.New(link.Options{
		Store: e.store, Pool: db.Pool, Instance: "gw1", Address: "gw1", Inbox: e.inbox, Directory: noDirectory{},
		DaemonRelease:     &linkv1.DaemonRelease{Version: "0.1.0"},
		Identify:          func(context.Context) (string, error) { return agent, nil },
		Sandbox:           func(context.Context, string) (link.Sandbox, error) { return link.Sandbox{}, nil },
		ModelEndpoints:    func(context.Context, string) (map[string]*linkv1.ModelEndpoint, error) { return nil, nil },
		Usage:             func(context.Context, string) (*linkv1.AgentUsage, error) { return nil, nil },
		Now:               e.clock.Now,
		HeartbeatInterval: 20 * time.Millisecond,
	})
	e.lis = bufconn.Listen(1 << 20)
	g := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	e.link.Register(g)
	go g.Serve(e.lis)
	t.Cleanup(g.Stop)
	e.svc = lifecycle.New(lifecycle.Options{
		Store: e.store, Pool: db.Pool, Link: e.link, Runtime: e.runtime, Now: e.clock.Now,
		WorkDeadline: workDeadline,
	})
	e.append(e.event("agent.lifecycle.created", nil, &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{
		AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{TemplateVersion: ptr(int64(1)), Metadata: &structpb.Struct{}},
	}}))
	directorytest.Accept(t, db.Pool, agent, &linkv1.Definition{Harness: "claude-code"})
	t.Cleanup(e.checkRebuild)
	return e
}

type noDirectory struct{ link.Directory }

func (noDirectory) Live(context.Context, projection.Querier, string) (*linkv1.AgentLive, error) {
	return nil, nil
}

func (noDirectory) FollowTemplate(context.Context, string) {}

func (e *env) log() eventstore.Log { return e.store.Log(e.agent) }

// hookedPool is a pool of the store's reads with env's head hook.
func (e *env) hookedPool() *pgxpool.Pool {
	cfg := e.db.Pool.Config()
	cfg.ConnConfig.Tracer = headTracer{e}
	pool, err := pgxpool.NewWithConfig(e.ctx, cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(pool.Close)
	return pool
}

type headTracer struct{ e *env }

func (h headTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	h.e.hookMu.Lock()
	at := cmp.Or(h.e.hookAt, "SELECT last_seq, epoch")
	h.e.hookMu.Unlock()
	if strings.HasPrefix(d.SQL, at) {
		h.e.hookMu.Lock()
		hook := h.e.headHook
		h.e.headHook = nil
		h.e.hookMu.Unlock()
		if hook != nil {
			hook()
		}
	}
	return ctx
}

func (headTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (e *env) event(typ string, session *string, data *corev1.EventData) *corev1.Event {
	return &corev1.Event{Id: ids.New("evt"), Type: typ, SessionId: session, Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")},
		OccurredAt: corejson.FormatTime(e.clock.Now()), Data: data}
}

func (e *env) append(events ...*corev1.Event) {
	e.t.Helper()
	storetest.Append(e.t, e.log(), events...)
}

func (e *env) createSession() string {
	e.t.Helper()
	s := ids.New("ses")
	e.append(e.event("session.lifecycle.created", &s, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{
		SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{Harness: "claude-code", Config: &corev1.LayerConfig{}, Metadata: &structpb.Struct{}},
	}}))
	return s
}

func userText(text string) *corev1.Message {
	return &corev1.Message{Id: ids.New("msg"), Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}, Metadata: &structpb.Struct{}}
}

func (e *env) queuedEvent(s string) (*corev1.Event, string) {
	m := userText("hi")
	return e.event("message.queued", &s, &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}), m.GetId()
}

// queue queues a user message as a send does.
func (e *env) queue(s string) (eventID, messageID string) {
	e.t.Helper()
	ev, m := e.queuedEvent(s)
	if err := e.send(ev); err != nil {
		e.t.Fatal(err)
	}
	return ev.Id, m
}

func (e *env) send(ev *corev1.Event) error {
	err := e.log().Change(e.ctx, func(tx *eventstore.Tx) error { return tx.Append(e.ctx, ev) })
	if err == nil {
		_, _ = e.runtime.Wake(e.ctx, &svcv1.WakeRequest{AgentId: e.agent, Trigger: "message", Cause: ev.Id})
	}
	return err
}

func (e *env) events(after int64) []*corev1.Event {
	e.t.Helper()
	evs, _, err := e.log().Read(e.ctx, eventstore.ReadOptions{After: after, Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

func (e *env) head() eventstore.Head {
	e.t.Helper()
	h, err := e.log().Head(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e *env) paused() bool {
	e.t.Helper()
	return e.facts().Paused
}

func (e *env) facts() *projection.Agent {
	e.t.Helper()
	a, err := projection.ReadAgent(e.ctx, e.db.Pool, e.agent)
	if err != nil || a == nil {
		e.t.Fatalf("the agent %s: %v, %v", e.agent, a, err)
	}
	return a
}

func types(events []*corev1.Event) []string {
	var out []string
	for _, ev := range events {
		out = append(out, ev.Type)
	}
	return out
}

// daemon is a scripted daemon on one stream.
type daemon struct {
	t      *testing.T
	stream linkv1.DaemonGateway_ConnectClient
	cancel context.CancelFunc
	frames chan *linkv1.GatewayFrame
	end    chan error
	held   []*linkv1.GatewayFrame
	frame  uint64
}

// welcome is what a daemon has when Welcome is there.
type welcome struct {
	*linkv1.Welcome
	sessions []*linkv1.SessionState
}

func (w *welcome) GetSessions() []*linkv1.SessionState { return w.sessions }

// welcomed waits for Welcome and puts the sessions together that came before it.
func (d *daemon) welcomed() *welcome {
	d.t.Helper()
	w := &welcome{Welcome: d.next(func(f *linkv1.GatewayFrame) bool { return f.GetWelcome() != nil }).GetWelcome()}
	for _, f := range d.held {
		st := f.GetSessionChanged().GetSession()
		if n := len(w.sessions); n > 0 && w.sessions[n-1].GetSessionId() == st.GetSessionId() {
			proto.Merge(w.sessions[n-1], st)
		} else {
			w.sessions = append(w.sessions, st)
		}
	}
	d.held = nil
	return w
}

func (e *env) connect(instance string, start linkv1.Start) (*daemon, *welcome) {
	e.t.Helper()
	cc, err := grpc.NewClient("passthrough:///gw1",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return e.lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cc.Close() })
	ctx, cancel := context.WithCancel(e.ctx)
	e.t.Cleanup(cancel)
	stream, err := linkv1.NewDaemonGatewayClient(cc).Connect(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	d := &daemon{t: e.t, stream: stream, cancel: cancel, frames: make(chan *linkv1.GatewayFrame, 1024), end: make(chan error, 1)}
	go func() {
		known := map[string]bool{}
		for {
			f, err := stream.Recv()
			if err != nil {
				d.end <- err
				return
			}
			// A new session brings its messages, and each comes once more by itself. As paddockd does, d takes it once.
			if st := f.GetSessionChanged().GetSession(); st != nil {
				st.Queued = slices.DeleteFunc(st.Queued, func(q *linkv1.Queued) bool {
					had := known[q.GetEventId()]
					known[q.GetEventId()] = true
					return had
				})
			}
			d.frames <- f
		}
	}()
	if err := e.svc.SetInstanceIdleSleep(e.ctx, e.agent, 600); err != nil && !errors.Is(err, lifecycle.ErrNotFound) {
		e.t.Fatal(err)
	}
	if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{
		AgentId: e.agent, DaemonVersion: "0.1.0", ProtocolVersion: link.ProtocolVersion, InstanceId: instance, Start: start,
	}}}); err != nil {
		e.t.Fatal(err)
	}
	return d, d.welcomed()
}

func (d *daemon) send(f *linkv1.DaemonFrame) {
	d.t.Helper()
	if err := d.stream.Send(f); err != nil {
		d.t.Fatalf("send: %v", err)
	}
}

func (d *daemon) next(match func(*linkv1.GatewayFrame) bool) *linkv1.GatewayFrame {
	d.t.Helper()
	for i, f := range d.held {
		if match(f) {
			d.held = append(d.held[:i:i], d.held[i+1:]...)
			return f
		}
	}
	timeout := time.After(wait)
	for {
		select {
		case f := <-d.frames:
			if match(f) {
				return f
			}
			d.held = append(d.held, f)
		case err := <-d.end:
			d.end <- err
			d.t.Fatalf("the stream ended while a frame was awaited: %v", err)
		case <-timeout:
			d.t.Fatalf("no awaited frame within %v", wait)
		}
	}
}

func (d *daemon) none(match func(*linkv1.GatewayFrame) bool) {
	d.t.Helper()
	for _, f := range d.held {
		if match(f) {
			d.t.Fatalf("unexpected frame %v", f)
		}
	}
	timeout := time.After(300 * time.Millisecond)
	for {
		select {
		case f := <-d.frames:
			if match(f) {
				d.t.Fatalf("unexpected frame %v", f)
			}
			d.held = append(d.held, f)
		case <-timeout:
			return
		}
	}
}

// ended waits for the stream to end and returns its error.
func (d *daemon) ended() error {
	d.t.Helper()
	for {
		select {
		case <-d.frames:
		case err := <-d.end:
			d.end <- err
			return err
		case <-time.After(wait):
			d.t.Fatal("the stream did not end")
		}
	}
}

func (d *daemon) request() *linkv1.Request {
	d.t.Helper()
	return d.next(func(f *linkv1.GatewayFrame) bool { return f.GetRequest() != nil }).GetRequest()
}

func (d *daemon) work(req *linkv1.Request, w *linkv1.Work) {
	d.t.Helper()
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{
		RequestId: req.GetRequestId(), Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_Work{Work: w}}},
	}}})
}

func (d *daemon) append(events ...*linkv1.Event) {
	d.t.Helper()
	d.frame++
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Append{Append: &linkv1.Append{Frame: d.frame, Events: events}}})
}

func (d *daemon) acked() {
	d.t.Helper()
	n := d.frame
	a := d.next(func(f *linkv1.GatewayFrame) bool { return f.GetAck() != nil && f.GetAck().GetUpToFrame() == n }).GetAck()
	if len(a.GetRejected()) > 0 {
		d.t.Fatalf("rejected: %v", a.GetRejected())
	}
}

func ptr[T any](v T) *T { return &v }

// checkResult runs f in a goroutine and returns a channel with its result.
func async[T any](f func() (T, error)) chan result[T] {
	ch := make(chan result[T], 1)
	go func() {
		v, err := f()
		ch <- result[T]{v, err}
	}()
	return ch
}

type result[T any] struct {
	v   T
	err error
}

func await[T any](t *testing.T, ch chan result[T]) T {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.v
	case <-time.After(wait):
		t.Fatal("no result")
	}
	var zero T
	return zero
}

var projectionTables = []struct{ name, order string }{
	{"gw_agent_state", "agent_id"},
	{"gw_sessions", "session_id"},
	{"gw_view_objects", "session_id, kind, id"},
	{"gw_message_ids", "message_id"},
	{"gw_agent_lifecycle", "agent_id"},
}

func dump(ctx context.Context, t *testing.T, tx pgx.Tx, agentID string) map[string]string {
	out := map[string]string{}
	for _, tb := range projectionTables {
		var s string
		if err := tx.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(t) ORDER BY `+tb.order+`), '[]')::text FROM `+tb.name+` t WHERE agent_id = $1`, agentID).Scan(&s); err != nil {
			t.Fatalf("dump %s: %v", tb.name, err)
		}
		out[tb.name] = s
	}
	return out
}

// checkRebuild checks that the projection rebuilt from the log equals the
// stored one, the lifecycle state no event records included.
func (e *env) checkRebuild() {
	if !errors.Is(e.ctx.Err(), context.Canceled) {
		checkReplay(e.ctx, e.t, e.db.Pool, e.agent)
	}
}

func checkReplay(ctx context.Context, t *testing.T, pool *pgxpool.Pool, agentID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	stored := dump(ctx, t, tx, agentID)
	if err := projectiontest.Replay(ctx, tx, agentID); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	rebuilt := dump(ctx, t, tx, agentID)
	for _, tb := range projectionTables {
		if stored[tb.name] != rebuilt[tb.name] {
			t.Errorf("%s rebuilt from the log differs:\nstored  %s\nrebuilt %s", tb.name, stored[tb.name], rebuilt[tb.name])
		}
	}
}

var lifecycleErrInvalid = lifecycle.ErrInvalid
