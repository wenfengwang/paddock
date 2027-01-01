// SPDX-License-Identifier: AGPL-3.0-only

package link_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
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

// env is one database with the log, the projection and the link registry,
// one agent, and gateway instances serving the link on in-memory
// listeners.
type env struct {
	t        *testing.T
	ctx      context.Context
	db       *storetest.DB
	store    *eventstore.Store
	dir      *directory
	agent    string
	clock    *clock
	mu       sync.Mutex
	gateways map[string]*gateway
}

type gateway struct {
	srv *link.Server
	lis *bufconn.Listener
}

func newEnv(t *testing.T) *env {
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: livefacts.MigrationService, FS: livefacts.Migrations()},
		storetest.Migrations{Service: inbox.MigrationService, FS: inbox.Migrations()},
	)
	clk := &clock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)}
	e := &env{
		t: t, ctx: context.Background(), db: db,
		store:    db.Store(eventstore.Options{Now: clk.Now}, projection.Apply),
		agent:    ids.New("agt"),
		clock:    clk,
		gateways: map[string]*gateway{},
		dir:      &directory{live: &linkv1.AgentLive{Live: version("c1", "claude-opus-5-5"), SelfEdit: true, Packs: 1}},
	}
	e.apiAppend(e.apiEvent("agent.lifecycle.created", nil, &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{
		AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{TemplateVersion: ptr(int64(1)), Metadata: &structpb.Struct{}},
	}}))
	return e
}

func version(commit, model string) *linkv1.Version {
	return &linkv1.Version{Commit: commit, Message: "Change",
		Definition: &linkv1.Definition{Harness: "claude-code", Config: &corev1.Config{Model: &model}, Instructions: "AGENTS.md"}}
}

// commit makes a version live, as an accepted commit does.
func (e *env) commit(commit, model string) *corev1.Event {
	e.t.Helper()
	e.dir.set(&linkv1.AgentLive{Live: version(commit, model), SelfEdit: true, Packs: 2})
	return e.apiEvent("agent.commit.accepted", nil, &corev1.EventData{Data: &corev1.EventData_AgentCommitAccepted{AgentCommitAccepted: &corev1.AgentCommitAcceptedData{
		Commit: commit, Message: "Change", Files: []string{"paddock.yaml"}, Author: &corev1.CommitAuthor{Kind: "developer"}}}})
}

// gateway starts a gateway instance named name, reachable at the address
// name, that accepts every credential.
func (e *env) gateway(name string) *link.Server {
	return e.gatewayWith(name, nil)
}

// gatewayWith is gateway with options changed by edit.
func (e *env) gatewayWith(name string, edit func(*link.Options)) *link.Server {
	e.mu.Lock()
	defer e.mu.Unlock()
	if g, ok := e.gateways[name]; ok {
		return g.srv
	}
	opts := link.Options{
		Store: e.store, Pool: e.db.Pool, Instance: name, Address: name, Directory: e.dir, Inbox: noInbox{},
		DaemonRelease:     &linkv1.DaemonRelease{Version: "0.1.0", Url: "https://example.com/paddockd"},
		Identify:          func(context.Context) (string, error) { return e.agent, nil },
		Sandbox:           func(context.Context, string) (link.Sandbox, error) { return link.Sandbox{}, nil },
		ModelEndpoints:    func(context.Context, string) (map[string]*linkv1.ModelEndpoint, error) { return nil, nil },
		Usage:             func(context.Context, string) (*linkv1.AgentUsage, error) { return nil, nil },
		Dial:              e.dialLink,
		Now:               e.clock.Now,
		HeartbeatInterval: 20 * time.Millisecond,
	}
	if edit != nil {
		edit(&opts)
	}
	srv := link.New(opts)
	lis := bufconn.Listen(1 << 20)
	g := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	srv.Register(g)
	go g.Serve(lis)
	e.t.Cleanup(g.Stop)
	e.gateways[name] = &gateway{srv: srv, lis: lis}
	return srv
}

// noInbox is the inbox of an agent without entries.
type noInbox struct{ link.Inbox }

func (noInbox) RunLimits() *linkv1.RunLimits { return nil }

func (noInbox) Connected(context.Context, pgx.Tx, string, []*linkv1.InboxRunRef, bool) error {
	return nil
}

func (noInbox) Serve(ctx context.Context, _ string, _ int64, _ time.Time, _ func(*linkv1.GatewayFrame) bool) error {
	<-ctx.Done()
	return nil
}

func (e *env) conn(address string) *grpc.ClientConn {
	e.mu.Lock()
	g := e.gateways[address]
	e.mu.Unlock()
	if g == nil {
		e.t.Fatalf("no gateway %s", address)
	}
	cc, err := grpc.NewClient("passthrough:///"+address,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return g.lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(server.MaxMessage), grpc.MaxCallSendMsgSize(server.MaxMessage)))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cc.Close() })
	return cc
}

func (e *env) dialLink(address string) (linkv1.LinkClient, error) {
	return linkv1.NewLinkClient(e.conn(address)), nil
}

func (e *env) log() eventstore.Log { return e.store.Log(e.agent) }

// apiEvent builds an event another writer (the api, the inbox, the
// runtime) appends.
func (e *env) apiEvent(typ string, session *string, data *corev1.EventData) *corev1.Event {
	return &corev1.Event{Id: ids.New("evt"), Type: typ, SessionId: session, Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}, OccurredAt: nowString(), Data: data}
}

func (e *env) apiAppend(events ...*corev1.Event) {
	e.t.Helper()
	storetest.Append(e.t, e.log(), events...)
}

func (e *env) createSession() string {
	e.t.Helper()
	s := ids.New("ses")
	e.apiAppend(e.apiEvent("session.lifecycle.created", &s, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{
		SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{
			Harness: "claude-code", Config: &corev1.LayerConfig{Model: ptr("claude-opus-5-5")}, Metadata: &structpb.Struct{}, Cwd: ptr("/work"),
		},
	}}))
	return s
}

// queueUser appends a user message for session s, as a send does, and
// returns the message.queued event's id and the message id.
func (e *env) queueUser(s, text string) (eventID, messageID string) {
	e.t.Helper()
	m := userText(text)
	ev := e.apiEvent("message.queued", &s, &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}})
	e.apiAppend(ev)
	return ev.Id, m.GetId()
}

func (e *env) stop(s string) {
	e.t.Helper()
	e.apiAppend(e.apiEvent("message.queued", &s, queuedData(&corev1.Message{Id: ids.New("msg"), Kind: "user.stop", Content: &corev1.Message_Stop{Stop: &corev1.StopContent{}}})))
}

func (e *env) fold(session string) *view.Fold {
	e.t.Helper()
	f, err := projection.LoadView(e.ctx, e.db.Pool, session, math.MaxInt64, e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return f
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Pool.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) head() eventstore.Head {
	e.t.Helper()
	h, err := e.log().Head(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

// events reads the log after offset after.
func (e *env) events(after int64) []*corev1.Event {
	e.t.Helper()
	events, _, err := e.log().Read(e.ctx, eventstore.ReadOptions{After: after, Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	return events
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
	e      *env
	stream linkv1.DaemonGateway_ConnectClient
	cancel context.CancelFunc
	frames chan *linkv1.GatewayFrame
	end    chan error
	held   []*linkv1.GatewayFrame
	frame  uint64
	hello  *linkv1.Hello
}

func hello(agent, instance string, start linkv1.Start) *linkv1.Hello {
	return &linkv1.Hello{AgentId: agent, DaemonVersion: "0.1.0", ProtocolVersion: link.ProtocolVersion, InstanceId: instance, Start: start}
}

// dial opens a stream to gateway gw and sends h.
func (e *env) dial(gw string, h *linkv1.Hello) *daemon {
	e.t.Helper()
	e.gateway(gw)
	ctx, cancel := context.WithCancel(e.ctx)
	stream, err := linkv1.NewDaemonGatewayClient(e.conn(gw)).Connect(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	d := &daemon{t: e.t, e: e, stream: stream, cancel: cancel, frames: make(chan *linkv1.GatewayFrame, 1024), end: make(chan error, 1), hello: h}
	e.t.Cleanup(cancel)
	go func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				d.end <- err
				close(d.frames)
				return
			}
			d.frames <- f
		}
	}()
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: h}})
	return d
}

// connect dials gw and returns the daemon with its Welcome.
func (e *env) connect(gw string, h *linkv1.Hello) (*daemon, *welcome) {
	e.t.Helper()
	d := e.dial(gw, h)
	return d, d.welcomed()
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

func changed(f *linkv1.GatewayFrame) bool { return f.GetSessionChanged() != nil }

func hasQueued(f *linkv1.GatewayFrame) bool {
	return len(f.GetSessionChanged().GetSession().GetQueued()) > 0
}

// queued waits for a session's next message.
func (d *daemon) queued() (session string, q *linkv1.Queued) {
	d.t.Helper()
	st := d.next(hasQueued).GetSessionChanged().GetSession()
	if len(st.GetQueued()) != 1 {
		d.t.Fatalf("%d messages came at once, want one: %v", len(st.GetQueued()), st)
	}
	return st.GetSessionId(), st.GetQueued()[0]
}

func (d *daemon) send(f *linkv1.DaemonFrame) {
	d.t.Helper()
	if err := d.stream.Send(f); err != nil {
		d.t.Fatalf("send: %v", err)
	}
}

// next returns the first frame that matches, holding the others for later
// calls.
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
		case f, ok := <-d.frames:
			if !ok {
				d.t.Fatalf("the stream ended while a frame was awaited: %v", d.endErr())
			}
			if match(f) {
				return f
			}
			d.held = append(d.held, f)
		case <-timeout:
			d.t.Fatalf("no awaited frame within %v; held %v", wait, d.held)
		}
	}
}

// none checks that no frame matching arrives within a short while.
func (d *daemon) none(match func(*linkv1.GatewayFrame) bool) {
	d.t.Helper()
	for _, f := range d.held {
		if match(f) {
			d.t.Fatalf("unexpected frame %v", f)
		}
	}
	timeout := time.After(500 * time.Millisecond)
	for {
		select {
		case f, ok := <-d.frames:
			if !ok {
				return
			}
			if match(f) {
				d.t.Fatalf("unexpected frame %v", f)
			}
			d.held = append(d.held, f)
		case <-timeout:
			return
		}
	}
}

// ended waits for the stream's end and returns its error; nil for a clean
// end.
func (d *daemon) ended() error {
	d.t.Helper()
	for {
		select {
		case _, ok := <-d.frames:
			if !ok {
				if err := d.endErr(); !errors.Is(err, io.EOF) {
					return err
				}
				return nil
			}
		case <-time.After(wait):
			d.t.Fatal("the stream did not end")
		}
	}
}

func (d *daemon) endErr() error {
	err := <-d.end
	d.end <- err
	return err
}

func (d *daemon) close() {
	d.stream.CloseSend()
	d.cancel()
}

func ackOf(frame uint64) func(*linkv1.GatewayFrame) bool {
	return func(f *linkv1.GatewayFrame) bool { return f.GetAck() != nil && f.GetAck().GetUpToFrame() == frame }
}

// stored sends a stored frame numbered next on this connection and returns
// its ack.
func (d *daemon) stored(build func(frame uint64) *linkv1.DaemonFrame) *linkv1.Ack {
	d.t.Helper()
	d.frame++
	d.send(build(d.frame))
	return d.next(ackOf(d.frame)).GetAck()
}

func (d *daemon) append(events ...*linkv1.Event) *linkv1.Ack {
	d.t.Helper()
	return d.stored(func(n uint64) *linkv1.DaemonFrame {
		return &linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Append{Append: &linkv1.Append{Frame: n, Events: events}}}
	})
}

// appended sends an Append and fails unless it is acked without rejection.
func (d *daemon) appended(events ...*linkv1.Event) {
	d.t.Helper()
	if a := d.append(events...); len(a.GetRejected()) > 0 {
		d.t.Fatalf("frame rejected: %v", a.GetRejected())
	}
}

func (d *daemon) rejected(events ...*linkv1.Event) string {
	d.t.Helper()
	a := d.append(events...)
	if len(a.GetRejected()) != 1 || a.GetRejected()[0].GetFrame() != d.frame {
		d.t.Fatalf("frame %d acked %v, want it rejected", d.frame, a)
	}
	return a.GetRejected()[0].GetReason()
}

// Daemon event builders.

type evOpt func(*linkv1.Event)

func onTurn(thread, turn string) evOpt {
	return func(e *linkv1.Event) { e.ThreadId, e.TurnId = &thread, &turn }
}
func caused(id string) evOpt   { return func(e *linkv1.Event) { e.Cause = &id } }
func byActor(a string) evOpt   { return func(e *linkv1.Event) { e.Actor = &corev1.Actor{Kind: a} } }
func inSession(s string) evOpt { return func(e *linkv1.Event) { e.SessionId = &s } }
func withID(id string) evOpt   { return func(e *linkv1.Event) { e.Id = id } }
func ptr[T any](v T) *T        { return &v }
func nowString() string        { return corejson.FormatTime(time.Now()) }
func dev(typ string, data *corev1.EventData, opts ...evOpt) *linkv1.Event {
	e := &linkv1.Event{Id: ids.New("evt"), Type: typ, Actor: &corev1.Actor{Kind: "agent"}, OccurredAt: nowString(), Data: data}
	for _, o := range opts {
		o(e)
	}
	return e
}

func userText(text string) *corev1.Message {
	return &corev1.Message{Id: ids.New("msg"), Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}, Metadata: &structpb.Struct{}}
}

func systemNotice(reason string) *corev1.Message {
	return &corev1.Message{Id: ids.New("msg"), Kind: "system", Content: &corev1.Message_System{System: &corev1.SystemContent{Text: "continue", Reason: reason}}, Metadata: &structpb.Struct{}}
}

func assistantText(text string) *corev1.Message {
	return &corev1.Message{Id: ids.New("msg"), Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: text}}, Metadata: &structpb.Struct{}}
}

func turnStarted(origin string, continues *string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: &origin, Triggers: []*corev1.Trigger{}, Continues: continues}}}
}

func turnEnded(outcome string, reason *string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: outcome, Reason: reason}}}
}

func threadStarted(kind string, harnessSession *string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: kind, HarnessSessionId: harnessSession}}}
}

func accepted(messageID string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: messageID}}}
}

func created(m *corev1.Message) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: m}}}
}

func queuedData(m *corev1.Message) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}
}

func rebootedData(reason string) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: reason}}}
}

// openTurn has the daemon start a main turn in session s that takes the
// queued message, and returns the turn id.
func (d *daemon) openTurn(s, queuedEvent, messageID string) string {
	d.t.Helper()
	turn := ids.New("trn")
	d.appended(
		dev("session.turn.started", turnStarted("user", nil), inSession(s), onTurn("main", turn)),
		dev("message.accepted", accepted(messageID), inSession(s), onTurn("main", turn), caused(queuedEvent), byActor("user")),
	)
	return turn
}

func code(err error) string { return status.Code(err).String() }

func (e *env) setPaused(paused bool) {
	e.t.Helper()
	if err := projection.SetDeliveryPaused(e.ctx, e.db.Pool, e.agent, paused); err != nil {
		e.t.Fatal(err)
	}
}
