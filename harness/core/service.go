// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Session drives one conversation. Methods can be called concurrently and
// report acceptance, not completion. Read Events to observe execution.
//
// Commands about the main thread name its last turn that the caller knows by
// id, or "" before the first one. They are refused when another has begun
// since: the session starts one by itself for background results.
type Session struct {
	state *session
	done  chan struct{}
}

type session struct {
	ctx      context.Context
	close    context.CancelCauseFunc
	inbox    chan func()
	events   chan Event
	queue    []Event
	forward  func(Event)
	config   *Config
	model    Model
	store    Store
	tools    Tools
	base     Request
	live     Context
	history  transcript
	current  *turn
	last     string // the id of the main turn that began last
	child    bool
	readOnly bool
	workers  sync.WaitGroup
	runs     map[string]*run
}

type turn struct {
	*session
	ctx      context.Context
	cancel   context.CancelFunc
	id       string
	threadID string
	manual   bool
	steered  bool
	waiting  Shell
	question string
	answer   string
	reply    string
	usage    Usage
	trips    int
	lastStop string

	foreground bool // may not leave work running: the turn of a child or of a notification
}

// Open creates an idle session or resumes cfg.ResumeID without executing any
// work. Keep ctx alive for the lifetime of the session and call Close when done.
func Open(ctx context.Context, cfg Config, model Model, tools Tools, store Store) (*Session, error) {
	if model == nil || tools == nil || store == nil {
		return nil, errors.New("a model, tools and a store are required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := &session{config: &cfg, model: model, tools: tools, store: store,
		inbox: make(chan func()), events: make(chan Event), runs: make(map[string]*run)}
	if cfg.ResumeID != "" {
		h, err := resume(ctx, store, cfg.ResumeID)
		if err != nil {
			return nil, err
		}
		h.recoverWork()
		s.history = h
	}
	s.setModel(cfg.Model, cfg.Effort)
	s.ctx, s.close = context.WithCancelCause(ctx)
	handle := &Session{state: s, done: make(chan struct{})}
	go func() {
		defer close(handle.done)
		defer close(s.events)
		for s.wake() || s.poll(nil) {
			if t := s.current; t != nil {
				end := t.executeTurn()
				t.cancel()
				s.current = nil
				s.setModel(s.config.Model, s.config.Effort)
				end.Pending = s.pending()
				t.publish(end)
			}
		}
		s.workers.Wait()
	}()
	return handle, nil
}

// Close cancels all work, waits for workers and closes Events. It returns a
// storage failure if a background transition could not be recorded.
func (h *Session) Close() error {
	h.state.close(nil)
	<-h.done
	if err := context.Cause(h.state.ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// Events returns the ordered event stream. Consume it throughout the session;
// pending events are discarded on Close or cancellation of the session.
func (h *Session) Events() <-chan Event { return h.state.events }

// Snapshot returns a consistent view of the session, including output tails
// for running tasks. The data is read-only.
func (h *Session) Snapshot() (Snapshot, error) {
	var state Snapshot
	err := h.do(func(s *session) error {
		state = Snapshot{ConversationID: s.history.ID, Model: s.base.Model, Effort: s.base.Effort,
			Context: s.live, Threads: s.threads(), Tasks: s.tasks()}
		return nil
	})
	return state, err
}

// Set selects the model and effort of the next main turn. One that runs keeps
// its own. Without a model no main turn starts, not even for background results.
func (h *Session) Set(model, effort string) error {
	return h.do(func(s *session) error {
		if model+effort != "" {
			if err := CheckModel(s.config.Models, model, effort); err != nil {
				return err
			}
		}
		s.config.Model, s.config.Effort = model, effort
		if s.current == nil {
			s.setModel(model, effort)
		}
		return nil
	})
}

// Start persists the given inputs and starts a main turn, whose id it
// returns. Use Deliver to add input to a turn that runs.
func (h *Session) Start(last string, messages []Message) (turnID string, err error) {
	return h.start(last, messages, false)
}

// Compact starts a dedicated turn to summarize earlier steps, whose id it
// returns. It accepts no additional input and fails if there is nothing to
// summarize.
func (h *Session) Compact(last string) (turnID string, err error) { return h.start(last, nil, true) }

func (h *Session) start(last string, messages []Message, manual bool) (turnID string, err error) {
	err = h.do(func(s *session) error {
		if err := CheckModel(s.config.Models, s.base.Model, s.base.Effort); err != nil {
			return err
		}
		if s.current != nil || s.last != last {
			return ErrRefused
		}
		if !manual {
			if err := s.accept(messages); err != nil {
				return fmt.Errorf("accept turn input: %w", err)
			}
		}
		turnID = s.begin(manual, nil)
		return nil
	})
	return turnID, err
}

// begin starts a main turn. One with triggers is the session's own.
func (s *session) begin(manual bool, triggers []Trigger) string {
	if s.base.Tools == nil {
		s.configure()
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.last = rand.Text()
	s.current = &turn{session: s, ctx: ctx, cancel: cancel, id: s.last, threadID: MainThreadID, manual: manual, foreground: triggers != nil}
	s.current.publish(TurnStarted{ConversationID: s.history.ID, Context: s.live, Triggers: triggers})
	return s.last
}

// Deliver records additional input for the next inference. A foreground shell
// command moves to the background without being run a second time.
func (h *Session) Deliver(turnID string, msg Message) error {
	return h.onTurn(turnID, func(t *turn) error {
		if t.manual {
			return ErrRefused
		}
		if err := t.accept([]Message{msg}); err != nil {
			return fmt.Errorf("%w: record additional input: %w", ErrRefused, err)
		}
		if t.waiting != nil {
			t.steered = true
		}
		return nil
	})
}

// Answer responds to the pending AskUser call. Answers are keyed by question ID.
func (h *Session) Answer(turnID, callID string, answers map[string]Answer) error {
	return h.onTurn(turnID, func(t *turn) error {
		if callID == "" || t.question != callID {
			return ErrRefused
		}
		data, _ := json.Marshal(answers)
		t.question, t.answer = "", string(data)
		return nil
	})
}

// StopTurn cancels the named main turn and its foreground work only.
func (h *Session) StopTurn(turnID string) error {
	return h.onTurn(turnID, func(t *turn) error {
		t.cancel()
		if t.waiting != nil {
			t.waiting.Cancel()
		}
		return nil
	})
}

// StopThread cancels just the specified running child, if any.
func (h *Session) StopThread(id string) error { return h.stop(id) }

// StopTask cancels just the specified background shell, if running.
func (h *Session) StopTask(id string) error { return h.stop(id) }

func (h *Session) stop(id string) error {
	return h.do(func(s *session) error {
		if r := s.runs[id]; r != nil {
			r.cancel()
		}
		return nil
	})
}

func (h *Session) onTurn(id string, fn func(*turn) error) error {
	return h.do(func(s *session) error {
		t := s.current
		if t == nil || t.id != id || t.ctx.Err() != nil {
			return ErrRefused
		}
		return fn(t)
	})
}

func (h *Session) do(fn func(*session) error) error {
	reply := make(chan error, 1)
	s := h.state
	if !s.post(func() { reply <- fn(s) }) {
		return context.Cause(s.ctx)
	}
	return <-reply
}

func (s *session) post(fn func()) bool {
	select {
	case s.inbox <- fn:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// pending says whether wake starts a turn.
func (s *session) pending() bool {
	return s.ctx.Err() == nil && s.current == nil && s.base.Model != "" && len(s.history.Work.Notices) != 0
}

// wake starts a turn for the background results that wait for one.
func (s *session) wake() bool {
	if !s.pending() {
		return false
	}
	triggers := s.history.consumeNotices()
	if s.checkpoint() != nil {
		return false
	}
	s.begin(false, triggers)
	return true
}

func (s *session) publish(e Event) {
	if s.forward != nil {
		s.forward(e)
		return
	}
	s.queue = append(s.queue, e)
}

func (t *turn) publish(data EventData) {
	t.session.publish(Event{ThreadID: t.threadID, TurnID: t.id, Data: data})
}

func (s *session) poll(done <-chan struct{}) bool {
	if s.ctx.Err() != nil {
		return false
	}
	var out chan Event
	var next Event
	if len(s.queue) != 0 {
		out, next = s.events, s.queue[0]
	}
	select {
	case <-done:
		return false
	case <-s.ctx.Done():
		return false
	case fn := <-s.inbox:
		fn()
	case out <- next:
		s.queue[0] = Event{}
		s.queue = s.queue[1:]
	}
	return true
}

func (s *session) wait(done <-chan struct{}) {
	for s.poll(done) {
	}
}

func (t *turn) work(fn func()) {
	if t.child {
		fn()
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	t.wait(done)
	<-done
}

func (t *turn) executeTurn() TurnEnded {
	started := time.Now()
	err := t.run()
	end := TurnEnded{Outcome: "completed", Usage: t.usage, Context: t.live, RoundTrips: t.trips,
		StopReason: t.lastStop, Duration: time.Since(started)}
	if t.ctx.Err() != nil {
		end.Outcome = "stopped"
	} else if err != nil {
		end.Outcome, end.Err = "failed", err
	}
	return end
}
