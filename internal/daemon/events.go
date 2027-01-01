// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var (
	agentActor  = &corev1.Actor{Kind: "agent"}
	systemActor = &corev1.Actor{Kind: "system"}
)

func (d *Daemon) event(s *session, thread, turn *string, actor *corev1.Actor, cause *string, data proto.Message) *linkv1.Event {
	wrapped := corejson.EventData(data)
	e := &linkv1.Event{Id: ids.New("evt"), Type: corejson.EventType(wrapped), Actor: proto.Clone(actor).(*corev1.Actor),
		OccurredAt: corejson.FormatTime(d.now()), Data: wrapped}
	if s != nil {
		e.SessionId = proto.String(s.id)
	}
	if thread != nil {
		e.ThreadId = proto.String(*thread)
	}
	if turn != nil {
		e.TurnId = proto.String(*turn)
	}
	if cause != nil {
		e.Cause = proto.String(*cause)
	}
	return e
}

func (d *Daemon) turnOf(s *session, thread string) *string {
	if t := s.turns[thread]; t != nil {
		return &t.id
	}
	return nil
}

func (d *Daemon) handle(s *session, ev adapter.Event) {
	if e, ok := ev.Data.(*corev1.MessageAcceptedData); ok {
		d.messageAnswered(s, e.GetMessageId(), ev.Err)
		return
	}
	d.store(s.begins()...)
	thread, turn, actor, cause, over := ev.ThreadID, d.turnOf(s, ev.ThreadID), agentActor, (*string)(nil), ""
	stopped := func(outcome string, stop *stopInfo) {
		if outcome == string(types.OutcomeStopped) && stop != nil {
			actor, cause = stop.actor, &stop.accepted
		}
	}
	if t := s.main(); t != nil && sign(ev) {
		t.taken = nil
		d.signed(s, t)
	}
	if s.childRuns() {
		s.work.to = d.now()
	}
	if e, ok := ev.Data.(*corev1.SessionHarnessChangedData); ok {
		s.mask.servers(d.env.Values(), e.GetSections().GetMcpServers().GetValues())
	}
	if _, err := corejson.Marshal(ev.Data); err != nil {
		d.unconverted(s, ev, err)
		end, ok := ev.Data.(*corev1.SessionTurnEndedData)
		if !ok {
			return
		}
		end.Summary = nil
	}
	switch e := ev.Data.(type) {
	case *corev1.SessionThreadStartedData:
		if thread != types.MainThreadID {
			parent := e.GetParentThreadId()
			if s.sides["thread:"+parent] == nil {
				parent = types.MainThreadID
			}
			turn, e.SpawnedBy = d.turnOf(s, parent), s.ref(e.SpawnedBy)
			s.sides["thread:"+thread] = &side{id: thread, kind: e.GetKind(), background: e.GetBackground(), name: taskName(e.GetKind(), e.Description, e.AgentType)}
			break
		}
		turn, actor = nil, systemActor
		if e.HarnessSessionId != nil {
			s.state.HarnessSessionId, s.unsaved = e.HarnessSessionId, true
		}
	case *corev1.SessionThreadEndedData:
		turn, over = nil, "thread:"+thread
		stopped(e.GetOutcome(), s.stopOfThread(thread))
	case *corev1.SessionTaskStartedData:
		x := &side{id: e.GetTaskId(), task: true, thread: thread, kind: e.GetKind(), name: taskName(e.GetKind(), e.Command, e.Description)}
		s.sides[x.key()] = x
	case *corev1.SessionTaskEndedData:
		over = "task:" + e.GetTaskId()
		stopped(e.GetOutcome(), s.stopOf(over))
	case *corev1.SessionTurnStartedData:
		d.turnStarted(s, ev, e)
		return
	case *corev1.SessionTurnEndedData:
		d.turnEnded(s, ev, e)
		d.dir.Tidy()
		return
	case *corev1.MessageCreatedData:
		d.messageCreated(s, ev, e)
		return
	case *corev1.MessagePartialData:
		d.textDelta(s, ev, e)
		return
	case *corev1.MessageProgressData:
		d.toolProgress(s, thread, e)
		return
	case *corev1.SessionQuestionAskedData:
		d.questionAsked(s, ev, e)
		return
	case *corev1.SessionModelMessageStoppedData:
		if !d.modelMessageStopped(s, ev, e) {
			return
		}
	case *corev1.SessionErrorRaisedData:
		d.raiseError(s, thread, agentActor, e)
		return
	case *corev1.SessionRunEndedData:
		if e.Text != nil && (e.GetIsError() || e.GetSubtype() != "" && e.GetSubtype() != "success") {
			e.Text = proto.String(d.redact(s, e.GetText()))
		}
	case *corev1.SessionHarnessChangedData:
		for _, m := range e.GetSections().GetMcpServers().GetValues() {
			d.serverSeen(s, serverStatus{Name: m.GetName(), State: m.GetState(), Error: m.Error})
		}
	case *corev1.SessionContextCompactedData, *corev1.SessionHarnessEmittedData:
	default:
		d.log.Warn("daemon: an unknown adapter event", "session", s.id, "event", ev.Data)
		return
	}
	out := d.event(s, &thread, turn, actor, cause, ev.Data)
	if over != "" {
		s.ends[over] = out.GetId()
		delete(s.sides, over)
	}
	d.store(out)
}

func (d *Daemon) turnStarted(s *session, ev adapter.Event, data *corev1.SessionTurnStartedData) {
	thread := ev.ThreadID
	if thread == types.MainThreadID {
		s.rev++
	}
	x := s.sides["thread:"+thread]
	if old := s.turns[thread]; old != nil && (x == nil || !x.gone) {
		d.unconverted(s, ev, fmt.Errorf("a turn started on a thread whose turn %s is open", old.id))
		return
	}
	t := &openTurn{id: ids.New("trn"), modelMessages: map[string]string{}}
	s.turns[thread] = t
	data.Via = s.ref(data.Via)
	actor, cause := agentActor, d.triggerCause(s, data.GetTriggers())
	if thread != types.MainThreadID {
		if x == nil {
			x = &side{id: thread}
			s.sides[x.key()] = x
		}
		x.began, x.missing, x.gone, data.Origin = true, false, false, nil
		d.store(d.event(s, &thread, &t.id, actor, cause, data))
		return
	}
	d.workBegins(s)
	started := d.event(s, &thread, &t.id, actor, cause, data)
	t.origin, t.startedAt = types.Origin(data.GetOrigin()), started.GetOccurredAt()
	s.known[t.id], s.opener, s.stop, d.probeOnIdle = true, nil, nil, true
	if s.start != nil && t.origin != types.OriginHarness {
		t.version, s.begun = s.start.version, started
		return
	}
	if s.h != nil {
		t.version = d.runs(s)
	}
	s.unblock()
	d.store(started)
}

// begins is the start of a turn that the log does not have yet.
func (s *session) begins() []*linkv1.Event {
	if s.begun == nil {
		return nil
	}
	started := s.begun
	s.begun = nil
	return []*linkv1.Event{started}
}

func (d *Daemon) triggerCause(s *session, triggers []*corev1.Trigger) *string {
	for _, tr := range triggers {
		if id, ok := s.ends[tr.GetKind()+":"+tr.GetId()]; ok {
			return &id
		}
	}
	return nil
}

func said(e *corev1.SessionErrorRaisedData) *corev1.HarnessError {
	return &corev1.HarnessError{Type: e.GetType(), Message: e.GetMessage(), HttpStatus: e.HttpStatus}
}

func (d *Daemon) raiseError(s *session, thread string, actor *corev1.Actor, data *corev1.SessionErrorRaisedData) {
	d.store(d.errorEvents(s, thread, actor, data)...)
}

// errorEvents are an error of the harness, and before it the texts that the harness begins again when it tries again.
func (d *Daemon) errorEvents(s *session, thread string, actor *corev1.Actor, data *corev1.SessionErrorRaisedData) []*linkv1.Event {
	raw := said(data)
	data.Message = d.redact(s, data.GetMessage())
	raised := d.event(s, &thread, d.turnOf(s, thread), actor, nil, data)
	if t := s.turns[thread]; t != nil {
		t.lastError = said(data)
		if !data.GetRetrying() {
			t.lastFinal, t.finalSaid = t.lastError, raw
		}
	} else if s.start != nil && thread == types.MainThreadID && !data.GetRetrying() {
		s.start.said = raw
	}
	if data.GetRetrying() {
		return d.cut(s, "superseded", raised)
	}
	return []*linkv1.Event{raised}
}

// cut puts the texts that an event of their thread cuts off right before it.
func (d *Daemon) cut(s *session, state string, by *linkv1.Event) []*linkv1.Event {
	var out []*linkv1.Event
	for _, sn := range s.live.closeStreams(by.GetThreadId()) {
		m := &corev1.Message{Id: sn.id, Kind: sn.kind, Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: sn.text}}}
		if sn.kind == string(types.KindAssistantReason) {
			m.Content = &corev1.Message_Text{Text: &corev1.TextContent{Text: sn.text}}
		}
		e := d.event(s, by.ThreadId, by.TurnId, agentActor, nil, &corev1.MessageCreatedData{Message: m, State: state, ModelMessageId: sn.block.id, BlockIndex: sn.block.index})
		e.OccurredAt = by.OccurredAt
		out = append(out, e)
	}
	return append(out, by)
}

func (d *Daemon) redact(s *session, msg string) string {
	return s.mask.text(d.env.Values(), msg)
}

const turnFailedQuietly = "The adapter reported the turn failed without saying why."

func (d *Daemon) turnEnded(s *session, ev adapter.Event, data *corev1.SessionTurnEndedData) {
	thread, stopped := ev.ThreadID, data.GetOutcome() == string(types.OutcomeStopped)
	if s.turns[thread] == nil {
		d.unconverted(s, ev, errors.New("a turn ended on a thread with no open turn"))
		return
	}
	if x := s.sides["thread:"+thread]; x != nil && !stopped {
		x.stop = nil
	}
	if data.GetOutcome() == string(types.OutcomeFailed) {
		failure := data.GetError()
		if err := checkTurnError(failure); err != nil {
			d.unconverted(s, ev, err)
			failure = &corev1.HarnessError{Type: string(types.ErrorHarnessFailed), Message: turnFailedQuietly}
		}
		d.failTurn(s, thread, failure, data.GetSummary(), agentActor)
		d.reportLive(s)
		return
	}
	if thread == types.MainThreadID {
		s.unsaved = s.unsaved && stopped
	}
	actor, cause := agentActor, (*string)(nil)
	if stop := s.stopOfThread(thread); stopped && stop != nil {
		actor, cause = stop.actor, &stop.accepted
	}
	d.endTurn(s, thread, stopped, data.GetSummary(), actor, cause)
	d.reportLive(s)
}

func checkTurnError(e *corev1.HarnessError) error {
	if strings.TrimSpace(e.GetMessage()) == "" || !utf8.ValidString(e.GetMessage()) {
		return errors.New("the turn's error has no message")
	}
	switch types.ErrorType(e.GetType()) {
	case types.ErrorModelUnavailable, types.ErrorRateLimited, types.ErrorAuthFailed, types.ErrorContextTooLong, types.ErrorHarnessFailed:
		return nil
	}
	return errors.New("the turn's error has an invalid type")
}

// endTurn writes the end of the thread's open turn, completed or stopped, with the last error that was raised in it.
func (d *Daemon) endTurn(s *session, thread string, stopped bool, sum *corev1.TurnStats, actor *corev1.Actor, cause *string) {
	t := s.turns[thread]
	data := &corev1.SessionTurnEndedData{Outcome: string(types.OutcomeCompleted), Error: t.lastFinal, Summary: sum}
	if stopped {
		data.Outcome, data.Error = string(types.OutcomeStopped), t.lastError
	}
	d.store(d.endEvents(s, thread, data, actor, cause)...)
}

// failTurn is the one writer of a failed turn's end (261 §4.1). Its error was raised in the turn, last of those that the
// harness does not try again after, or is raised now.
func (d *Daemon) failTurn(s *session, thread string, failure *corev1.HarnessError, sum *corev1.TurnStats, actor *corev1.Actor) {
	t := s.turns[thread]
	var events []*linkv1.Event
	if !proto.Equal(t.finalSaid, failure) {
		events = d.errorEvents(s, thread, actor, &corev1.SessionErrorRaisedData{Type: failure.Type, Message: failure.Message, HttpStatus: failure.HttpStatus})
	}
	end := &corev1.SessionTurnEndedData{Outcome: string(types.OutcomeFailed), Reason: &failure.Type, Error: t.lastFinal, Summary: sum}
	d.store(append(events, d.endEvents(s, thread, end, actor, nil)...)...)
}

// endEvents close the thread's open turn. The end is the last of them.
func (d *Daemon) endEvents(s *session, thread string, data *corev1.SessionTurnEndedData, actor *corev1.Actor, cause *string) []*linkv1.Event {
	t := s.turns[thread]
	end := d.event(s, &thread, &t.id, actor, cause, data)
	evs := d.cut(s, "unfinished", end)
	s.closeTurn(thread)
	if thread == types.MainThreadID {
		s.known[end.GetId()] = true
		s.last = &linkv1.TurnEnd{EventId: end.GetId(), Outcome: data.GetOutcome(), Reason: data.Reason}
		d.workEnds(s)
		if !t.signed && d.verdict == verdictUnsure && d.changes(s) {
			d.verdict = verdictOpen
		}
	}
	return evs
}

func (s *session) closeTurn(thread string) {
	s.forgetQuestions(s.turns[thread].id)
	delete(s.turns, thread)
	s.live.dropTools(thread)
	s.live.closeStreams(thread)
}

type modelBlock struct {
	id    *string
	index *int64
}

func (b *modelBlock) observe(t *openTurn, kind string, id *string, index *int64) error {
	if id == nil && index == nil {
		return nil
	}
	if t == nil {
		return errors.New("a model block has no open turn")
	}
	switch types.Kind(kind) {
	case types.KindAssistantText, types.KindAssistantReason, types.KindAssistantToolCall, types.KindAssistantToolResult:
	default:
		return errors.New("the message kind is not a model block")
	}
	if id != nil {
		if *id == "" {
			return errors.New("empty model message id")
		}
		for _, c := range *id {
			if c < '!' || c > '~' {
				return errors.New("invalid model message id")
			}
		}
		if b.id != nil && *b.id != *id {
			return errors.New("the stream's model message id changed")
		}
	}
	if index != nil && (*index < 0 || b.index != nil && *b.index != *index) {
		return errors.New("invalid or conflicting model block index")
	}
	if b.id == nil && id != nil {
		b.id = proto.String(*id)
		if _, seen := t.modelMessages[*id]; !seen {
			t.modelMessages[*id] = ""
		}
	}
	if b.index == nil && index != nil {
		b.index = proto.Int64(*index)
	}
	return nil
}

// modelMessageStopped says whether the reason is news.
func (d *Daemon) modelMessageStopped(s *session, ev adapter.Event, e *corev1.SessionModelMessageStoppedData) bool {
	t := s.turns[ev.ThreadID]
	if t == nil {
		d.unconverted(s, ev, errors.New("a model message stopped on a thread with no open turn"))
		return false
	}
	reason, seen := t.modelMessages[e.GetModelMessageId()]
	switch {
	case !seen:
		d.unconverted(s, ev, errors.New("the model message is unknown in the open turn"))
	case strings.TrimSpace(e.GetStopReason()) == "" || !utf8.ValidString(e.GetStopReason()):
		d.unconverted(s, ev, errors.New("invalid model message stop reason"))
	case reason == "":
		t.modelMessages[e.GetModelMessageId()] = e.GetStopReason()
		return true
	case reason != e.GetStopReason():
		d.unconverted(s, ev, errors.New("conflicting model message stop reason"))
	}
	return false
}

// resultLimit leaves room for the rest of the event in one message on the link.
const resultLimit = server.MaxMessage - 64<<10

// fit cuts a tool's result that is too large to be sent, the harness's own report first, and says in place of what is
// missing how large it was.
func fit(r *corev1.ToolResultContent) {
	if r.GetReport() != nil && proto.Size(r) > resultLimit {
		r.Report = cut(r.GetReport(), 0)
	}
	if proto.Size(r) > resultLimit {
		r.Output = cut(r.GetOutput(), resultLimit-1<<10)
	}
}

func cut(v *structpb.Value, most int) *structpb.Value {
	text := v.GetStringValue()
	if text == "" {
		b, _ := protojson.Marshal(v)
		text = string(b)
	}
	return structpb.NewStringValue(fmt.Sprintf("%s… (%d bytes in all)", strings.ToValidUTF8(text[:min(most, len(text))], ""), len(text)))
}

func (d *Daemon) messageCreated(s *session, ev adapter.Event, data *corev1.MessageCreatedData) {
	thread, m, turn := ev.ThreadID, data.GetMessage(), d.turnOf(s, ev.ThreadID)
	harnessID, id := m.GetId(), ids.New("msg")
	data.State = "complete"
	var block modelBlock
	sn := s.live.streams[streamKey{thread, harnessID}]
	if sn != nil {
		id, block = sn.id, sn.block
	}
	if err := block.observe(s.turns[thread], m.GetKind(), data.ModelMessageId, data.BlockIndex); err != nil {
		d.unconverted(s, ev, err)
		return
	}
	if r := m.GetToolResult(); r != nil {
		fit(r)
	}
	if sn != nil {
		s.live.finish(sn)
	}
	if harnessID != "" {
		s.refs[harnessID] = &corev1.MessageRef{TurnId: deref(turn), MessageId: id}
	}
	if m.ReplyTo != nil {
		s.live.answer(m.GetReplyTo().GetMessageId(), thread)
	}
	m.Id, m.ReplyTo, data.ModelMessageId, data.BlockIndex = id, s.ref(m.ReplyTo), block.id, block.index
	d.store(d.event(s, &thread, turn, agentActor, nil, data))
}

// unconverted keeps a report that the log cannot hold, or that does not fit what the session does.
func (d *Daemon) unconverted(s *session, ev adapter.Event, cause error) {
	b, err := corejson.Marshal(ev.Data)
	if err != nil {
		b, _ = protojson.Marshal(ev.Data)
	}
	event := map[string]any{}
	_ = json.Unmarshal(b, &event)
	event["threadId"] = ev.ThreadID
	if failed, ok := event["error"].(map[string]any); ok {
		failed["type"], failed["message"] = d.redact(s, fmt.Sprint(failed["type"])), d.redact(s, fmt.Sprint(failed["message"]))
	}
	typ, why := "paddock."+corejson.EventType(corejson.EventData(ev.Data)), d.redact(s, cause.Error())
	d.log.Error("daemon: an adapter event kept as harness.emitted", "session", s.id, "event", typ, "err", why)
	raw, err := structpb.NewStruct(map[string]any{"error": why, "event": event})
	if err != nil {
		raw, _ = structpb.NewStruct(map[string]any{"error": why})
	}
	d.store(d.event(s, &ev.ThreadID, d.turnOf(s, ev.ThreadID), agentActor, nil, &corev1.SessionHarnessEmittedData{RawType: typ, Raw: raw}))
}
