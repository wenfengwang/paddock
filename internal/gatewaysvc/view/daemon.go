// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"fmt"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const ReasonNotPending = "question_not_pending"

func (f *Fold) Refuse(e *corev1.Event) string {
	d, thread, turn, last := e.GetData(), threadIDOf(e), e.GetTurnId(), f.rec.Daemon.GetMainTurn()
	th := f.thread(thread)
	switch e.GetType() {
	case "session.turn.started":
		switch {
		case turn == "":
			return "a turn event needs a turn id"
		case th == nil:
			return fmt.Sprintf("thread %s has not started", thread)
		case f.turn(turn) != nil:
			return fmt.Sprintf("turn %s has already started", turn)
		case thread == mainThreadID && d.GetSessionTurnStarted().Origin == nil:
			return "a main-thread turn needs an origin"
		case thread == mainThreadID && last != nil && last.End == nil:
			return fmt.Sprintf("the main thread already has open turn %s", last.TurnId)
		}
		return ""
	case "session.thread.started", "session.thread.ended", "session.thread.killed", "session.task.ended", "session.task.killed":
		return ""
	}
	if e.ThreadId != nil && e.TurnId != nil {
		switch {
		case thread != mainThreadID && (th == nil || th.OpenTurn != turn):
			return fmt.Sprintf("turn %s is not open on thread %s", turn, thread)
		case thread == mainThreadID && last.GetTurnId() != turn:
			return fmt.Sprintf("turn %s is not the main thread's latest turn", turn)
		case thread == mainThreadID && last.End != nil:
			return fmt.Sprintf("turn %s already ended", turn)
		}
	}
	switch e.GetType() {
	case "session.turn.ended":
		if thread == mainThreadID && turn == "" {
			return "a turn event needs a turn id"
		}
	case "session.model_message.stopped":
		if s := d.GetSessionModelMessageStopped(); e.GetThreadId() == "" || turn == "" || s.GetModelMessageId() == "" || s.GetStopReason() == "" {
			return "a model message stop needs a thread, turn, model message id and stop reason"
		}
	case "session.question.asked":
		return refuseAsked(e, d.GetSessionQuestionAsked().GetQuestions())
	case "session.question.answered":
		return f.refuseAnswer(e, d.GetSessionQuestionAnswered())
	case "message.queued":
		switch id := d.GetMessageQueued().GetMessage().GetId(); {
		case id == "":
			return "the message has no id"
		case f.waits(id):
			return fmt.Sprintf("message %s is already queued", id)
		}
	case "message.accepted":
		return f.refuseUnqueued(d.GetMessageAccepted().GetMessageId())
	case "message.cancelled":
		return f.refuseUnqueued(d.GetMessageCancelled().GetMessageId())
	}
	return ""
}

func refuseAsked(e *corev1.Event, asked []*corev1.Question) string {
	if e.ThreadId == nil || e.TurnId == nil {
		return "a question is asked on a thread and its open turn"
	}
	if len(asked) == 0 {
		return "a question request needs at least one question"
	}
	seen := map[string]bool{}
	for _, q := range asked {
		if q.GetId() == "" || seen[q.GetId()] {
			return "each question needs an id unique within its request"
		}
		seen[q.GetId()] = true
	}
	return ""
}

func (f *Fold) refuseAnswer(e *corev1.Event, d *corev1.SessionQuestionAnsweredData) string {
	q := f.Question(d.GetQuestionId())
	if q == nil || q.State != statePending {
		return ReasonNotPending
	}
	if e.GetThreadId() != q.ThreadId || e.GetTurnId() != q.GetTurnId() {
		return "an answer carries the thread and turn of its question"
	}
	switch d.GetBy() {
	case "user", "dismissed", "timeout":
		return ""
	}
	return fmt.Sprintf("an answer is by user, dismissed or timeout, not %q", d.GetBy())
}

func (f *Fold) waits(message string) bool {
	in := f.kept(message)
	return in != nil && in.pb.State == stateQueued
}

func (f *Fold) refuseUnqueued(message string) string {
	if f.waits(message) {
		return ""
	}
	return fmt.Sprintf("message %s is not queued", message)
}

func (f *Fold) beginMain(e *corev1.Event, d *corev1.SessionTurnStartedData) {
	turn := &linkv1.MainTurn{TurnId: e.GetTurnId(), Origin: d.GetOrigin(), StartedAt: e.GetOccurredAt(), Continues: d.Continues}
	if last := f.rec.Daemon.MainTurn; last.GetEnd() != nil && d.Continues != nil && *d.Continues == last.TurnId {
		turn.ContinuesReason = last.End.Reason
	}
	f.rec.Daemon.MainTurn, f.rec.OpenedBy, f.rec.Taken = turn, e.GetCause(), nil
}

// acts says that an event is something that the agent says or does. A tool's result is neither.
func acts(d *corev1.EventData) bool {
	m := d.GetMessageCreated().GetMessage()
	return m != nil && m.GetToolResult() == nil || d.GetSessionQuestionAsked() != nil
}

func (f *Fold) endMain(e *corev1.Event, d *corev1.SessionTurnEndedData) {
	if last := f.rec.Daemon.MainTurn; last.GetTurnId() == e.GetTurnId() {
		last.End = &linkv1.TurnEnd{EventId: e.GetId(), Outcome: d.GetOutcome(), Reason: d.Reason}
	}
}

func (f *Fold) notice(reason, cause string) {
	switch reason {
	case "interrupted":
		if t := f.rec.Daemon.MainTurn; t.GetEnd() != nil && t.End.EventId == cause {
			t.Continued = true
		}
	case "recreated", "rolled_back":
		if c := f.rec.Daemon.SandboxChange; c != nil && c.EventId == cause {
			c.Noticed = true
		}
	}
}

func (f *Fold) sandboxChanged(event, reason string) {
	switch change := f.rec.Daemon.SandboxChange; reason {
	case "recreated":
		f.rec.Daemon.HarnessSessionId = nil
	case "rolled_back":
		if change.GetReason() == "recreated" && !change.Noticed {
			return
		}
	default:
		return
	}
	f.rec.Daemon.SandboxChange = &linkv1.SandboxChange{EventId: event, Reason: reason}
}

func stopsMain(in *publicv1.Item) bool {
	stop := in.Message.GetStop()
	return in.Message.GetKind() == "user.stop" && stop.GetThreadId() == "" && stop.GetTaskId() == ""
}

// Stop is the stop that the open main turn has to end with: the first that
// was accepted since it began or else the first that is queued, with its seq.
func (f *Fold) Stop() (stop *linkv1.TurnStop, queued int64) {
	if stop := f.rec.Daemon.MainTurn.GetStop(); stop != nil {
		return clone(stop), 0
	}
	for _, in := range f.waiting(stateQueued) {
		if stopsMain(in.pb) {
			return &linkv1.TurnStop{Actor: in.pb.Actor}, seqOf(in.pb.Position)
		}
	}
	return nil, 0
}

type Facts struct {
	State    *linkv1.SessionState
	OpenedBy string
	Queued   []int64
	Taken    []int64
	Answers  []int64
}

func (f *Fold) Facts() Facts {
	out := Facts{State: clone(f.rec.Daemon), OpenedBy: f.rec.OpenedBy, Taken: f.rec.Taken}
	if t := out.State.MainTurn; t.GetEnd() != nil && (t.End.Outcome != "interrupted" || t.Continued) {
		t.Stop, out.Taken = nil, nil
	}
	for _, in := range f.waiting(stateQueued) {
		out.Queued = append(out.Queued, seqOf(in.pb.Position))
	}
	for _, q := range f.waiting(stateAnswered, "dismissed", "timed_out") {
		out.Answers = append(out.Answers, f.seq[key{ChangeItem, q.pb.Id}])
	}
	return out
}

func (f *Fold) OpenTurn() string {
	if t := f.rec.Daemon.MainTurn; t != nil && t.End == nil && !f.rec.Deleted {
		return t.TurnId
	}
	return ""
}

func (f *Fold) Asks() bool { return len(f.waiting(statePending)) > 0 }

// Question is one of a turn that goes on, answered or not.
func (f *Fold) Question(id string) *publicv1.Item {
	if q := f.kept(id); q != nil && q.open && q.pb.Data.GetSessionQuestionAsked() != nil {
		return q.pb
	}
	return nil
}
