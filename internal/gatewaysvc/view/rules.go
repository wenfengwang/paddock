// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"cmp"
	"maps"
	"slices"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// An input that waits when its session is deleted is refused right before
// the deletion, in the order it came: its place in the queue counts from here.
const refusedFrom = 500000

// The rules that decide killed and unknown are a public contract:
//
//  1. The main turn ends interrupted: the session's open child-thread
//     turns, child threads with no turn yet and tasks are killed with the
//     interrupt's reason, or with rule 2's when its event caused the
//     interrupt.
//  2. An agent-level daemon upgrade, sandbox reboot, loss, recreation or
//     rollback kills the same in every session (daemon_update, daemon_hung
//     or cold_boot, sandbox_lost, recreated, rolled_back).
//  3. A new turn on a thread, or the thread restarting or ending, kills its
//     previous open turn (superseded).
//  4. Deleting the session kills everything open, idle child threads too
//     (session_deleted).
//  5. While the sandbox sleeps, open child-thread turns not waiting on a
//     question, child threads with no turn yet and open tasks are unknown
//     (sandbox_asleep), never killed. When it wakes they run again.
//  6. What the daemon finds gone is killed (not_running), and so is what a
//     daemon left running that crashed or restarted, unless rule 1 or 7
//     ends it.
//  7. A main turn stopped by ending the harness process (no summary) kills
//     the open turns of the foreground child threads it spawned (stopped).
//
// An end event that comes after a kill wins: the object takes the event's
// state and reason. Rule 6 is recorded as session.thread.killed or
// session.task.killed, and the killed object's end is that event's stamp.

// finish closes what a turn that ended or was killed left open.
func (f *Fold) finish(t *turn) {
	t.Closed = cmp.Or(t.Closed, f.at)
	for _, q := range all[*kept](f.open, func(r Row) bool { return r.Parent == t.pb.Id }) {
		k := key{ChangeItem, q.pb.Id}
		q.open, f.dirty[k] = false, true
		delete(f.open, k)
		if q.pb.State == statePending {
			q.pb.State = stateClosed
			f.hold(q)
		}
	}
	f.closeContent(t)
}

func (f *Fold) killChildren(reason string, end *publicv1.Stamp) {
	for _, w := range f.children() {
		f.kill(w, reason, end)
		if th, ok := w.(*thread); ok {
			th.OpenTurn = ""
		}
	}
}

func (f *Fold) killForeground(turn string, end *publicv1.Stamp) {
	for _, w := range f.children() {
		if f.inside(w, turn) {
			f.kill(w, "stopped", end)
		}
	}
}

// inside says that a child thread runs in the foreground of a turn, and ends with it when it is stopped.
func (f *Fold) inside(w work, turn string) bool {
	th, ok := w.(*thread)
	return ok && th.OpenTurn != "" && !th.pb.GetBackground() && (th.SpawnedIn == turn || f.turn(th.OpenTurn).ContinuedIn == turn)
}

// Left ends what a daemon that is gone left running: everything beside an idle main thread, and beside a turn that has to
// end as stopped what does not end with it. Any other turn ends as interrupted, and all of it with it.
func (f *Fold) Left() []*corev1.Event {
	turn := f.OpenTurn()
	if stop, _ := f.Stop(); turn != "" && stop == nil {
		return nil
	}
	const reason = "not_running"
	var out []*corev1.Event
	for _, w := range f.children() {
		if turn != "" && f.inside(w, turn) {
			continue
		}
		e := &corev1.Event{SessionId: &f.sessionID}
		switch w := w.(type) {
		case *thread:
			e.ThreadId, e.TurnId = &w.pb.Id, w.pb.OpenTurnId
			e.Data = &corev1.EventData{Data: &corev1.EventData_SessionThreadKilled{SessionThreadKilled: &corev1.SessionThreadKilledData{Reason: reason}}}
		case *task:
			e.ThreadId = &w.pb.ThreadId
			e.Data = &corev1.EventData{Data: &corev1.EventData_SessionTaskKilled{SessionTaskKilled: &corev1.SessionTaskKilledData{TaskId: w.pb.Id, Reason: reason}}}
		}
		out = append(out, e)
	}
	return out
}

func (f *Fold) sessionDeleted(e *corev1.Event) {
	const reason = "session_deleted"
	f.rec.Deleted = true
	f.read(ChangeThread, top, 0, 0, 0)
	for _, th := range all[*thread](f.objects, every) {
		if open(th.pb.State) || th.pb.State == stateIdle && th.pb.Kind != "main" {
			f.kill(th, reason, stampOf(e))
		}
	}
	f.killChildren(reason, stampOf(e))
	for i, in := range f.waiting(stateQueued) {
		f.settle(in, "refused", e, pos(encodeLivePosition(f.at-1, uint64(refusedFrom+i))))
	}
}

// asks says that a thread waits for the answer to a question.
func (f *Fold) asks(w work) bool {
	th, ok := w.(*thread)
	return ok && slices.ContainsFunc(f.waiting(statePending), func(q *kept) bool { return q.pb.ThreadId == th.pb.Id })
}

// Busy says that something goes on which does not wait for an answer.
func (f *Fold) Busy() bool {
	threads := append(f.children(), f.thread(mainThreadID))
	return slices.ContainsFunc(threads, func(w work) bool { return open(w.state()) && !f.asks(w) })
}

func (f *Fold) sleep(asleep bool) {
	f.rec.Asleep = asleep
	state, reason := stateRunning, (*string)(nil)
	if asleep {
		state, reason = stateUnknown, proto.String("sandbox_asleep")
	}
	for _, w := range f.children() {
		if w.state() != state && !f.asks(w) {
			f.change(w, state, reason, nil)
		}
	}
}

var agentKills = map[string]string{
	"agent.daemon.upgraded":     "daemon_update",
	"agent.sandbox.lost":        "sandbox_lost",
	"agent.sandbox.recreated":   "recreated",
	"agent.sandbox.rolled_back": "rolled_back",
	"agent.sandbox.rebooted":    "",
}

func ChildKillTypes() []string { return slices.Collect(maps.Keys(agentKills)) }

// agentEvent folds an event that names no session: it is part of the state of
// every session that is open, and no session's row is written for it.
func (f *Fold) agentEvent(e *corev1.Event) {
	switch e.GetType() {
	case "agent.sandbox.slept", "agent.sandbox.lost":
		f.sleep(true)
	case "agent.sandbox.failed":
		if e.GetData().GetAgentSandboxFailed().GetReason() == "daemon_hung" {
			f.sleep(true)
		}
	case "agent.sandbox.woke", "agent.sandbox.recreated", "agent.sandbox.rolled_back", "agent.sandbox.rebooted":
		f.sleep(false)
	}
	if reason, ok := agentKills[e.GetType()]; ok {
		reason = cmp.Or(reason, e.GetData().GetAgentSandboxRebooted().GetReason())
		f.rec.KilledBy, f.rec.KillReason = e.GetId(), reason
		f.sandboxChanged(e.GetId(), reason)
		f.killChildren(reason, stampOf(e))
	}
}
