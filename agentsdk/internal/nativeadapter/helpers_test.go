// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

type (
	threadStarted = *corev1.SessionThreadStartedData
	threadEnded   = *corev1.SessionThreadEndedData
	turnStarted   = *corev1.SessionTurnStartedData
	turnEnded     = *corev1.SessionTurnEndedData
	taskStarted   = *corev1.SessionTaskStartedData
	taskEnded     = *corev1.SessionTaskEndedData
	created       = *corev1.MessageCreatedData
	partial       = *corev1.MessagePartialData
	accepted      = *corev1.MessageAcceptedData
	answerStopped = *corev1.SessionModelMessageStoppedData
	errorReport   = *corev1.SessionErrorRaisedData
	questionAsked = *corev1.SessionQuestionAskedData
	compacted     = *corev1.SessionContextCompactedData
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// session runs the adapter as the daemon will.
type session struct {
	*adaptertest.Session
	t       *testing.T
	adapter *Adapter // the one that was opened last
}

func launch(t *testing.T, e *adapter.ModelEndpoint) adaptercore.Launch {
	return adaptercore.Launch{Launch: adapter.Launch{Home: t.TempDir(), WorkDir: t.TempDir(), Model: e}}
}

func open(t *testing.T, l adaptercore.Launch, o adapter.Options, now *corev1.Config) *session {
	s := &session{t: t}
	s.Session = adaptertest.NewSession(t, adaptertest.Of(l, func(ctx context.Context, l adaptercore.Launch, o adapter.Options, now, last *corev1.Config) (*Adapter, adapter.Refused, error) {
		a, refused, err := Open(ctx, l, o, now, last)
		s.adapter = a
		return a, refused, err
	}, Refuse, ConversationFile), o, now)
	return s
}

// runs are settings with which turns may run.
func runs(model string) *corev1.Config {
	return &corev1.Config{Model: &model, PermissionMode: proto.String(string(types.PermissionBypass))}
}

// worker is the process that runs, or nil.
func (s *session) worker() *adaptercore.Process {
	if s.adapter == nil || s.adapter.Process == nil || s.adapter.Process.Err() != nil {
		return nil
	}
	return s.adapter.Process
}

// settle has a worker run with all of the settings.
func (s *session) settle() {
	s.t.Helper()
	if refused, err := s.Settle(); err != nil || len(refused) > 0 || s.worker() == nil {
		s.t.Fatalf("no worker with these settings: %v, %v", refused, err)
	}
}

// barred checks that the setting at path lets no turn start.
func (s *session) barred(refused adapter.Refused, path string, reason types.ErrorType) {
	s.t.Helper()
	var why *types.TurnError
	if !errors.As(refused[path], &why) || why.Type != reason || why.Message == "" {
		s.t.Fatalf("refused %v, want %s for the %s", refused, reason, path)
	}
}

// next is the next report but for the answers to messages.
func (s *session) next() adapter.Event {
	s.t.Helper()
	return s.Next("report", func(ev adapter.Event) bool {
		_, answer := ev.Data.(accepted)
		return !answer
	})
}

func is[T proto.Message](t *testing.T, ev adapter.Event, thread string) T {
	t.Helper()
	data, ok := ev.Data.(T)
	if !ok || ev.ThreadID != thread {
		t.Fatalf("%s reports %T %v, want %T of %s", ev.ThreadID, ev.Data, ev, data, thread)
	}
	return data
}

func failure(t *testing.T, ev adapter.Event) types.TurnError {
	t.Helper()
	why := adaptertest.Failures([]adapter.Event{ev})
	if len(why) == 0 || ev.Data.(turnEnded).Outcome != string(types.OutcomeFailed) {
		t.Fatalf("the turn did not fail: %+v", ev)
	}
	return why[0]
}

func compaction(id string) adapter.Message {
	return adapter.Message{Message: &corev1.Message{Id: id, Kind: string(types.KindUserCompact)}}
}

func notice(id, text string) adapter.Message {
	return adapter.Message{Message: &corev1.Message{Id: id, Kind: string(types.KindSystem),
		Content: &corev1.Message_System{System: &corev1.SystemContent{Text: text, Reason: "interrupted"}}}}
}

// fed is an adapter that a test gives the lines of its worker.
type fed struct {
	*Adapter
	t        *testing.T
	snapshot core.Snapshot
	sent     chan harness.Command
	events   []adapter.Event
}

func feed(t *testing.T, l adaptercore.Launch, now *corev1.Config) *fed {
	t.Helper()
	f := &fed{t: t, sent: make(chan harness.Command, 100)}
	f.Adapter = onCat(t, l, now, adaptercore.HarnessConfig{
		Command: adaptercore.Command{Name: "cat", Path: "/bin/cat"},
		Options: adapter.Options{Report: func(ev adapter.Event) { f.events = append(f.events, ev) }},
		Handle: func(line []byte) {
			var c harness.Command
			if json.Unmarshal(line, &c) != nil {
				return
			}
			if f.sent <- c; c.Op == "snapshot" {
				f.handle(encode(t, harness.Frame{ID: c.ID, Snapshot: &f.snapshot}))
			}
		},
	})
	t.Cleanup(func() { f.Close() })
	return f
}

func onCat(t *testing.T, l adaptercore.Launch, now *corev1.Config, c adaptercore.HarnessConfig) *Adapter {
	t.Helper()
	a := &Adapter{launch: l, started: now, settings: now, work: map[string]*work{}, steps: map[string]*step{}}
	c.Interrupt, c.Gone = a.interrupt, a.gone
	check(t, a.Run(c))
	return a
}

func encode(t *testing.T, f harness.Frame) []byte {
	t.Helper()
	line, err := json.Marshal(f)
	check(t, err)
	return line
}

func (f *fed) line(frame harness.Frame) []adapter.Event {
	f.t.Helper()
	line := encode(f.t, frame)
	f.Lock()
	defer f.Unlock()
	f.events = nil
	f.handle(line)
	return f.events
}

func (f *fed) event(thread, turn string, data core.EventData) []adapter.Event {
	f.t.Helper()
	return f.line(harness.Frame{Event: &core.Event{ThreadID: thread, TurnID: turn, Data: data}})
}
