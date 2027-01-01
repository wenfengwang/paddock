// SPDX-License-Identifier: AGPL-3.0-only

package viewtest

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
)

const (
	agentID    = "agt_1"
	sessionID  = "ses_1"
	mainThread = "main"
)

var (
	start      = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	words      = strings.Fields("the auth handler retries a token refresh before the session cache expires so the login test passes while the fixture loads slowly")
	tools      = []string{"bash", "read", "edit", "grep", "web_fetch"}
	errorTypes = []string{"model_unavailable", "rate_limited", "auth_failed", "context_too_long", "harness_failed"}
	ends       = []string{"completed", "failed", "stopped"}
	kills      = []string{"agent.daemon.upgraded", "agent.sandbox.rebooted", "agent.sandbox.lost", "agent.sandbox.recreated", "agent.sandbox.rolled_back"}
)

type stream struct{ id, kind, text string }

type turn struct {
	thread, id, via string
	items, target   int
	streams         []*stream
	calls           []string
	questions       []string
	failed          *corev1.HarnessError
}

type thread struct {
	id, parent, call, spawnedIn string
	background, ended           bool
	open, zombie                *turn
}

type queued struct {
	id     string
	files  int
	system bool
}

type task struct{ id, thread string }

type gen struct {
	r        *rand.Rand
	seed     int64
	n        int
	events   []*corev1.Event
	stored   int
	at       time.Time
	ids      int
	main     *turn
	lastMain string
	threads  []*thread
	tasks    []task
	done     []task
	triggers []*corev1.Trigger
	queue    []queued
	asleep   bool
	lost     bool
	commits  int64
	own      *corev1.LayerConfig
	applied  *corev1.Config
}

func Log(seed int64, n int) []*corev1.Event {
	g := newGen(seed, n)
	for g.stored < n {
		g.step()
	}
	if seed%6 == 0 {
		g.emit("session.lifecycle.deleted", "", "", &corev1.EventData{Data: &corev1.EventData_SessionLifecycleDeleted{SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}}).Actor.Kind = "user"
		g.agentMarker()
		g.kill("agent.daemon.upgraded")
	}
	return g.events
}

func newGen(seed int64, n int) *gen {
	g := &gen{r: rand.New(rand.NewPCG(uint64(seed), 0x719)), seed: seed, n: n, at: start, own: &corev1.LayerConfig{}, applied: &corev1.Config{}}
	g.emit("agent.lifecycle.created", "", "", &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{
		TemplateVersion: proto.Int64(1), Metadata: &structpb.Struct{}}}})
	md, _ := structpb.NewStruct(map[string]any{"project": "paddock"})
	g.emit("session.lifecycle.created", "", "", &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{
		Harness: "claude-code", Config: &corev1.LayerConfig{}, Metadata: md, Cwd: proto.String("/workspace")}}}).Actor.Kind = "user"
	g.mainStarted()
	return g
}

func live(typ string) bool { return typ == "message.partial" || typ == "message.progress" }

func (g *gen) emit(typ, threadID, turnID string, d *corev1.EventData) *corev1.Event {
	g.at = g.at.Add(time.Duration(100+g.r.IntN(2900)) * time.Millisecond)
	e := &corev1.Event{Type: typ, AgentId: agentID, Actor: &corev1.Actor{Kind: "agent"}, Data: d,
		OccurredAt: corejson.FormatTime(g.at), RecordedAt: corejson.FormatTime(g.at.Add(time.Duration(g.r.IntN(50)) * time.Millisecond))}
	if !live(typ) {
		g.stored++
		e.Id, e.Seq = g.eventID(g.stored), int64(100+g.stored)
	}
	if strings.HasPrefix(typ, "agent.") {
		e.Actor.Kind = "system"
	} else {
		e.SessionId = proto.String(sessionID)
	}
	if threadID != "" {
		e.ThreadId = proto.String(threadID)
	}
	if turnID != "" {
		e.TurnId = proto.String(turnID)
	}
	g.events = append(g.events, e)
	return e
}

func (g *gen) chance(p int) bool { return g.r.IntN(100) < p }

func (g *gen) id(prefix string) string {
	g.ids++
	return fmt.Sprintf("%s_%d", prefix, g.ids)
}

func (g *gen) eventID(k int) string { return fmt.Sprintf("evt_%d_%d", g.seed, k) }

func (g *gen) text(lo, hi int) string {
	w := make([]string, lo+g.r.IntN(hi-lo+1))
	for i := range w {
		w[i] = words[g.r.IntN(len(words))]
	}
	return strings.Join(w, " ")
}

func (g *gen) size() int {
	n := 1 + g.r.IntN(8)
	switch r := g.r.IntN(100); {
	case r >= 92:
		n = 41 + g.r.IntN(160)
	case r >= 65:
		n = 9 + g.r.IntN(32)
	}
	return min(n, max(2, g.n/4))
}

func (g *gen) step() {
	if g.asleep {
		g.sleeping()
		return
	}
	r := g.r.IntN(100)
	if t := g.main; t != nil {
		switch {
		case t.items >= t.target:
			g.endMain()
		case r < 58:
			g.item(t)
		case r < 78:
			g.child()
		case r < 82:
			g.enqueue()
		case r < 85:
			g.accept(t)
		case r < 88:
			g.agentEvent()
		case r < 91:
			g.sessionMarker()
		default:
			g.task(t)
		}
		return
	}
	switch {
	case r < 40:
		g.startMain()
	case r < 50:
		g.enqueue()
	case r < 53:
		g.cancel()
	case r < 62:
		g.agentEvent()
	case r < 70:
		g.sessionMarker()
	case r < 86:
		g.child()
	case r < 89:
		g.spawn(nil)
	case r < 90:
		g.accept(nil)
	default:
		g.task(nil)
	}
}

func (g *gen) sleeping() {
	switch r := g.r.IntN(100); {
	case r < 55 && g.lost:
		g.kill("agent.sandbox.recreated")
	case r < 45:
		g.emit("agent.sandbox.woke", "", "", &corev1.EventData{Data: &corev1.EventData_AgentSandboxWoke{AgentSandboxWoke: &corev1.AgentSandboxWokeData{
			Trigger: []string{"message", "file", "exec", "pty"}[g.r.IntN(4)]}}})
		g.asleep = false
	case r < 55:
		g.kill("agent.sandbox.rebooted")
	case r < 75:
		g.enqueue()
	case r < 82:
		g.cancel()
	default:
		g.agentMarker()
	}
}

func (g *gen) agentEvent() {
	switch r := g.r.IntN(100); {
	case r < 25:
		g.emit("agent.sandbox.slept", "", "", &corev1.EventData{Data: &corev1.EventData_AgentSandboxSlept{AgentSandboxSlept: &corev1.AgentSandboxSleptData{}}})
		g.asleep = true
	case r < 60:
		g.agentMarker()
	case r < 64:
		g.emit("agent.sandbox.failed", "", "", &corev1.EventData{Data: &corev1.EventData_AgentSandboxFailed{AgentSandboxFailed: &corev1.AgentSandboxFailedData{Reason: "refused", Message: "quota exceeded"}}})
	default:
		g.kill(kills[g.r.IntN(len(kills))])
	}
}

func (g *gen) kill(typ string) string {
	d := &corev1.EventData{}
	switch typ {
	case "agent.daemon.upgraded":
		d.Data = &corev1.EventData_AgentDaemonUpgraded{AgentDaemonUpgraded: &corev1.AgentDaemonUpgradedData{From: "0.1.6", To: "0.1.7"}}
	case "agent.sandbox.rebooted":
		d.Data = &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: []string{"daemon_hung", "cold_boot"}[g.r.IntN(2)]}}
	case "agent.sandbox.lost":
		d.Data = &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "the sandbox is gone"}}
	case "agent.sandbox.recreated":
		d.Data = &corev1.EventData_AgentSandboxRecreated{AgentSandboxRecreated: &corev1.AgentSandboxRecreatedData{}}
	case "agent.sandbox.rolled_back":
		d.Data = &corev1.EventData_AgentSandboxRolledBack{AgentSandboxRolledBack: &corev1.AgentSandboxRolledBackData{SnapshotAt: corejson.FormatTime(g.at.Add(-time.Hour))}}
	}
	e := g.emit(typ, "", "", d)
	for _, th := range g.threads {
		th.open, th.zombie = nil, nil
	}
	switch typ {
	case "agent.sandbox.lost":
		g.asleep, g.lost = true, true
	case "agent.sandbox.recreated", "agent.sandbox.rolled_back", "agent.sandbox.rebooted":
		g.asleep, g.lost = false, false
	}
	if typ == "agent.sandbox.recreated" && g.chance(50) {
		g.mainStarted()
	}
	return e.Id
}

func (g *gen) mainStarted() {
	g.emit("session.thread.started", mainThread, "", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{
		Kind: "main", HarnessSessionId: proto.String(g.id("hs"))}}})
}

func (g *gen) model() *string {
	return proto.String([]string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5"}[g.r.IntN(3)])
}

func (g *gen) commit() string { return fmt.Sprintf("%040x", g.commits) }

func (g *gen) accepted(author string) {
	previous := g.commit()
	g.commits++
	g.emit("agent.commit.accepted", "", "", &corev1.EventData{Data: &corev1.EventData_AgentCommitAccepted{AgentCommitAccepted: &corev1.AgentCommitAcceptedData{
		Commit: g.commit(), Previous: &previous, Message: g.text(2, 5), Author: &corev1.CommitAuthor{Kind: author}, Files: []string{"AGENTS.md"}}}})
}

func (g *gen) agentMarker() {
	if g.chance(30) {
		g.emit("agent.metadata.updated", "", "", &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{
			Changes: map[string]*corev1.FieldChange{"team": {From: structpb.NewNullValue(), To: structpb.NewStringValue(g.text(1, 2))}}}}})
		return
	}
	good := g.commit()
	g.accepted([]string{"agent", "developer"}[g.r.IntN(2)])
	if bad := g.commit(); g.chance(20) {
		g.accepted("paddock")
		g.emit("agent.commit.rolled_back", "", "", &corev1.EventData{Data: &corev1.EventData_AgentCommitRolledBack{AgentCommitRolledBack: &corev1.AgentCommitRolledBackData{
			Commit: g.commit(), From: bad, To: good, SessionId: sessionID, Error: &corev1.HarnessError{Type: "harness_failed", Message: g.text(2, 5)}}}})
	}
}

func (g *gen) sessionMarker() {
	turnID := ""
	if g.main != nil {
		turnID = g.main.id
	}
	switch g.r.IntN(7) {
	case 0:
		to := structpb.NewStringValue(g.text(2, 5))
		if g.chance(25) {
			to = structpb.NewNullValue()
		}
		g.emit("session.metadata.updated", "", "", &corev1.EventData{Data: &corev1.EventData_SessionMetadataUpdated{SessionMetadataUpdated: &corev1.SessionMetadataUpdatedData{
			Changes: map[string]*corev1.FieldChange{"title": {From: structpb.NewNullValue(), To: to}}}}}).Actor.Kind = "user"
	case 1:
		from := g.own
		g.own = &corev1.LayerConfig{Model: g.model()}
		g.emit("session.config.updated", "", "", &corev1.EventData{Data: &corev1.EventData_SessionConfigUpdated{SessionConfigUpdated: &corev1.SessionConfigUpdatedData{
			From: from, To: g.own}}}).Actor.Kind = "user"
	case 2:
		had := structpb.NewNullValue()
		if g.applied.Model != nil {
			had = structpb.NewStringValue(*g.applied.Model)
		}
		g.applied = &corev1.Config{Model: g.model()}
		d := &corev1.SessionConfigAppliedData{Commit: g.commit(), Config: g.applied, Had: map[string]*structpb.Value{"model": had}}
		if g.chance(20) {
			d.Refused = map[string]string{"model": "the harness refused the model"}
		}
		g.emit("session.config.applied", "", "", &corev1.EventData{Data: &corev1.EventData_SessionConfigApplied{SessionConfigApplied: d}})
	case 3:
		g.emit("session.harness.changed", "", "", &corev1.EventData{Data: &corev1.EventData_SessionHarnessChanged{SessionHarnessChanged: &corev1.SessionHarnessChangedData{
			Sections: &corev1.HarnessSections{Model: g.model(), Effort: proto.String("high")}}}})
	case 4:
		g.harnessFact(mainThread, turnID)
	case 5:
		g.compacted(mainThread, turnID)
	default:
		g.emit("session.error.raised", mainThread, turnID, &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: &corev1.SessionErrorRaisedData{
			Type: errorTypes[g.r.IntN(len(errorTypes))], Message: g.text(3, 8)}}})
	}
}

func (g *gen) harnessFact(threadID, turnID string) {
	raw, _ := structpb.NewStruct(map[string]any{"subtype": "status", "detail": g.text(1, 4)})
	g.emit("session.harness.emitted", threadID, turnID, &corev1.EventData{Data: &corev1.EventData_SessionHarnessEmitted{SessionHarnessEmitted: &corev1.SessionHarnessEmittedData{
		RawType: "system", Raw: raw}}})
}

func (g *gen) compacted(threadID, turnID string) {
	g.emit("session.context.compacted", threadID, turnID, &corev1.EventData{Data: &corev1.EventData_SessionContextCompacted{SessionContextCompacted: &corev1.SessionContextCompactedData{
		Trigger: []string{"auto", "manual"}[g.r.IntN(2)], TokensBefore: proto.Int64(180000), TokensAfter: proto.Int64(int64(20000 + g.r.IntN(30000)))}}})
}

func (g *gen) enqueue() {
	q := queued{id: g.id("msg"), files: max(0, g.r.IntN(8)-5)}
	content := &corev1.TextContent{Text: g.text(3, 20)}
	for i := range q.files {
		name := fmt.Sprintf("notes-%d-%d.txt", g.ids, i)
		content.Attachments = append(content.Attachments, &corev1.Attachment{Name: name, Path: "/workspace/.paddock/uploads/" + name,
			MediaType: "text/plain", Size: int64(100 + g.r.IntN(5000)), Sha256: fmt.Sprintf("%064x", g.r.Uint64())})
	}
	g.queued(q, &corev1.Message{Id: q.id, Kind: "user.text", Metadata: &structpb.Struct{}, Content: &corev1.Message_Text{Text: content}}, "")
}

func (g *gen) queued(q queued, m *corev1.Message, cause string) {
	e := g.emit("message.queued", mainThread, "", &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}})
	if cause != "" {
		e.Cause, e.Actor.Kind = proto.String(cause), "system"
	} else {
		e.Actor.Kind = "user"
	}
	g.queue = append(g.queue, q)
}

func (g *gen) accept(t *turn) {
	if len(g.queue) == 0 {
		return
	}
	q := g.queue[0]
	g.queue = g.queue[1:]
	g.acceptInto(q, t)
}

func (g *gen) acceptInto(q queued, t *turn) {
	d := &corev1.MessageAcceptedData{MessageId: q.id}
	for i := range q.files {
		d.Deliveries = append(d.Deliveries, fmt.Sprintf("/workspace/.paddock/uploads/%s-%d", q.id, i))
	}
	turnID := ""
	if t != nil {
		turnID = t.id
	}
	g.emit("message.accepted", mainThread, turnID, &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: d}}).Actor.Kind = "user"
}

func (g *gen) cancel() {
	if len(g.queue) == 0 {
		return
	}
	i := g.r.IntN(len(g.queue))
	g.emit("message.cancelled", mainThread, "", &corev1.EventData{Data: &corev1.EventData_MessageCancelled{MessageCancelled: &corev1.MessageCancelledData{
		MessageId: g.queue[i].id, Reason: "stopped"}}}).Actor.Kind = "user"
	g.queue = slices.Delete(g.queue, i, i+1)
}

func (g *gen) startMain() {
	d := &corev1.SessionTurnStartedData{Origin: proto.String("harness"), Triggers: g.triggers}
	var q *queued
	if len(g.queue) > 0 && g.chance(85) {
		q = &g.queue[0]
		g.queue = g.queue[1:]
		d.Origin = proto.String("user")
		if q.system {
			d.Origin, d.Continues = proto.String("system"), proto.String(g.lastMain)
		}
	}
	if g.chance(50) {
		d.HarnessTurnId = proto.String(g.id("ht"))
	}
	g.triggers = nil
	t := &turn{thread: mainThread, id: g.id("trn"), target: g.size()}
	g.emit("session.turn.started", mainThread, t.id, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: d}})
	g.main = t
	if q != nil {
		g.acceptInto(*q, t)
	}
}

func (g *gen) item(t *turn) {
	t.items++
	switch r := g.r.IntN(100); {
	case r < 12 && len(t.streams) > 0:
		g.continueStream(t)
	case r < 30:
		g.say(t, "assistant.text")
	case r < 38:
		g.say(t, "assistant.reason")
	case r < 55:
		g.call(t, tools[g.r.IntN(len(tools))])
	case r < 65 && len(t.calls) > 0:
		g.result(t, t.calls[g.r.IntN(len(t.calls))])
	case r < 68 && len(t.calls) > 0:
		g.progress(t, t.calls[g.r.IntN(len(t.calls))])
	case r < 71:
		g.plan(t)
	case r < 73:
		g.compacted(t.thread, t.id)
	case r < 76:
		g.harnessFact(t.thread, t.id)
	case r < 81:
		g.fail(t, g.chance(50))
	case r < 85:
		g.question(t)
	case r < 89:
		g.spawn(t)
	case r < 91:
		g.emit("session.run.ended", t.thread, t.id, &corev1.EventData{Data: &corev1.EventData_SessionRunEnded{SessionRunEnded: &corev1.SessionRunEndedData{
			Subtype: "success", IsError: proto.Bool(false), Text: proto.String(g.text(3, 10)), Usage: g.usage(), CostUsd: proto.Float64(0.01), DurationMs: proto.Int64(3000)}}})
	case r < 95:
		g.task(t)
	case r < 97 && t.thread == mainThread:
		g.via(t)
	default:
		g.say(t, "assistant.text")
	}
}

func (g *gen) partial(t *turn, s *stream) {
	g.emit("message.partial", t.thread, t.id, &corev1.EventData{Data: &corev1.EventData_MessagePartial{MessagePartial: &corev1.MessagePartialData{
		MessageId: s.id, Kind: s.kind, Text: s.text}}})
}

func (g *gen) say(t *turn, kind string) {
	id, full := g.id("msg"), g.text(4, 40)
	parts := 0
	if g.chance(55) {
		parts = 1 + g.r.IntN(4)
	}
	s := &stream{id: id, kind: kind}
	for i := 1; i <= parts; i++ {
		s.text = full[:len(full)*i/(parts+1)]
		g.partial(t, s)
	}
	if parts > 1 && g.chance(10) {
		g.partial(t, &stream{id: id, kind: kind, text: full[:len(full)/(parts+1)]})
	}
	if parts > 0 && g.chance(20) {
		t.streams = append(t.streams, s)
		return
	}
	g.created(t, kind, id, full, "complete")
}

func (g *gen) continueStream(t *turn) {
	i := g.r.IntN(len(t.streams))
	s := t.streams[i]
	s.text += " " + g.text(2, 8)
	g.partial(t, s)
	if g.chance(50) {
		g.created(t, s.kind, s.id, s.text+".", "complete")
		t.streams = slices.Delete(t.streams, i, i+1)
	}
}

func (g *gen) created(t *turn, kind, id, text, state string) {
	m := &corev1.Message{Id: id, Kind: kind, Metadata: &structpb.Struct{}}
	if kind == "assistant.reason" {
		m.Content = &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}
	} else {
		c := &corev1.AssistantTextContent{Text: text}
		if state == "complete" && g.chance(15) {
			c.Phase = proto.String("final_answer")
		}
		m.Content = &corev1.Message_AssistantText{AssistantText: c}
	}
	g.message(t, m, state)
}

func (g *gen) message(t *turn, m *corev1.Message, state string) {
	g.emit("message.created", t.thread, t.id, &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: m, State: state}}})
}

func (g *gen) call(t *turn, tool string) string {
	id := g.id("msg")
	in := structpb.NewStructValue(&structpb.Struct{Fields: map[string]*structpb.Value{"command": structpb.NewStringValue(g.text(2, 6))}})
	g.message(t, &corev1.Message{Id: id, Kind: "assistant.tool_call", Metadata: &structpb.Struct{},
		Content: &corev1.Message_ToolCall{ToolCall: &corev1.ToolCallContent{Tool: tool, RawName: strings.ToUpper(tool[:1]) + tool[1:], Input: in}}}, "complete")
	t.calls = append(t.calls, id)
	if g.chance(30) {
		for range 1 + g.r.IntN(3) {
			g.progress(t, id)
		}
	}
	return id
}

func (g *gen) progress(t *turn, call string) {
	text := g.text(5, 30)
	if g.chance(1) {
		text = strings.Repeat("log line\n", 4000)
	}
	g.emit("message.progress", t.thread, t.id, &corev1.EventData{Data: &corev1.EventData_MessageProgress{MessageProgress: &corev1.MessageProgressData{CallId: call, Text: text}}})
}

func (g *gen) result(t *turn, call string) {
	t.calls = slices.DeleteFunc(t.calls, func(c string) bool { return c == call })
	r := &corev1.ToolResultContent{Tool: "bash", Output: structpb.NewStringValue(g.text(2, 20)), IsError: g.chance(10)}
	g.message(t, &corev1.Message{Id: g.id("msg"), Kind: "assistant.tool_result", ReplyTo: &corev1.MessageRef{TurnId: t.id, MessageId: call}, Metadata: &structpb.Struct{},
		Content: &corev1.Message_ToolResult{ToolResult: r}}, "complete")
}

func (g *gen) plan(t *turn) {
	p := &corev1.PlanContent{}
	for range 1 + g.r.IntN(5) {
		p.Items = append(p.Items, &corev1.PlanItem{Text: g.text(2, 6), Status: []string{"pending", "in_progress", "completed"}[g.r.IntN(3)]})
	}
	g.message(t, &corev1.Message{Id: g.id("msg"), Kind: "assistant.plan", Metadata: &structpb.Struct{}, Content: &corev1.Message_Plan{Plan: p}}, "complete")
}

func (g *gen) cut(t *turn, state string) {
	if g.chance(15) {
		t.streams = append(t.streams, &stream{id: g.id("msg"), kind: "assistant.text", text: g.text(2, 6)})
	}
	for _, s := range t.streams {
		g.created(t, s.kind, s.id, s.text, state)
	}
	t.streams = nil
}

func (g *gen) fail(t *turn, retrying bool) {
	d := &corev1.SessionErrorRaisedData{Type: errorTypes[g.r.IntN(len(errorTypes))], Message: g.text(3, 8), Retrying: retrying}
	if retrying {
		g.cut(t, "superseded")
		d.Attempt, d.HttpStatus = proto.Int64(int64(1+g.r.IntN(3))), proto.Int64(429)
	} else {
		t.failed = &corev1.HarnessError{Type: d.Type, Message: d.Message}
	}
	g.emit("session.error.raised", t.thread, t.id, &corev1.EventData{Data: &corev1.EventData_SessionErrorRaised{SessionErrorRaised: d}})
}

func (g *gen) question(t *turn) {
	if len(t.questions) > 0 && g.chance(60) {
		d := &corev1.SessionQuestionAnsweredData{QuestionId: t.questions[0], By: "user", Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"a"}}}}
		actor := "user"
		switch r := g.r.IntN(100); {
		case r < 25:
			d.By, d.Answers = "dismissed", nil
		case r < 40:
			d.By, d.Answers, actor = "timeout", nil, "system"
		}
		g.emit("session.question.answered", t.thread, t.id, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: d}}).Actor.Kind = actor
		t.questions = t.questions[1:]
		return
	}
	var qs []*corev1.Question
	for i := range 1 + g.r.IntN(2) {
		qs = append(qs, &corev1.Question{Id: fmt.Sprintf("q%d", i+1), Prompt: g.text(3, 8) + "?", MultiSelect: i == 1, FreeText: g.chance(30),
			Options: []*corev1.QuestionOption{{Id: "a", Label: "Yes"}, {Id: "b", Label: "No"}}})
	}
	t.questions = append(t.questions, g.emit("session.question.asked", t.thread, t.id, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: qs}}}).Id)
}

func (g *gen) find(id string) *thread {
	for _, th := range g.threads {
		if th.id == id {
			return th
		}
	}
	return nil
}

func (g *gen) openTurn(threadID string) *turn {
	if threadID == mainThread {
		return g.main
	}
	return g.find(threadID).open
}

func (g *gen) spawn(t *turn) {
	parent, depth := mainThread, 0
	if t != nil {
		parent = t.thread
	}
	for p := g.find(parent); p != nil; p = g.find(p.parent) {
		depth++
	}
	if depth >= 2 || len(g.threads) >= 16 {
		return
	}
	th := &thread{id: g.id("thr"), parent: parent, background: g.chance(30)}
	if t != nil {
		th.spawnedIn = t.id
		if g.chance(85) {
			th.call = g.call(t, "agent")
		}
	}
	g.threads = append(g.threads, th)
	g.threadStarted(th, []string{"subagent", "subagent", "subagent", "workflow"}[g.r.IntN(4)])
	if g.chance(60) {
		g.startChild(th, "", "")
	}
}

func (g *gen) threadStarted(th *thread, kind string) {
	if kind == "" {
		kind = "subagent"
	}
	d := &corev1.SessionThreadStartedData{Kind: kind, ParentThreadId: proto.String(th.parent), AgentType: proto.String("Explore"),
		Description: proto.String(g.text(2, 4)), Prompt: proto.String(g.text(4, 12)), HarnessSessionId: proto.String(g.id("hs"))}
	if th.background || g.chance(80) {
		d.Background = proto.Bool(th.background)
	}
	if th.call != "" {
		d.SpawnedBy = &corev1.MessageRef{TurnId: th.spawnedIn, MessageId: th.call}
	}
	turnID := ""
	if p := g.openTurn(th.parent); p != nil {
		turnID = p.id
	}
	g.emit("session.thread.started", th.id, turnID, &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: d}})
	th.open, th.zombie, th.ended = nil, nil, false
}

func (g *gen) startChild(th *thread, via, viaTurn string) {
	t := &turn{thread: th.id, id: g.id("trn"), target: g.size()/2 + 1, via: viaTurn}
	d := &corev1.SessionTurnStartedData{}
	if via != "" {
		d.Via = &corev1.MessageRef{TurnId: viaTurn, MessageId: via}
	}
	if g.chance(30) {
		d.HarnessTurnId = proto.String(g.id("ht"))
	}
	g.emit("session.turn.started", th.id, t.id, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: d}})
	th.open, th.zombie = t, nil
}

func (g *gen) via(t *turn) {
	for _, th := range g.threads {
		if th.open == nil && th.zombie == nil && !th.ended {
			g.startChild(th, g.call(t, "send_message"), t.id)
			return
		}
	}
	g.say(t, "assistant.text")
}

func (g *gen) child() {
	if len(g.threads) == 0 {
		return
	}
	th := g.threads[g.r.IntN(len(g.threads))]
	switch r := g.r.IntN(100); {
	case th.zombie != nil && r < 60:
		g.emit("session.turn.ended", th.id, th.zombie.id, &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "stopped"}}})
		th.zombie = nil
	case th.zombie != nil:
		g.endThread(th)
	case th.open != nil:
		switch t := th.open; {
		case t.items >= t.target || r < 4:
			g.endChild(th)
		case r < 7:
			g.restart(th)
		case r < 9:
			g.endThread(th)
		case r < 11:
			g.notRunning(th)
		default:
			g.item(t)
		}
	case th.ended:
		if r < 12 {
			g.restart(th)
		}
	case r < 45:
		g.startChild(th, "", "")
	case r < 70:
		g.endThread(th)
	case r < 75:
		g.notRunning(th)
	}
}

func (g *gen) notRunning(th *thread) {
	turnID := ""
	if th.open != nil {
		turnID = th.open.id
	}
	g.emit("session.thread.killed", th.id, turnID, &corev1.EventData{Data: &corev1.EventData_SessionThreadKilled{SessionThreadKilled: &corev1.SessionThreadKilledData{
		Reason: "not_running"}}}).Actor.Kind = "system"
	if th.open != nil {
		th.open, th.zombie = nil, th.open
	}
}

func (g *gen) restart(th *thread) {
	if p := g.openTurn(th.parent); th.call == "" && p != nil {
		th.spawnedIn = p.id
	}
	g.threadStarted(th, "")
}

func (g *gen) endChild(th *thread) {
	t := th.open
	g.cut(t, "unfinished")
	d := &corev1.SessionTurnEndedData{Outcome: ends[g.r.IntN(2)]}
	if d.Outcome == "failed" {
		d.Reason, d.Error = proto.String(errorTypes[g.r.IntN(len(errorTypes))]), t.failed
	}
	g.emit("session.turn.ended", th.id, t.id, &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: d}})
	th.open = nil
	if g.chance(35) {
		g.endThread(th)
	}
}

func (g *gen) endThread(th *thread) {
	outcome := ends[g.r.IntN(len(ends))]
	d := &corev1.EventData{Data: &corev1.EventData_SessionThreadEnded{SessionThreadEnded: &corev1.SessionThreadEndedData{Outcome: outcome}}}
	g.emit("session.thread.ended", th.id, "", d)
	if g.chance(4) {
		g.emit("session.thread.ended", th.id, "", d)
	}
	th.open, th.zombie, th.ended = nil, nil, true
	if g.chance(50) {
		g.triggers = append(g.triggers, &corev1.Trigger{Kind: "thread", Id: th.id, Outcome: outcome})
	}
	if g.main != nil && slices.Contains(g.main.calls, th.call) && g.chance(70) {
		g.result(g.main, th.call)
	}
}

func (g *gen) task(t *turn) {
	switch r := g.r.IntN(100); {
	case len(g.tasks) > 0 && r < 45:
		i := g.r.IntN(len(g.tasks))
		tk := g.tasks[i]
		g.tasks = slices.Delete(g.tasks, i, i+1)
		g.endTask(tk)
		g.done = append(g.done, tk)
	case len(g.done) > 0 && r < 50:
		g.endTask(g.done[g.r.IntN(len(g.done))])
	case len(g.tasks) > 0 && r < 56:
		tk := g.tasks[g.r.IntN(len(g.tasks))]
		g.emit("session.task.killed", tk.thread, "", &corev1.EventData{Data: &corev1.EventData_SessionTaskKilled{SessionTaskKilled: &corev1.SessionTaskKilledData{
			TaskId: tk.id, Reason: "not_running"}}}).Actor.Kind = "system"
	default:
		threadID, turnID := "", ""
		switch {
		case t != nil:
			threadID, turnID = t.thread, t.id
		case g.chance(50):
			threadID = mainThread
		}
		g.tasks = append(g.tasks, g.startTask(threadID, turnID))
	}
}

func (g *gen) startTask(threadID, turnID string) task {
	tk := task{id: g.id("task"), thread: threadID}
	g.emit("session.task.started", threadID, turnID, &corev1.EventData{Data: &corev1.EventData_SessionTaskStarted{SessionTaskStarted: &corev1.SessionTaskStartedData{
		TaskId: tk.id, Kind: []string{"shell", "monitor", "other"}[g.r.IntN(3)], Command: proto.String("npm run " + g.text(1, 2)), Description: proto.String(g.text(2, 4))}}})
	return tk
}

func (g *gen) endTask(tk task) {
	outcome := ends[g.r.IntN(len(ends))]
	g.emit("session.task.ended", tk.thread, "", &corev1.EventData{Data: &corev1.EventData_SessionTaskEnded{SessionTaskEnded: &corev1.SessionTaskEndedData{
		TaskId: tk.id, Outcome: outcome, ExitCode: proto.Int64(int64(g.r.IntN(2))), Output: &corev1.TaskOutput{Text: g.text(3, 12), TotalBytes: 4096, Truncated: g.chance(30)}}}})
	if g.chance(40) {
		g.triggers = append(g.triggers, &corev1.Trigger{Kind: "task", Id: tk.id, Outcome: outcome})
	}
}

func (g *gen) usage() *corev1.Usage {
	return &corev1.Usage{InputTokens: int64(1000 + g.r.IntN(9000)), OutputTokens: int64(100 + g.r.IntN(900)), CacheReadTokens: 40000, CacheWriteTokens: 1200}
}

func (g *gen) endMain() {
	t := g.main
	d := &corev1.SessionTurnEndedData{}
	actor, cause := "agent", ""
	switch r := g.r.IntN(100); {
	case r < 45:
		d.Outcome = "completed"
	case r < 65:
		d.Outcome, actor = "stopped", "user"
	case r < 77:
		d.Outcome, d.Reason = "failed", proto.String("harness_failed")
		if t.failed == nil {
			g.fail(t, false)
		}
		d.Error = t.failed
	default:
		d.Outcome = "interrupted"
		if g.chance(33) {
			d.Reason = proto.String("user")
		} else {
			cause = g.kill(kills[g.r.IntN(len(kills))])
		}
	}
	if d.Outcome == "completed" || (d.Outcome == "stopped" && g.chance(50)) {
		d.Summary = &corev1.TurnStats{Usage: g.usage(), CostUsd: proto.Float64(0.05), StopReason: proto.String("end_turn"), RoundTrips: proto.Int64(int64(1 + g.r.IntN(9))),
			DurationMs: proto.Int64(int64(1000 + g.r.IntN(60000))), Context: &corev1.ContextUsage{UsedTokens: proto.Int64(int64(10000 + g.r.IntN(150000))), WindowTokens: 200000}}
	}
	g.cut(t, "unfinished")
	e := g.emit("session.turn.ended", mainThread, t.id, &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: d}})
	e.Actor.Kind = actor
	if cause != "" {
		e.Cause = proto.String(cause)
	}
	g.main, g.lastMain = nil, t.id
	switch {
	case d.Outcome == "interrupted":
		for _, th := range g.threads {
			th.open, th.zombie = nil, nil
		}
		if g.chance(40) {
			q := queued{id: g.id("msg"), system: true}
			g.queued(q, &corev1.Message{Id: q.id, Kind: "system", Metadata: &structpb.Struct{},
				Content: &corev1.Message_System{System: &corev1.SystemContent{Text: "The previous turn was interrupted.", Reason: "interrupted"}}}, e.Id)
		}
	case d.Outcome == "stopped" && d.Summary == nil:
		for _, th := range g.threads {
			if !th.background && th.open != nil && (th.spawnedIn == t.id || th.open.via == t.id) {
				th.zombie, th.open = th.open, nil
			}
		}
	}
}

// Stored are the events of a log that are appended, as those of an agent and a session.
func Stored(log []*corev1.Event, agent, session string) []*corev1.Event {
	var out []*corev1.Event
	for _, e := range log {
		if live(e.GetType()) {
			continue
		}
		e = proto.CloneOf(e)
		if e.AgentId = agent; e.SessionId != nil {
			e.SessionId = &session
		}
		out = append(out, e)
	}
	return out
}
