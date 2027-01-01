// SPDX-License-Identifier: AGPL-3.0-only

package fakegateway

import (
	"fmt"
	"maps"
	"slices"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/configmerge"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type projection struct {
	sessions map[string]*session
	order    []string
}

type session struct {
	id               string
	deleted          bool
	harness          string
	name             *string
	config           *corev1.LayerConfig
	systemPrompt     *string
	cwd              *string
	harnessSessionID *string
	mainTurn         *linkv1.MainTurn
	sandboxChange    *linkv1.SandboxChange
	queued           []*linkv1.Queued
	done             map[string]bool
	threads          map[string]bool
	openTurns        map[string]string
	turnThread       map[string]string
	endedTurns       map[string]bool
	turnEnds         map[string]*linkv1.TurnEnd
	lastApplied      *corev1.Config
	questions        map[string]*question
}

type question struct {
	thread string
	turn   string
	answer *linkv1.Answer
}

func newProjection() *projection { return &projection{sessions: map[string]*session{}} }

func (p *projection) add(st *linkv1.SessionState) *session {
	s := &session{id: st.GetSessionId(), harness: st.GetHarness(), name: st.Name, config: st.GetConfig(), systemPrompt: st.SystemPrompt, cwd: st.Cwd,
		done: map[string]bool{}, threads: map[string]bool{"main": true}, openTurns: map[string]string{}, turnThread: map[string]string{},
		endedTurns: map[string]bool{}, turnEnds: map[string]*linkv1.TurnEnd{}, questions: map[string]*question{}}
	p.sessions[s.id] = s
	p.order = append(p.order, s.id)
	return s
}

func (p *projection) clone() *projection {
	c := &projection{sessions: map[string]*session{}, order: slices.Clone(p.order)}
	for id, s := range p.sessions {
		n := *s
		n.queued = slices.Clone(s.queued)
		n.done = maps.Clone(s.done)
		n.threads = maps.Clone(s.threads)
		n.openTurns = maps.Clone(s.openTurns)
		n.turnThread = maps.Clone(s.turnThread)
		n.endedTurns = maps.Clone(s.endedTurns)
		n.turnEnds = maps.Clone(s.turnEnds)
		n.questions = map[string]*question{}
		for id, q := range s.questions {
			c := *q
			n.questions[id] = &c
		}
		if s.mainTurn != nil {
			n.mainTurn = proto.Clone(s.mainTurn).(*linkv1.MainTurn)
		}
		if s.sandboxChange != nil {
			n.sandboxChange = proto.Clone(s.sandboxChange).(*linkv1.SandboxChange)
		}
		c.sessions[id] = &n
	}
	return c
}

func (s *session) state() *linkv1.SessionState {
	st := &linkv1.SessionState{SessionId: s.id, Harness: s.harness, Name: s.name, Config: s.config, SystemPrompt: s.systemPrompt, Cwd: s.cwd,
		HarnessSessionId: s.harnessSessionID, Queued: slices.Clone(s.queued)}
	if s.mainTurn != nil {
		st.MainTurn = proto.Clone(s.mainTurn).(*linkv1.MainTurn)
		if end := s.mainTurn.GetEnd(); end != nil && (end.GetOutcome() != "interrupted" || s.mainTurn.GetContinued()) {
			st.MainTurn.Stop, st.MainTurn.Taken = nil, nil
		}
	}
	if s.sandboxChange != nil {
		st.SandboxChange = proto.Clone(s.sandboxChange).(*linkv1.SandboxChange)
	}
	st.LastApplied = proto.CloneOf(s.lastApplied)
	for _, id := range slices.Sorted(maps.Keys(s.questions)) {
		if q := s.questions[id]; q.answer != nil && !s.endedTurns[q.turn] {
			st.Answers = append(st.Answers, q.answer)
		}
	}
	return st
}

func (s *session) queue(e *linkv1.Event) *linkv1.Queued {
	q := &linkv1.Queued{EventId: e.GetId(), Actor: e.GetActor(), Message: e.GetData().GetMessageQueued().GetMessage()}
	s.queued = append(s.queued, q)
	return q
}

func (s *session) opener(cause string) *linkv1.Opener {
	for _, q := range s.queued {
		if q.GetEventId() == cause {
			o := &linkv1.Opener{Actor: q.GetActor(), InboxEvent: q.InboxEvent}
			if n := q.GetMessage().GetSystem(); n != nil {
				o.Notice = &n.Reason
			}
			return o
		}
	}
	return nil
}

// stop is the stop of the open main turn that was accepted, or else the first that is queued.
func (s *session) stop() *linkv1.TurnStop {
	if s.mainTurn.GetStop() != nil {
		return s.mainTurn.GetStop()
	}
	for _, q := range s.queued {
		if stopsMain(q) {
			return &linkv1.TurnStop{EventId: q.GetEventId(), Actor: q.GetActor()}
		}
	}
	return nil
}

func acts(d *corev1.EventData) bool {
	m := d.GetMessageCreated().GetMessage()
	return m != nil && m.GetToolResult() == nil || d.GetSessionQuestionAsked() != nil
}

func stopsMain(q *linkv1.Queued) bool {
	c := q.GetMessage().GetStop()
	return c != nil && c.ThreadId == nil && c.TaskId == nil
}

func (s *session) queuedByID(id string) *linkv1.Queued {
	for _, q := range s.queued {
		if q.GetMessage().GetId() == id {
			return q
		}
	}
	return nil
}

func (s *session) dequeue(id string) {
	s.queued = slices.DeleteFunc(s.queued, func(q *linkv1.Queued) bool { return q.GetMessage().GetId() == id })
	s.done[id] = true
}

func (p *projection) apply(e *linkv1.Event) error {
	s := p.sessions[e.GetSessionId()]
	if s == nil {
		return fmt.Errorf("unknown session %q", e.GetSessionId())
	}
	if s.deleted {
		return errDeleted
	}
	thread := e.GetThreadId()
	if e.TurnId != nil && e.GetType() != "session.turn.started" {
		t, ok := s.turnThread[e.GetTurnId()]
		if !ok {
			return fmt.Errorf("unknown turn %s", e.GetTurnId())
		}
		if s.endedTurns[e.GetTurnId()] {
			return fmt.Errorf("an event on turn %s after its end", e.GetTurnId())
		}
		if t != thread && e.GetType() != "session.thread.started" {
			return fmt.Errorf("turn %s is on thread %s, not %s", e.GetTurnId(), t, thread)
		}
	}
	d := e.GetData()
	if t := s.mainTurn; t != nil && t.TurnId == e.GetTurnId() && acts(d) {
		t.Acted, t.Taken = true, nil
	}
	switch e.GetType() {
	case "session.thread.started":
		if thread == "" {
			return fmt.Errorf("no thread")
		}
		if thread == "main" {
			if e.GetActor().GetKind() != "system" {
				return fmt.Errorf("main thread started by %s", e.GetActor().GetKind())
			}
			s.harnessSessionID = d.GetSessionThreadStarted().HarnessSessionId
		}
		s.threads[thread] = true
	case "session.turn.started":
		if thread == "" || e.TurnId == nil {
			return fmt.Errorf("turn start without thread or turn")
		}
		if !s.threads[thread] {
			return fmt.Errorf("a turn on thread %s, which has no start", thread)
		}
		if _, ok := s.turnThread[e.GetTurnId()]; ok {
			return fmt.Errorf("turn id %s used before", e.GetTurnId())
		}
		if open, ok := s.openTurns[thread]; ok {
			return fmt.Errorf("thread %s already has open turn %s", thread, open)
		}
		ts := d.GetSessionTurnStarted()
		if (thread == "main") != (ts.Origin != nil) {
			return fmt.Errorf("origin %v on thread %s", ts.Origin, thread)
		}
		s.openTurns[thread] = e.GetTurnId()
		s.turnThread[e.GetTurnId()] = thread
		if thread == "main" {
			mt := &linkv1.MainTurn{TurnId: e.GetTurnId(), Origin: ts.GetOrigin(), StartedAt: e.GetOccurredAt(), Continues: ts.Continues, Opener: s.opener(e.GetCause())}
			if ts.Continues != nil {
				if end := s.turnEnds[ts.GetContinues()]; end != nil && end.GetOutcome() == "interrupted" {
					mt.ContinuesReason = end.Reason
				}
			}
			s.mainTurn = mt
		}
	case "session.turn.ended":
		if e.TurnId == nil || s.openTurns[thread] != e.GetTurnId() {
			return fmt.Errorf("turn end for %s, which is not open on %s", e.GetTurnId(), thread)
		}
		te := d.GetSessionTurnEnded()
		if (te.GetOutcome() == "failed") != (te.Reason != nil) && te.GetOutcome() != "interrupted" {
			return fmt.Errorf("reason %v with outcome %s", te.Reason, te.GetOutcome())
		}
		delete(s.openTurns, thread)
		s.endedTurns[e.GetTurnId()] = true
		end := &linkv1.TurnEnd{EventId: e.GetId(), Outcome: te.GetOutcome(), Reason: te.Reason}
		s.turnEnds[e.GetTurnId()] = end
		if thread == "main" && s.mainTurn != nil && s.mainTurn.GetTurnId() == e.GetTurnId() {
			s.mainTurn.End = end
		}
	case "message.queued":
		m := d.GetMessageQueued().GetMessage()
		if m.GetKind() != "system" || m.GetSystem() == nil {
			return fmt.Errorf("a daemon-written message.queued must be a system message")
		}
		if e.GetActor().GetKind() != "system" {
			return fmt.Errorf("a system notice with actor %s", e.GetActor().GetKind())
		}
		if s.queuedByID(m.GetId()) != nil || s.done[m.GetId()] {
			return fmt.Errorf("message %s queued before", m.GetId())
		}
		if m.GetSystem().GetReason() == "interrupted" && s.mainTurn.GetEnd().GetEventId() != "" && e.GetCause() == s.mainTurn.GetEnd().GetEventId() {
			s.mainTurn.Continued = true
		}
		if s.sandboxChange != nil && e.GetCause() == s.sandboxChange.GetEventId() {
			s.sandboxChange.Noticed = true
		}
		s.queue(e)
	case "message.accepted":
		id := d.GetMessageAccepted().GetMessageId()
		q := s.queuedByID(id)
		if q == nil {
			return fmt.Errorf("message.accepted for %s, which is not queued", id)
		}
		if e.GetCause() != q.GetEventId() {
			return fmt.Errorf("message.accepted for %s caused by %s, not its message.queued", id, e.GetCause())
		}
		if !proto.Equal(e.GetActor(), q.GetActor()) {
			return fmt.Errorf("message.accepted for %s with actor %v, not %v", id, e.GetActor(), q.GetActor())
		}
		if c := q.GetMessage().GetStop(); thread != "main" && (c == nil || c.ThreadId == nil && c.TaskId == nil) {
			return fmt.Errorf("message.accepted on thread %q", thread)
		}
		if e.TurnId != nil && s.openTurns[thread] != e.GetTurnId() {
			return fmt.Errorf("message.accepted on turn %s, which is not open on %s", e.GetTurnId(), thread)
		}
		if t := s.mainTurn; t != nil {
			if t.Stop == nil && stopsMain(q) {
				t.Stop = &linkv1.TurnStop{EventId: e.GetId(), Actor: e.GetActor()}
			}
			if t.TurnId == e.GetTurnId() {
				t.Taken = append(t.Taken, q)
			}
		}
		s.dequeue(id)
	case "message.cancelled":
		id := d.GetMessageCancelled().GetMessageId()
		if s.queuedByID(id) == nil {
			return fmt.Errorf("message.cancelled for %s, which is not queued", id)
		}
		s.dequeue(id)
	case "session.config.applied":
		if e.GetActor().GetKind() != "system" {
			return fmt.Errorf("session.config.applied with actor %s", e.GetActor().GetKind())
		}
		a := d.GetSessionConfigApplied()
		if a.Commit == "" || a.Config == nil {
			return fmt.Errorf("session.config.applied without a commit or a config")
		}
		for path, had := range a.Had {
			if path == "" || had == nil {
				return fmt.Errorf("session.config.applied with a change %q from %v", path, had)
			}
		}
		has := proto.CloneOf(a.Config)
		configmerge.Take(has, s.lastApplied, slices.Collect(maps.Keys(a.Refused))...)
		s.lastApplied = has
	case "session.question.asked":
		if e.TurnId == nil || s.openTurns[thread] != e.GetTurnId() {
			return fmt.Errorf("a question on turn %s, which is not open on %s", e.GetTurnId(), thread)
		}
		if e.GetActor().GetKind() != "agent" {
			return fmt.Errorf("a question asked by %s", e.GetActor().GetKind())
		}
		if len(d.GetSessionQuestionAsked().GetQuestions()) == 0 {
			return fmt.Errorf("a question request with no question")
		}
		s.questions[e.GetId()] = &question{thread: thread, turn: e.GetTurnId()}
	case "message.created":
		m := d.GetMessageCreated().GetMessage()
		if len(m.GetId()) < 4 || m.GetId()[:4] != "msg_" {
			return fmt.Errorf("message.created with id %q", m.GetId())
		}
		if state := d.GetMessageCreated().GetState(); state != "complete" && state != "superseded" && state != "unfinished" {
			return fmt.Errorf("message.created with state %q", state)
		}
	}
	return nil
}
