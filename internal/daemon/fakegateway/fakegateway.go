// SPDX-License-Identifier: AGPL-3.0-only

package fakegateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	platform "github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const Protocol = 3

var daemonTypes = map[string]bool{
	"agent.commit.start_failed":     true,
	"agent.sandbox.rebooted":        true,
	"agent.setup.completed":         true,
	"agent.setup.failed":            true,
	"session.thread.started":        true,
	"session.thread.ended":          true,
	"session.thread.killed":         true,
	"session.turn.started":          true,
	"session.turn.ended":            true,
	"session.task.started":          true,
	"session.task.ended":            true,
	"session.task.killed":           true,
	"session.context.compacted":     true,
	"session.error.raised":          true,
	"session.run.ended":             true,
	"session.model_message.stopped": true,
	"session.harness.changed":       true,
	"session.harness.emitted":       true,
	"session.config.applied":        true,
	"session.question.asked":        true,
	"message.queued":                true,
	"message.accepted":              true,
	"message.cancelled":             true,
	"message.created":               true,
}

var actorTypes = map[string]bool{"user": true, "service": true, "external": true, "agent": true, "system": true}

type Logged struct {
	Seq      int
	Event    *linkv1.Event
	ByDaemon bool
}

func (l Logged) Type() string { return l.Event.GetType() }

func (l Logged) String() string {
	e := l.Event
	var b strings.Builder
	b.WriteString(e.GetType())
	if e.ThreadId != nil {
		b.WriteString(" " + e.GetThreadId())
	}
	switch d := e.GetData().GetData().(type) {
	case *corev1.EventData_SessionTurnStarted:
		if d.SessionTurnStarted.Origin != nil {
			b.WriteString(" origin=" + d.SessionTurnStarted.GetOrigin())
		}
		if d.SessionTurnStarted.Continues != nil {
			b.WriteString(" continues")
		}
	case *corev1.EventData_SessionTurnEnded:
		b.WriteString(" " + d.SessionTurnEnded.GetOutcome())
		if d.SessionTurnEnded.Reason != nil {
			b.WriteString(" " + d.SessionTurnEnded.GetReason())
		}
		if d.SessionTurnEnded.Summary == nil {
			b.WriteString(" summary=null")
		}
	case *corev1.EventData_SessionThreadEnded:
		b.WriteString(" " + d.SessionThreadEnded.GetOutcome())
	case *corev1.EventData_SessionContextCompacted:
		b.WriteString(" " + d.SessionContextCompacted.GetTrigger())
	case *corev1.EventData_MessageQueued:
		m := d.MessageQueued.GetMessage()
		b.WriteString(" " + m.GetKind())
		if s := m.GetSystem(); s != nil {
			b.WriteString(" " + s.GetReason())
		}
		if t := m.GetText(); t != nil {
			b.WriteString(" " + t.GetText())
		}
	case *corev1.EventData_MessageAccepted:
		b.WriteString(" " + d.MessageAccepted.GetMessageId())
	case *corev1.EventData_MessageCancelled:
		b.WriteString(" " + d.MessageCancelled.GetMessageId() + " " + d.MessageCancelled.GetReason())
	case *corev1.EventData_MessageCreated:
		b.WriteString(" " + d.MessageCreated.GetMessage().GetKind())
		if state := d.MessageCreated.GetState(); state != "complete" {
			b.WriteString(" " + state)
		}
	case *corev1.EventData_SessionConfigApplied:
		b.WriteString(" version=" + strings.TrimLeft(d.SessionConfigApplied.GetCommit(), "0"))
		for _, c := range Changes(d.SessionConfigApplied) {
			b.WriteString(" " + c.Change + ":" + c.Action)
			if c.Error != nil {
				b.WriteString("!")
			}
		}
	case *corev1.EventData_AgentSetupFailed:
		b.WriteString(" " + d.AgentSetupFailed.GetMessage())
	case *corev1.EventData_AgentCommitStartFailed:
		f := d.AgentCommitStartFailed
		fmt.Fprintf(&b, " version=%s %s %d %s", strings.TrimLeft(f.GetCommit(), "0"), f.GetSessionId(), f.GetAttempt(), f.GetError().GetMessage())
	}
	return b.String()
}

type Gateway struct {
	t       testing.TB
	agentID string
	lis     *bufconn.Listener
	srv     *grpc.Server
	cc      *grpc.ClientConn

	mu             sync.Mutex
	changed        chan struct{}
	protocol       uint32
	epoch          uint64
	resumes        uint64
	lastInstance   string
	proj           *projection
	log            []Logged
	reboot         *linkv1.Reboot
	agentLive      *linkv1.AgentLive
	versions       []*linkv1.Version
	versionReports []*linkv1.ReportVersionRequest
	reportsDown    error
	keepFailed     bool
	agentUsage     *linkv1.AgentUsage
	endpoints      map[string]*linkv1.ModelEndpoint
	conn           *conn
	hellos         []*linkv1.Hello
	welcomes       int
	heartbeats     int
	fetched        string
	live           []*linkv1.DaemonFrame
	reports        []*linkv1.LiveReport
	harnessReports []*linkv1.HarnessReport
	frames         []*linkv1.DaemonFrame
	violations     []string
	expected       []string
	rejected       []*linkv1.Rejected
	holdAcks       bool
	holdLive       bool
	holdPacks      bool
	requests       map[string]chan *linkv1.Reply
	rebootInstance string
	release        *linkv1.DaemonRelease
	down           bool
	retired        map[string]bool
	appliedKeys    map[string]bool
	usedEventIDs   map[string]bool
	inbox          inbox
	directory      *directory
}

type conn struct {
	stream  grpc.BidiStreamingServer[linkv1.DaemonFrame, linkv1.GatewayFrame]
	sendMu  sync.Mutex
	expect  uint64
	cancel  context.CancelFunc
	welcome bool
	heldAck *linkv1.Ack
}

func New(t testing.TB, agentID string) *Gateway {
	g := &Gateway{
		t:            t,
		agentID:      agentID,
		changed:      make(chan struct{}),
		protocol:     Protocol,
		proj:         newProjection(),
		requests:     map[string]chan *linkv1.Reply{},
		retired:      map[string]bool{},
		appliedKeys:  map[string]bool{},
		usedEventIDs: map[string]bool{},
		agentLive:    &linkv1.AgentLive{SelfEdit: true},
	}
	g.SetConfig(&corev1.Config{})
	g.lis = bufconn.Listen(1 << 20)
	g.srv = platform.NewGRPCServer(slog.New(slog.DiscardHandler))
	linkv1.RegisterDaemonGatewayServer(g.srv, &server{g: g})
	go func() { _ = g.srv.Serve(g.lis) }()
	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return g.lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(platform.MaxMessage), grpc.MaxCallSendMsgSize(platform.MaxMessage)))
	if err != nil {
		t.Fatalf("fakegateway: client: %v", err)
	}
	g.cc = cc
	t.Cleanup(g.Close)
	return g
}

func (g *Gateway) Client() linkv1.DaemonGatewayClient { return linkv1.NewDaemonGatewayClient(g.cc) }

func (g *Gateway) Serve(ln net.Listener) {
	go func() { _ = g.srv.Serve(ln) }()
}

func (g *Gateway) Close() {
	g.mu.Lock()
	srv := g.srv
	g.srv = nil
	g.mu.Unlock()
	if srv == nil {
		return
	}
	_ = g.cc.Close()
	srv.Stop()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, v := range g.violations {
		if !slices.ContainsFunc(g.expected, func(e string) bool { return strings.Contains(v, e) }) {
			g.t.Errorf("fakegateway: violation: %s", v)
		}
	}
}

func (g *Gateway) ExpectViolation(substr string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.expected = append(g.expected, substr)
}

func (g *Gateway) Violations() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.violations)
}

func (g *Gateway) violate(format string, args ...any) {
	g.violations = append(g.violations, fmt.Sprintf(format, args...))
	g.notify()
}

func (g *Gateway) notify() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *Gateway) SetProtocol(v uint32) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.protocol = v
}

func (g *Gateway) SetSandboxResumes(n uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resumes = n
}

func (g *Gateway) HoldAcks(hold bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.holdAcks = hold
	if c := g.conn; !hold && c != nil && c.heldAck != nil {
		a := c.heldAck
		c.heldAck = nil
		g.sendLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Ack{Ack: a}})
	}
}

func (g *Gateway) Disconnect() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn != nil {
		g.conn.cancel()
	}
}

func (g *Gateway) Connected() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.conn != nil && g.conn.welcome
}

func (g *Gateway) Hellos() []*linkv1.Hello {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.hellos)
}

func (g *Gateway) Welcomes() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.welcomes
}

func (g *Gateway) Heartbeats() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.heartbeats
}

// Fetched is the release that the last heartbeat of this connection names.
func (g *Gateway) Fetched() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fetched
}

func (g *Gateway) Update() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Update{Update: &linkv1.Update{}}})
}

func (g *Gateway) Live() []*linkv1.DaemonFrame {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.live)
}

// LiveReports are those with facts.
func (g *Gateway) LiveReports() []*linkv1.LiveReport {
	return g.reported(func(r *linkv1.LiveReport) bool { return r.Facts != nil })
}

// WorkReports are those of a session that have what its harness says of its work.
func (g *Gateway) WorkReports(sessionID string) []*linkv1.LiveReport {
	return g.reported(func(r *linkv1.LiveReport) bool { return r.SessionId == sessionID && r.Work != nil })
}

func (g *Gateway) reported(which func(*linkv1.LiveReport) bool) []*linkv1.LiveReport {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(g.reports), func(r *linkv1.LiveReport) bool { return !which(r) })
}

func (g *Gateway) HarnessReports() []*linkv1.HarnessReport {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.harnessReports)
}

func (g *Gateway) Frames() []*linkv1.DaemonFrame {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.frames)
}

func (g *Gateway) Rejected() []*linkv1.Rejected {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.rejected)
}

func (g *Gateway) Log() []Logged {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.log)
}

func (g *Gateway) SessionLog(sessionID string) []string {
	var out []string
	for _, l := range g.Log() {
		if l.Event.GetSessionId() == sessionID {
			out = append(out, l.String())
		}
	}
	return out
}

func (g *Gateway) Queued(sessionID string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.proj.sessions[sessionID]
	if s == nil {
		return nil
	}
	var out []string
	for _, q := range s.queued {
		out = append(out, q.GetMessage().GetId())
	}
	return out
}

// QueuedEvent is the id of the message.queued of a message that waits.
func (g *Gateway) QueuedEvent(sessionID, messageID string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.proj.sessions[sessionID].queuedByID(messageID).GetEventId()
}

func (g *Gateway) MainTurn(sessionID string) *linkv1.MainTurn {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.proj.sessions[sessionID]
	if s == nil || s.mainTurn == nil {
		return nil
	}
	return proto.Clone(s.mainTurn).(*linkv1.MainTurn)
}

func (g *Gateway) Wait(cond func() bool) {
	g.t.Helper()
	deadline := time.After(time.Minute)
	for {
		g.mu.Lock()
		ch := g.changed
		g.mu.Unlock()
		if cond() {
			return
		}
		select {
		case <-ch:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			g.t.Fatalf("fakegateway: condition not reached; log:\n%s", strings.Join(g.allLines(), "\n"))
		}
	}
}

func (g *Gateway) WaitLog(sessionID, line string) {
	g.t.Helper()
	g.Wait(func() bool { return slices.Contains(g.SessionLog(sessionID), line) })
}

func (g *Gateway) allLines() []string {
	var out []string
	for _, l := range g.Log() {
		out = append(out, l.Event.GetSessionId()+": "+l.String())
	}
	for _, v := range g.Violations() {
		out = append(out, "VIOLATION: "+v)
	}
	return out
}

func now() string { return corejson.FormatTime(time.Now()) }

func (g *Gateway) appendLocked(e *linkv1.Event, byDaemon bool) {
	g.log = append(g.log, Logged{Seq: len(g.log) + 1, Event: e, ByDaemon: byDaemon})
	g.notify()
}

func (g *Gateway) OpenSession(sessionID string, systemPrompt string) {
	g.OpenHarnessSession(sessionID, "claude-code", systemPrompt)
}

func (g *Gateway) OpenHarnessSession(sessionID, harness, systemPrompt string) {
	g.openSession(&linkv1.SessionState{SessionId: sessionID, Harness: harness, Config: &corev1.LayerConfig{}}, systemPrompt)
}

// OpenSessionIn opens a Claude Code session whose cwd is cwd.
func (g *Gateway) OpenSessionIn(sessionID, cwd string) {
	g.openSession(&linkv1.SessionState{SessionId: sessionID, Harness: "claude-code", Config: &corev1.LayerConfig{}, Cwd: proto.String(cwd)}, "")
}

// OpenNamedSession opens a Claude Code session with an external id.
func (g *Gateway) OpenNamedSession(sessionID, name string) {
	g.openSession(&linkv1.SessionState{SessionId: sessionID, Harness: "claude-code", Config: &corev1.LayerConfig{}, Name: &name}, "")
}

func (g *Gateway) openSession(st *linkv1.SessionState, systemPrompt string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if systemPrompt != "" {
		st.SystemPrompt = proto.String(systemPrompt)
	}
	s := g.proj.add(st)
	g.appendLocked(&linkv1.Event{Id: ids.New("evt"), Type: "session.lifecycle.created", SessionId: proto.String(st.GetSessionId()),
		Actor: &corev1.Actor{Kind: "user"}, OccurredAt: now(),
		Data: &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{Harness: st.Harness, Config: &corev1.LayerConfig{}}}}}, false)
	g.sendWelcomedLocked(changed(s, nil, s.queued))
}

// changed is a session with what an event of the log changed in it.
func changed(s *session, configCause *string, queued []*linkv1.Queued, answers ...*linkv1.Answer) *linkv1.GatewayFrame {
	st := s.state()
	st.Queued, st.Answers = slices.Clone(queued), answers
	return &linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_SessionChanged{SessionChanged: &linkv1.SessionChanged{Session: st, ConfigCause: configCause}}}
}

func (g *Gateway) SetSessionSettings(sessionID string, config *corev1.Config) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	own := Layer(config)
	g.proj.sessions[sessionID].config = own
	id := ids.New("evt")
	g.appendLocked(&linkv1.Event{Id: id, Type: "session.config.updated", SessionId: proto.String(sessionID),
		Actor: &corev1.Actor{Kind: "user"}, OccurredAt: now(),
		Data: &corev1.EventData{Data: &corev1.EventData_SessionConfigUpdated{SessionConfigUpdated: &corev1.SessionConfigUpdatedData{To: own}}}}, false)
	g.sendWelcomedLocked(changed(g.proj.sessions[sessionID], &id, nil))
	return id
}

func (g *Gateway) LastApplied(sessionID string) *corev1.Config {
	g.mu.Lock()
	defer g.mu.Unlock()
	return proto.CloneOf(g.proj.sessions[sessionID].lastApplied)
}

func (g *Gateway) SetHarnessSessionID(sessionID, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.proj.sessions[sessionID].harnessSessionID = proto.String(id)
}

func (g *Gateway) Answer(sessionID, questionID string, answers map[string]*corev1.QuestionAnswer) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.proj.sessions[sessionID]
	q := s.questions[questionID]
	if q == nil || q.answer != nil || s.endedTurns[q.turn] {
		return false
	}
	id := ids.New("evt")
	g.appendLocked(&linkv1.Event{Id: id, Type: "session.question.answered", SessionId: proto.String(sessionID),
		ThreadId: proto.String(q.thread), TurnId: proto.String(q.turn), Actor: &corev1.Actor{Kind: "user"}, OccurredAt: now(),
		Data: &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{
			QuestionId: questionID, By: "user", Answers: answers}}}}, false)
	q.answer = &linkv1.Answer{SessionId: sessionID, QuestionId: questionID, Answers: answers, EventId: id}
	g.sendWelcomedLocked(changed(s, nil, nil, q.answer))
	return true
}

func (g *Gateway) SendAnswer(a *linkv1.Answer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sendWelcomedLocked(changed(g.proj.sessions[a.GetSessionId()], nil, nil, a))
}

func (g *Gateway) DeleteSession(sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.proj.sessions[sessionID]
	s.deleted = true
	id := ids.New("evt")
	g.appendLocked(&linkv1.Event{Id: id, Type: "session.lifecycle.deleted", SessionId: proto.String(sessionID),
		Actor: &corev1.Actor{Kind: "user"}, OccurredAt: now(),
		Data: &corev1.EventData{Data: &corev1.EventData_SessionLifecycleDeleted{SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}}}, false)
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_SessionDeleted{SessionDeleted: &linkv1.SessionDeleted{SessionId: sessionID, EventId: id}}})
}

func (g *Gateway) UserText(sessionID, text string, attachments ...*corev1.Attachment) string {
	return g.QueueMessage(sessionID, &corev1.Message{Id: ids.New("msg"), Kind: "user.text",
		Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text, Attachments: attachments}}, Metadata: &structpb.Struct{}}, &corev1.Actor{Kind: "user", Id: proto.String("usr_1")})
}

func (g *Gateway) UserStop(sessionID string) string {
	return g.QueueMessage(sessionID, &corev1.Message{Id: ids.New("msg"), Kind: "user.stop",
		Content: &corev1.Message_Stop{Stop: &corev1.StopContent{CancelQueued: true}}, Metadata: &structpb.Struct{}}, &corev1.Actor{Kind: "user", Id: proto.String("usr_1")})
}

func (g *Gateway) UserStopTarget(sessionID string, target *corev1.StopContent) string {
	return g.QueueMessage(sessionID, &corev1.Message{Id: ids.New("msg"), Kind: "user.stop",
		Content: &corev1.Message_Stop{Stop: target}, Metadata: &structpb.Struct{}}, &corev1.Actor{Kind: "user", Id: proto.String("usr_1")})
}

func (g *Gateway) UserCompact(sessionID string) string {
	return g.QueueMessage(sessionID, &corev1.Message{Id: ids.New("msg"), Kind: "user.compact",
		Content: &corev1.Message_Compact{Compact: &corev1.CompactContent{}}, Metadata: &structpb.Struct{}}, &corev1.Actor{Kind: "user", Id: proto.String("usr_1")})
}

// InboxText queues a message that the function of an inbox entry sent for one of its events.
func (g *Gateway) InboxText(sessionID, entry string, event int64, text string) string {
	return g.queueMessage(sessionID, &corev1.Message{Id: ids.New("msg"), Kind: "user.text",
		Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}, Metadata: &structpb.Struct{}}, &corev1.Actor{Kind: "external", Id: &entry}, &event)
}

func (g *Gateway) QueueMessage(sessionID string, m *corev1.Message, actor *corev1.Actor) string {
	return g.queueMessage(sessionID, m, actor, nil)
}

func (g *Gateway) queueMessage(sessionID string, m *corev1.Message, actor *corev1.Actor, inboxEvent *int64) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := &linkv1.Event{Id: ids.New("evt"), Type: "message.queued", SessionId: proto.String(sessionID), Actor: actor, OccurredAt: now(),
		Data: &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}}
	s := g.proj.sessions[sessionID]
	q := s.queue(e)
	q.InboxEvent = inboxEvent
	g.appendLocked(e, false)
	g.sendWelcomedLocked(changed(s, nil, []*linkv1.Queued{q}))
	return m.GetId()
}

func (g *Gateway) SandboxChange(reason string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := ids.New("evt")
	e := &linkv1.Event{Id: id, Actor: &corev1.Actor{Kind: "system"}, OccurredAt: now(), Data: &corev1.EventData{}}
	if reason == "recreated" {
		e.Type = "agent.sandbox.recreated"
		e.Data.Data = &corev1.EventData_AgentSandboxRecreated{AgentSandboxRecreated: &corev1.AgentSandboxRecreatedData{}}
	} else {
		e.Type = "agent.sandbox.rolled_back"
		e.Data.Data = &corev1.EventData_AgentSandboxRolledBack{AgentSandboxRolledBack: &corev1.AgentSandboxRolledBackData{SnapshotAt: now()}}
	}
	g.appendLocked(e, false)
	for _, s := range g.proj.sessions {
		untold := s.sandboxChange.GetReason() == "recreated" && !s.sandboxChange.GetNoticed()
		if s.deleted || reason == "rolled_back" && untold {
			continue
		}
		s.sandboxChange = &linkv1.SandboxChange{EventId: id, Reason: reason}
	}
	return id
}

func (g *Gateway) Request(q linkv1.Query, deadline time.Time, wait time.Duration) *linkv1.Reply {
	id := ids.New("req")
	ch := make(chan *linkv1.Reply, 1)
	g.mu.Lock()
	g.requests[id] = ch
	g.sendWelcomedLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Request{Request: &linkv1.Request{
		RequestId: id, Query: q, Deadline: timestamppb.New(deadline)}}})
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.requests, id)
		g.mu.Unlock()
	}()
	select {
	case r := <-ch:
		return r
	case <-time.After(wait):
		return nil
	}
}

func (g *Gateway) Reboot(reason string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn != nil {
		g.conn.cancel()
	}
	id := ids.New("evt")
	g.appendLocked(&linkv1.Event{Id: id, Type: "agent.sandbox.rebooted", Actor: &corev1.Actor{Kind: "system"}, OccurredAt: now(),
		Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: reason}}}}, false)
	g.reboot = &linkv1.Reboot{EventId: id, Reason: reason}
	g.rebootInstance = ""
	return id
}

// SandboxFailed is the end of the runtime's attempts to reboot a hung daemon: the sandbox is paused, and every open main
// turn ends with it, by the rule of the lifecycle's AppendSandboxEvent.
func (g *Gateway) SandboxFailed() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn != nil {
		g.conn.cancel()
	}
	id := ids.New("evt")
	system := &corev1.Actor{Kind: "system"}
	g.appendLocked(&linkv1.Event{Id: id, Type: "agent.sandbox.failed", Actor: system, OccurredAt: now(),
		Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxFailed{AgentSandboxFailed: &corev1.AgentSandboxFailedData{Reason: "daemon_hung"}}}}, false)
	for _, sid := range g.proj.order {
		s := g.proj.sessions[sid]
		if s.deleted || s.mainTurn == nil || s.mainTurn.End != nil {
			continue
		}
		end, actor, cause := &corev1.SessionTurnEndedData{Outcome: "interrupted", Reason: proto.String("daemon_hung")}, system, id
		if stop := s.stop(); stop != nil {
			end, actor, cause = &corev1.SessionTurnEndedData{Outcome: "stopped"}, stop.GetActor(), stop.GetEventId()
		}
		g.writeLocked(&linkv1.Event{Id: ids.New("evt"), Type: "session.turn.ended", SessionId: proto.String(sid), ThreadId: proto.String("main"),
			TurnId: proto.String(s.mainTurn.GetTurnId()), Actor: actor, Cause: &cause, OccurredAt: now(),
			Data: &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: end}}})
	}
	return id
}

// WriteElsewhere adds events that this daemon does not know, such as those from after the snapshot that its sandbox wakes
// from.
func (g *Gateway) WriteElsewhere(events ...*linkv1.Event) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, e := range events {
		g.writeLocked(e)
	}
}

func (g *Gateway) writeLocked(e *linkv1.Event) {
	if err := g.proj.apply(e); err != nil {
		g.violate("%s: %v", e.GetType(), err)
	}
	g.appendLocked(e, false)
}

func (g *Gateway) Retire(instance string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.retired[instance] = true
}

func (g *Gateway) SetDaemonRelease(version string) {
	g.SetDaemonReleaseAt(version, "https://releases.test/"+version)
}

func (g *Gateway) SetDaemonReleaseAt(version, url string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.release = &linkv1.DaemonRelease{Version: version, Url: url}
}

func (g *Gateway) SetDown(down bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = down
	if down && g.conn != nil {
		g.conn.cancel()
	}
}

func (g *Gateway) sendWelcomedLocked(f *linkv1.GatewayFrame) {
	if g.conn != nil && g.conn.welcome {
		g.sendLocked(f)
	}
}

func (g *Gateway) sendLocked(f *linkv1.GatewayFrame) {
	c := g.conn
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	_ = c.stream.Send(f)
}

type server struct {
	linkv1.UnimplementedDaemonGatewayServer
	g *Gateway
}

func (s *server) Connect(stream grpc.BidiStreamingServer[linkv1.DaemonFrame, linkv1.GatewayFrame]) error {
	return s.g.serve(stream)
}

func (g *Gateway) serve(stream grpc.BidiStreamingServer[linkv1.DaemonFrame, linkv1.GatewayFrame]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	g.mu.Lock()
	if g.down || g.retired[first.GetHello().GetInstanceId()] {
		g.mu.Unlock()
		return status.Error(codes.Unavailable, "fakegateway: down")
	}
	g.frames = append(g.frames, first)
	hello := first.GetHello()
	if hello == nil {
		g.violate("the first frame is %T, not Hello", first.GetFrame())
		g.mu.Unlock()
		return errors.New("no hello")
	}
	g.hellos = append(g.hellos, hello)
	g.notify()
	if hello.GetProtocolVersion() != g.protocol {
		refused := &linkv1.Refused{ProtocolVersion: g.protocol, DaemonRelease: g.release}
		g.mu.Unlock()
		_ = stream.Send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Refused{Refused: refused}})
		return nil
	}
	if hello.GetAgentId() != g.agentID {
		g.violate("Hello.agent_id %q, want %q", hello.GetAgentId(), g.agentID)
	}
	if hello.GetInstanceId() == "" {
		g.violate("Hello without instance_id")
	}
	if g.conn != nil {
		g.conn.cancel()
	}
	ctx, cancel := context.WithCancel(stream.Context())
	c := &conn{stream: stream, expect: 1, cancel: cancel}
	g.conn, g.fetched = c, ""
	g.epoch++
	if hello.GetInstanceId() != g.lastInstance && g.reboot != nil && g.rebootInstance == "" {
		g.rebootInstance = hello.GetInstanceId()
	}
	var reboot *linkv1.Reboot
	if g.rebootInstance == hello.GetInstanceId() {
		reboot = g.reboot
	}
	g.lastInstance = hello.GetInstanceId()
	w := &linkv1.Welcome{ProtocolVersion: g.protocol, Epoch: g.epoch, Reboot: reboot, DaemonRelease: g.release, SandboxResumes: g.resumes,
		AgentLive: proto.CloneOf(g.agentLive), ModelEndpoints: g.endpoints, RunLimits: g.inbox.limits}
	w.AgentLive.Cause = nil
	for _, id := range g.proj.order {
		if s := g.proj.sessions[id]; !s.deleted {
			g.sendLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_SessionChanged{SessionChanged: &linkv1.SessionChanged{Session: s.state()}}})
		}
	}
	g.sendLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Welcome{Welcome: w}})
	if g.agentUsage != nil {
		g.sendLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_AgentUsage{AgentUsage: g.agentUsage}})
	}
	c.welcome = true
	g.welcomes++
	g.notify()
	g.mu.Unlock()

	frames := make(chan *linkv1.DaemonFrame)
	errc := make(chan error, 1)
	go func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				errc <- err
				return
			}
			select {
			case frames <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() {
		g.mu.Lock()
		if g.conn == c {
			g.conn = nil
		}
		g.notify()
		g.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			return err
		case f := <-frames:
			g.mu.Lock()
			if g.conn == c {
				g.frame(c, f)
			}
			g.mu.Unlock()
		}
	}
}

func (g *Gateway) frame(c *conn, f *linkv1.DaemonFrame) {
	g.frames = append(g.frames, f)
	g.notify()
	switch x := f.GetFrame().(type) {
	case *linkv1.DaemonFrame_Hello:
		g.violate("Hello again on a connection")
	case *linkv1.DaemonFrame_Append:
		g.storedNumber(c, x.Append.GetFrame())
		g.appendFrame(c, x.Append)
	case *linkv1.DaemonFrame_Partial:
		g.checkLive(x.Partial.GetSessionId(), x.Partial.GetOccurredAt())
		if x.Partial.GetData().GetMessageId() == "" {
			g.violate("Partial without a message id")
		}
		g.live = append(g.live, f)
	case *linkv1.DaemonFrame_Progress:
		g.checkLive(x.Progress.GetSessionId(), x.Progress.GetOccurredAt())
		g.live = append(g.live, f)
	case *linkv1.DaemonFrame_Reply:
		if ch, ok := g.requests[x.Reply.GetRequestId()]; ok {
			delete(g.requests, x.Reply.GetRequestId())
			ch <- x.Reply
		}
	case *linkv1.DaemonFrame_LiveReport:
		r := x.LiveReport
		if r.Facts != nil {
			g.checkLive(r.SessionId, r.CheckedAt)
		}
		if r.Facts == nil && (r.CheckedAt != "" || r.Work == nil) || r.Work == nil && r.AsOf != nil {
			g.violate("live report %v", r)
		}
		g.reports = append(g.reports, r)
	case *linkv1.DaemonFrame_HarnessReport:
		if _, err := corejson.ParseTime(x.HarnessReport.GetCheckedAt()); err != nil || x.HarnessReport.GetHarness() == "" || x.HarnessReport.GetCommands() == nil {
			g.violate("harness report %v", x.HarnessReport)
		}
		g.harnessReports = append(g.harnessReports, x.HarnessReport)
	case *linkv1.DaemonFrame_Heartbeat:
		g.heartbeats++
		g.fetched = x.Heartbeat.GetRelease()
	default:
		g.violate("unknown daemon frame %T", x)
	}
}

func (g *Gateway) storedNumber(c *conn, n uint64) {
	if n != c.expect {
		g.violate("stored frame number %d, want %d", n, c.expect)
	}
	c.expect = n + 1
}

func (g *Gateway) checkLive(sessionID, at string) {
	s := g.proj.sessions[sessionID]
	if s == nil {
		g.violate("live frame for unknown session %q", sessionID)
	}
	if _, err := corejson.ParseTime(at); err != nil {
		g.violate("live frame time: %v", err)
	}
}

func (g *Gateway) ackLocked(c *conn, frame uint64, rejected *linkv1.Rejected) {
	if c.heldAck == nil {
		c.heldAck = &linkv1.Ack{}
	}
	c.heldAck.UpToFrame = frame
	if rejected != nil {
		c.heldAck.Rejected = append(c.heldAck.Rejected, rejected)
	}
	if g.holdAcks {
		return
	}
	a := c.heldAck
	c.heldAck = nil
	g.sendLocked(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Ack{Ack: a}})
}

func (g *Gateway) appendFrame(c *conn, a *linkv1.Append) {
	if len(a.GetEvents()) == 0 {
		g.violate("frame %d: an empty Append", a.GetFrame())
		g.ackLocked(c, a.GetFrame(), nil)
		return
	}
	key := a.GetEvents()[0].GetId()
	if g.appliedKeys[key] {
		g.ackLocked(c, a.GetFrame(), nil)
		return
	}
	trial := g.proj.clone()
	for _, e := range a.GetEvents() {
		if err := g.check(trial, e); err != nil {
			reason := err.Error()
			if errors.Is(err, errDeleted) {
				reason = "session_deleted"
			} else {
				g.violate("frame %d: %s: %v", a.GetFrame(), e.GetType(), err)
			}
			r := &linkv1.Rejected{Frame: a.GetFrame(), Reason: reason}
			g.rejected = append(g.rejected, r)
			g.ackLocked(c, a.GetFrame(), r)
			return
		}
	}
	g.proj = trial
	g.appliedKeys[key] = true
	var echo []*linkv1.GatewayFrame
	for _, e := range a.GetEvents() {
		g.usedEventIDs[e.GetId()] = true
		g.appendLocked(e, true)
		if e.GetType() == "agent.sandbox.rebooted" {
			g.reboot = &linkv1.Reboot{EventId: e.GetId(), Reason: e.GetData().GetAgentSandboxRebooted().GetReason()}
			g.rebootInstance = g.lastInstance
		}
		if m := e.GetData().GetMessageQueued().GetMessage(); m != nil {
			echo = append(echo, changed(g.proj.sessions[e.GetSessionId()], nil, []*linkv1.Queued{{EventId: e.GetId(), Actor: e.GetActor(), Message: m}}))
		}
	}
	g.ackLocked(c, a.GetFrame(), nil)
	for _, f := range echo {
		g.sendLocked(f)
	}
}

var errDeleted = errors.New("session_deleted")

func (g *Gateway) check(p *projection, e *linkv1.Event) error {
	if !daemonTypes[e.GetType()] {
		return fmt.Errorf("a daemon may not write %s", e.GetType())
	}
	if c := e.GetData().ProtoReflect().WhichOneof(e.GetData().ProtoReflect().Descriptor().Oneofs().ByName("data")); c == nil || string(c.Name()) != strings.ReplaceAll(e.GetType(), ".", "_") {
		return fmt.Errorf("data does not match the type")
	}
	if !strings.HasPrefix(e.GetId(), "evt_") || !ids.Valid("evt", e.GetId()) {
		return fmt.Errorf("event id %q is not evt_ and a ULID", e.GetId())
	}
	if g.usedEventIDs[e.GetId()] {
		return fmt.Errorf("event id %s used before", e.GetId())
	}
	if t, err := corejson.ParseTime(e.GetOccurredAt()); err != nil || corejson.FormatTime(t) != e.GetOccurredAt() {
		return fmt.Errorf("occurred_at %q is not in the log's form", e.GetOccurredAt())
	}
	if !actorTypes[e.GetActor().GetKind()] {
		return fmt.Errorf("actor %v", e.GetActor())
	}
	if _, err := corejson.Marshal(&corev1.Event{Id: e.GetId(), Type: e.GetType(), AgentId: g.agentID,
		SessionId: e.SessionId, ThreadId: e.ThreadId, TurnId: e.TurnId, Actor: e.GetActor(), Cause: e.Cause,
		OccurredAt: e.GetOccurredAt(), RecordedAt: e.GetOccurredAt(), Data: e.GetData()}); err != nil {
		return fmt.Errorf("the log's codec refuses it: %w", err)
	}
	if !strings.HasPrefix(e.GetType(), "agent.") {
		return p.apply(e)
	}
	if e.SessionId != nil {
		return fmt.Errorf("%s with a session", e.GetType())
	}
	if b := e.GetData().GetAgentSandboxRebooted(); b != nil && b.GetReason() != "cold_boot" {
		return fmt.Errorf("a daemon-written agent.sandbox.rebooted must be cold_boot")
	}
	return nil
}
