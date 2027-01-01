// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type State int

const (
	Idle State = iota
	Starting
	Running
)

// mainTurn is the turn of the main thread, and the messages that the harness was given. Each of them gets one answer:
// that a turn took it, after that turn's start, or why none did, before the turn's end.
type mainTurn struct {
	// Conversation is the harness's id of the one that the next turn goes on with or begins, or "" for a turn in none.
	Conversation string
	State        State
	Unanswered   []string // the ids of the messages without an answer

	started string // the conversation that is reported
	origin  string
	stop    *time.Timer // not nil in a turn that is to stop
	n       int
}

// Start has write give the harness the messages of a new turn. While a turn runs, that is the answer to them.
func (h *Harness) Start(msgs []adapter.Message, write func()) error {
	h.Lock()
	defer h.Unlock()
	if h.ended() {
		return adapter.ErrEnded
	}
	origin, ids := types.OriginSystem, make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.GetId()
		if m.GetKind() != string(types.KindSystem) {
			origin = types.OriginUser
		}
	}
	h.Unanswered = append(h.Unanswered, ids...)
	if h.State != Idle {
		h.Answer(adapter.ErrTurnRunning, ids...)
		return nil
	}
	h.State, h.origin = Starting, string(origin)
	write()
	return nil
}

// Give has write give the harness a message for the turn that runs.
func (h *Harness) Give(m adapter.Message, write func()) error {
	h.Lock()
	defer h.Unlock()
	if h.ended() {
		return adapter.ErrEnded
	}
	h.Unanswered = append(h.Unanswered, m.GetId())
	switch {
	case h.State != Running:
		h.Answer(&types.RefusedError{Reason: "the main thread has no running turn"}, m.GetId())
	case h.Stopping():
		h.Answer(&types.RefusedError{Reason: "the turn is stopping"}, m.GetId())
	default:
		write()
	}
	return nil
}

func (h *Harness) StopTurn() {
	h.Lock()
	defer h.Unlock()
	if h.State == Idle || h.Stopping() {
		return
	}
	n := h.n
	h.stop = time.AfterFunc(h.config.StopGrace, func() { h.force(n) })
	h.config.Interrupt()
}

func (h *Harness) force(n int) {
	h.Lock()
	defer h.Unlock()
	if n != h.n {
		return
	}
	h.Process.Kill()
	h.config.Gone()
	h.End(nil, nil)
	h.Refuse(&types.RefusedError{Reason: "the turn was stopped before the harness took the message"})
}

// Idle says whether nothing runs that a new process would end.
func (h *Harness) Idle() bool {
	h.Lock()
	defer h.Unlock()
	return h.State == Idle
}

// The rest is for a caller that holds the lock.

// Stopping says whether the turn is to stop, though it may go on for a while.
func (h *Harness) Stopping() bool { return h.stop != nil }

// Begin reports the start of a turn. Without another origin in d it is the turn that Start asked for, or else one of
// the harness's own.
func (h *Harness) Begin(d *corev1.SessionTurnStartedData) {
	if h.State == Running {
		return
	}
	if d.Origin == nil && h.State == Starting {
		d.Origin = &h.origin
	} else if d.Origin == nil {
		d.Origin = proto.String(string(types.OriginHarness))
	}
	h.State = Running
	if id := h.Conversation; id != "" && id != h.started {
		h.started = id
		h.Emit(types.MainThreadID, &corev1.SessionThreadStartedData{Kind: string(types.ThreadMain), HarnessSessionId: &id})
	}
	h.Emit(types.MainThreadID, d)
	if h.Stopping() {
		h.config.Interrupt()
	}
}

// Say reports something of the turn that runs, and nothing without one.
func (h *Harness) Say(data proto.Message) bool {
	if h.State == Running {
		h.Emit(types.MainThreadID, data)
	}
	return h.State == Running
}

// Answer says that the harness has taken messages, which begins the turn that Start asked for, or why it has not.
func (h *Harness) Answer(err error, ids ...string) {
	for _, id := range slices.Clone(ids) {
		i := slices.Index(h.Unanswered, id)
		if i < 0 {
			continue
		}
		h.Unanswered = slices.Delete(h.Unanswered, i, i+1)
		if err == nil {
			h.Begin(&corev1.SessionTurnStartedData{})
		}
		h.Report(adapter.Event{ThreadID: types.MainThreadID, Data: &corev1.MessageAcceptedData{MessageId: id}, Err: err})
	}
	if h.State == Starting && len(h.Unanswered) == 0 {
		h.reset()
	}
}

// Refuse answers every message that has no answer.
func (h *Harness) Refuse(err error) { h.Answer(err, h.Unanswered...) }

// End reports the end of the turn that runs. cause is why it failed, or nil.
func (h *Harness) End(cause *types.TurnError, sum *corev1.TurnStats) {
	if h.State != Running {
		return
	}
	end := &corev1.SessionTurnEndedData{Outcome: string(types.OutcomeCompleted), Summary: sum}
	var left error = &types.RefusedError{Reason: "the turn ended before the harness took the message"}
	if h.Stopping() {
		end.Outcome = string(types.OutcomeStopped)
	} else if cause != nil {
		end.Outcome, end.Error, left = string(types.OutcomeFailed), adapter.Failed(cause), cause
	}
	h.Refuse(left)
	h.DropQuestions(types.MainThreadID)
	h.Emit(types.MainThreadID, end)
	h.reset()
}

func (h *Harness) reset() {
	if h.stop != nil {
		h.stop.Stop()
	}
	h.State, h.stop, h.n = Idle, nil, h.n+1
}

// Text is what a message says that a turn takes.
func Text(m adapter.Message) string {
	if s := m.GetSystem(); s != nil {
		return s.GetText()
	}
	return m.GetText().GetText()
}
