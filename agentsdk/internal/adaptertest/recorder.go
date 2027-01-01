// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/types"
)

type (
	threadStarted  = *corev1.SessionThreadStartedData
	threadEnded    = *corev1.SessionThreadEndedData
	turnStarted    = *corev1.SessionTurnStartedData
	turnEnded      = *corev1.SessionTurnEndedData
	messageCreated = *corev1.MessageCreatedData
	taskStarted    = *corev1.SessionTaskStartedData
	taskEnded      = *corev1.SessionTaskEndedData
	errorRaised    = *corev1.SessionErrorRaisedData
	compacted      = *corev1.SessionContextCompactedData
	questionAsked  = *corev1.SessionQuestionAskedData
	accepted       = *corev1.MessageAcceptedData
)

func is[T proto.Message](ev adapter.Event) bool {
	_, ok := ev.Data.(T)
	return ok
}

func onMain[T proto.Message](ev adapter.Event) bool {
	return is[T](ev) && ev.ThreadID == types.MainThreadID
}

// Recorder keeps what a harness reports.
type Recorder struct {
	Timeout time.Duration

	t      *testing.T
	read   int
	mu     sync.Mutex
	events []adapter.Event
	more   chan struct{} // closed with the next event
	ended  bool
}

func NewRecorder(t *testing.T) *Recorder {
	return &Recorder{Timeout: time.Minute, t: t, more: make(chan struct{})}
}

func (r *Recorder) Report(ev adapter.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		r.t.Errorf("the closed harness reports %s", name(ev))
	}
	r.events = append(r.events, ev)
	close(r.more)
	r.more = make(chan struct{})
}

func (r *Recorder) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended = true
}

// All is what was reported so far.
func (r *Recorder) All() []adapter.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// find returns the place of the first event from one on that matches, once it is there.
func (r *Recorder) find(from int, what string, match func(adapter.Event) bool) int {
	r.t.Helper()
	deadline := time.After(r.Timeout)
	for {
		r.mu.Lock()
		events, more := r.events, r.more
		r.mu.Unlock()
		if i := slices.IndexFunc(events[from:], match); i >= 0 {
			return from + i
		}
		select {
		case <-more:
		case <-deadline:
			r.t.Fatalf("no %s within %s; got %s", what, r.Timeout, Describe(events))
		}
	}
}

// Wait returns the first event that matches.
func (r *Recorder) Wait(what string, match func(adapter.Event) bool) adapter.Event {
	r.t.Helper()
	i := r.find(0, what, match)
	return r.All()[i]
}

// Until returns the events up to the next one that matches, after those that it returned before.
func (r *Recorder) Until(what string, match func(adapter.Event) bool) []adapter.Event {
	r.t.Helper()
	from := r.read
	r.read = r.find(from, what, match) + 1
	return r.All()[from:r.read]
}

// Next returns the next event that matches, after those that Until returned.
func (r *Recorder) Next(what string, match func(adapter.Event) bool) adapter.Event {
	r.t.Helper()
	events := r.Until(what, match)
	return events[len(events)-1]
}

func (r *Recorder) Count(match func(adapter.Event) bool) int {
	n := 0
	for _, ev := range r.All() {
		if match(ev) {
			n++
		}
	}
	return n
}

func (r *Recorder) absent(window time.Duration, what string, match func(adapter.Event) bool) {
	r.t.Helper()
	time.Sleep(window)
	if r.Count(match) > 0 {
		r.t.Errorf("got %s", what)
	}
}
