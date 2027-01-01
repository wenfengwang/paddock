// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"cmp"
	"slices"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	viewv1 "github.com/wenfengwang/paddock/internal/proto/paddock/view/v1"
)

const (
	stateRunning    = "running"
	stateIdle       = "idle"
	stateKilled     = "killed"
	stateUnknown    = "unknown"
	stateQueued     = "queued"
	statePending    = "pending"
	stateAnswered   = "answered"
	stateClosed     = "closed"
	stateStreaming  = "streaming"
	stateComplete   = "complete"
	stateUnfinished = "unfinished"
	mainThreadID    = "main"
)

func (f *Fold) Record(e *corev1.Event) {
	if !f.wants(e) {
		return
	}
	f.at, f.head = e.GetSeq(), e.GetSeq()
	if e.GetData().GetSessionLifecycleCreated() != nil {
		f.sessionCreated()
	}
	if e.SessionId != nil && Activity(e.GetType()) {
		f.rec.Summary.LastActivityAt = e.GetRecordedAt()
	}
	if t := f.rec.Daemon.MainTurn; t != nil && t.TurnId == e.GetTurnId() && acts(e.GetData()) {
		t.Acted, f.rec.Taken = true, nil
	}
	switch d := e.GetData().GetData().(type) {
	case *corev1.EventData_SessionLifecycleDeleted:
		f.sessionDeleted(e)
	case *corev1.EventData_SessionThreadStarted:
		f.threadStarted(e, d.SessionThreadStarted)
	case *corev1.EventData_SessionThreadEnded:
		f.threadEnded(e, d.SessionThreadEnded)
	case *corev1.EventData_SessionThreadKilled:
		if th := f.thread(e.GetThreadId()); th != nil && th.pb.Kind != "main" && open(th.pb.State) && th.OpenTurn == e.GetTurnId() {
			f.kill(th, d.SessionThreadKilled.GetReason(), stampOf(e))
		}
	case *corev1.EventData_SessionTurnStarted:
		f.turnStarted(e, d.SessionTurnStarted)
	case *corev1.EventData_SessionTurnEnded:
		f.turnEnded(e, d.SessionTurnEnded)
	case *corev1.EventData_SessionTaskStarted:
		f.taskStarted(e, d.SessionTaskStarted)
	case *corev1.EventData_SessionTaskEnded:
		f.taskEnded(e, d.SessionTaskEnded)
	case *corev1.EventData_SessionTaskKilled:
		if tk := f.task(d.SessionTaskKilled.GetTaskId()); tk != nil && open(tk.pb.State) {
			f.kill(tk, d.SessionTaskKilled.GetReason(), stampOf(e))
		}
	case *corev1.EventData_SessionQuestionAsked:
		it := f.item(e, f.turn(e.GetTurnId()))
		it.State = statePending
		f.hold(&kept{it, true})
	case *corev1.EventData_SessionQuestionAnswered:
		f.answered(e, d.SessionQuestionAnswered)
	case *corev1.EventData_MessageQueued:
		f.queued(e, d.MessageQueued.GetMessage())
	case *corev1.EventData_MessageAccepted:
		f.accepted(e, d.MessageAccepted)
	case *corev1.EventData_MessageCancelled:
		if in := f.kept(d.MessageCancelled.GetMessageId()); in != nil && in.pb.State == stateQueued {
			f.settle(in, "cancelled", e, f.here())
		}
	case *corev1.EventData_MessageCreated:
		if plan := d.MessageCreated.GetMessage().GetPlan(); plan != nil {
			if th := f.thread(e.GetThreadId()); th != nil {
				th.pb.Plan = &corev1.PlanItemList{Values: plan.GetItems()}
				f.hold(th)
			}
		}
	default:
		if e.SessionId == nil {
			f.agentEvent(e)
		}
	}
}

func (f *Fold) sessionCreated() {
	f.rec = &viewv1.Session{Summary: &publicv1.SessionSummary{}, Daemon: &linkv1.SessionState{}}
	pb := &publicv1.Thread{Id: mainThreadID, Generation: 1, Kind: "main", State: stateIdle, Position: f.here()}
	f.hold(&thread{&viewv1.Thread{Thread: pb}, pb})
}

func (f *Fold) threadStarted(e *corev1.Event, d *corev1.SessionThreadStartedData) {
	id := threadIDOf(e)
	if d.GetKind() == "main" || id == mainThreadID {
		th := f.thread(mainThreadID)
		th.LiveFrom = f.at
		th.pb.HarnessSessionId, f.rec.Daemon.HarnessSessionId = d.HarnessSessionId, d.HarnessSessionId
		if th.pb.StartedAt == nil {
			th.pb.StartedAt = stampOf(e)
		}
		f.hold(th)
		return
	}
	pb := &publicv1.Thread{Id: id, Generation: 1, Kind: d.GetKind(), ParentThreadId: d.ParentThreadId, SpawnedBy: d.SpawnedBy, AgentType: d.AgentType,
		Description: d.Description, Prompt: d.Prompt, Background: d.Background, HarnessSessionId: d.HarnessSessionId, State: stateRunning,
		StartedAt: stampOf(e), Position: f.here()}
	th, old := &thread{&viewv1.Thread{Thread: pb, LiveFrom: f.at, SpawnedIn: Place(e)}, pb}, f.thread(id)
	if old == nil || lineOf(old) != lineOf(th) {
		f.count(lineOf(th))
	}
	if old != nil {
		f.leave(old, "superseded", stampOf(e))
		th.Turns, th.SpawnedIn = old.Turns, cmp.Or(th.SpawnedIn, old.SpawnedIn)
		pb.Position, pb.Generation = old.pb.Position, old.pb.Generation
		if ended(old.pb.State) {
			pb.Generation++
		} else {
			pb.Plan = old.pb.Plan
		}
	}
	f.hold(th)
}

func (f *Fold) threadEnded(e *corev1.Event, d *corev1.SessionThreadEndedData) {
	th := f.thread(e.GetThreadId())
	if th == nil || th.pb.Kind == "main" {
		return
	}
	f.leave(th, "superseded", stampOf(e))
	f.change(th, d.GetOutcome(), nil, stampOf(e))
}

// change gives a thread or a task another state. A thread has that of its open turn.
func (f *Fold) change(w work, state string, reason *string, end *publicv1.Stamp) {
	if th, ok := w.(*thread); ok && th.OpenTurn != "" {
		w = f.turn(th.OpenTurn)
	}
	w.set(state, reason, end)
	if t, ok := w.(*turn); ok && !open(state) {
		f.finish(t)
	}
	f.hold(w)
}

func (f *Fold) kill(w work, reason string, end *publicv1.Stamp) {
	f.change(w, stateKilled, &reason, end)
}

// follow has a thread take the state of its open turn.
func (f *Fold) follow(t *turn) {
	th := f.thread(t.pb.ThreadId)
	if th.OpenTurn != t.pb.Id {
		return
	}
	th.set(t.pb.State, t.pb.Reason, t.pb.EndedAt)
	if open(t.pb.State) {
		th.pb.OpenTurnId = &t.pb.Id
	} else if ended(t.pb.State) {
		th.OpenTurn = ""
		th.set(stateIdle, nil, nil)
	}
	f.hold(th)
}

// leave has the thread's turn take no more events, and kills it when nothing ended it.
func (f *Fold) leave(th *thread, reason string, end *publicv1.Stamp) {
	if t := f.turn(th.OpenTurn); t != nil && open(t.pb.State) {
		f.kill(t, reason, end)
	}
	th.OpenTurn = ""
}

func (f *Fold) turnStarted(e *corev1.Event, d *corev1.SessionTurnStartedData) {
	if threadIDOf(e) == mainThreadID {
		f.beginMain(e, d)
	}
	th := f.thread(e.GetThreadId())
	if th == nil {
		return
	}
	f.leave(th, "superseded", stampOf(e))
	th.Turns++
	pb := &publicv1.Turn{Id: e.GetTurnId(), ThreadId: th.pb.Id, Generation: th.pb.Generation, Index: th.Turns, HarnessTurnId: d.HarnessTurnId,
		State: stateRunning, StartedAt: stampOf(e), Position: f.here(), Results: []*publicv1.RunResult{}}
	if len(d.GetTriggers()) > 0 {
		pb.Triggers = &publicv1.TriggerList{Values: d.GetTriggers()}
	}
	t := &turn{Turn: &viewv1.Turn{Turn: pb, ContinuedIn: d.GetVia().GetTurnId()}, pb: pb}
	if f.src == nil {
		t.items = map[string]*publicv1.Item{}
	}
	th.OpenTurn = pb.Id
	if th.pb.Kind == "main" {
		pb.Origin = d.Origin
		f.rec.Summary.LastTurn = &publicv1.SessionLastTurn{Id: pb.Id}
		if th.pb.StartedAt == nil {
			th.pb.StartedAt = stampOf(e)
		}
	}
	f.hold(t)
}

func (f *Fold) turnEnded(e *corev1.Event, d *corev1.SessionTurnEndedData) {
	t := f.turn(e.GetTurnId())
	if t == nil || ended(t.pb.State) {
		return
	}
	t.pb.Error, t.pb.Stats = d.Error, d.Summary
	if d.GetOutcome() == "stopped" {
		t.pb.StoppedBy = e.GetActor()
	}
	f.change(t, d.GetOutcome(), d.Reason, stampOf(e))
	if t.pb.ThreadId != mainThreadID {
		return
	}
	f.endMain(e, d)
	f.rec.Summary.Turns++
	f.rec.Summary.TurnsDurationMs += elapsedMs(t.pb.GetStartedAt().GetRecordedAt(), e.GetRecordedAt())
	switch {
	case d.GetOutcome() == "interrupted":
		reason := d.GetReason()
		if f.rec.KilledBy != "" && f.rec.KilledBy == e.GetCause() {
			reason = f.rec.KillReason
		}
		f.killChildren(reason, stampOf(e))
	case d.GetOutcome() == "stopped" && d.Summary == nil:
		f.killForeground(t.pb.Id, stampOf(e))
	}
}

func (f *Fold) taskStarted(e *corev1.Event, d *corev1.SessionTaskStartedData) {
	pb := &publicv1.Task{Id: d.GetTaskId(), ThreadId: threadIDOf(e), Kind: d.GetKind(), Command: d.Command,
		Description: d.Description, State: stateRunning, StartedAt: stampOf(e), Position: f.here()}
	if e.TurnId != nil {
		pb.StartedBy = &publicv1.TaskStartedBy{TurnId: e.GetTurnId()}
	}
	tk, old := &task{pb, f.at}, f.task(pb.Id)
	if old != nil {
		tk.first = old.first
	}
	if old == nil || lineOf(old) != lineOf(tk) {
		f.count(lineOf(tk))
	}
	f.hold(tk)
}

func (f *Fold) taskEnded(e *corev1.Event, d *corev1.SessionTaskEndedData) {
	tk := f.task(d.GetTaskId())
	if tk == nil || ended(tk.pb.State) {
		return
	}
	tk.pb.ExitCode, tk.pb.Output = d.ExitCode, d.Output
	f.change(tk, d.GetOutcome(), nil, stampOf(e))
}

func (f *Fold) queued(e *corev1.Event, m *corev1.Message) {
	in := f.item(e, nil)
	in.Id, in.ThreadId, in.State, in.Type, in.Data, in.Message, in.Actor = m.GetId(), mainThreadID, stateQueued, nil, nil, m, e.GetActor()
	if turn := f.thread(mainThreadID).OpenTurn; turn != "" {
		in.QueuedDuringTurn = &turn
	}
	f.hold(&kept{in, true})
	f.notice(m.GetSystem().GetReason(), e.GetCause())
}

func (f *Fold) accepted(e *corev1.Event, d *corev1.MessageAcceptedData) {
	in := f.kept(d.GetMessageId())
	if in == nil || in.pb.State != stateQueued {
		return
	}
	if t := f.rec.Daemon.MainTurn; t != nil {
		if t.Stop == nil && stopsMain(in.pb) {
			t.Stop = &linkv1.TurnStop{EventId: e.GetId(), Actor: e.GetActor()}
		}
		if t.TurnId == e.GetTurnId() {
			f.rec.Taken = append(f.rec.Taken, seqOf(in.pb.Position))
		}
	}
	in.pb.ThreadId, in.pb.TurnId, in.pb.Deliveries = threadIDOf(e), e.TurnId, d.GetDeliveries()
	f.settle(in, "accepted", e, f.here())
}

func (f *Fold) settle(in *kept, state string, e *corev1.Event, position *publicv1.Position) {
	in.open, in.pb.State, in.pb.At, in.pb.Position = false, state, stampOf(e), position
	f.hold(in)
}

func (f *Fold) answered(e *corev1.Event, d *corev1.SessionQuestionAnsweredData) {
	q := f.kept(d.GetQuestionId())
	if q == nil || q.pb.State != statePending {
		return
	}
	switch d.GetBy() {
	case "dismissed":
		q.pb.State = "dismissed"
	case "timeout":
		q.pb.State = "timed_out"
	default:
		q.pb.State = stateAnswered
	}
	q.pb.Answer = &publicv1.ItemAnswer{Answers: d.GetAnswers(), Actor: e.GetActor(), At: stampOf(e)}
	f.hold(q)
}

// waiting are the open inputs or questions in one of some states, in the order they came.
func (f *Fold) waiting(states ...string) []*kept {
	return slices.DeleteFunc(all[*kept](f.open, every), func(x *kept) bool { return !slices.Contains(states, x.pb.State) })
}

func elapsedMs(from, to string) int64 {
	a, err := time.Parse(time.RFC3339Nano, from)
	if err != nil {
		return 0
	}
	b, err := time.Parse(time.RFC3339Nano, to)
	if err != nil || b.Before(a) {
		return 0
	}
	return b.Sub(a).Milliseconds()
}
