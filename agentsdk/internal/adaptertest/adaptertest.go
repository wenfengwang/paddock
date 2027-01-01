// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type Scenario string

const (
	ScenarioTurn            Scenario = "turn"
	ScenarioTurnRejected    Scenario = "turn-rejected"
	ScenarioDeliver         Scenario = "deliver"
	ScenarioDeliverRefused  Scenario = "deliver-refused"
	ScenarioStop            Scenario = "stop"
	ScenarioStopIgnored     Scenario = "stop-ignored"
	ScenarioPartialStart    Scenario = "partial-start"
	ScenarioIdleChild       Scenario = "idle-child"
	ScenarioReopen          Scenario = "reopen"
	ScenarioResumeLost      Scenario = "resume-lost"
	ScenarioOpenFails       Scenario = "open-fails"
	ScenarioConfig          Scenario = "config"
	ScenarioQuestion        Scenario = "question"
	ScenarioQuestionStop    Scenario = "question-stop"
	ScenarioPlan            Scenario = "plan"
	ScenarioCommands        Scenario = "commands"
	ScenarioCompact         Scenario = "compact"
	ScenarioCompactEmpty    Scenario = "compact-empty"
	ScenarioCompactStop     Scenario = "compact-stop"
	ScenarioUntypedError    Scenario = "untyped-error"
	ScenarioExitMidTurn     Scenario = "exit-mid-turn"
	ScenarioExitAfterAccept Scenario = "exit-after-accept"
	ScenarioFailedQuietly   Scenario = "failed-quietly"
)

var Scenarios = []Scenario{
	ScenarioTurn, ScenarioTurnRejected, ScenarioDeliver, ScenarioDeliverRefused, ScenarioStop,
	ScenarioStopIgnored, ScenarioPartialStart, ScenarioIdleChild, ScenarioReopen, ScenarioResumeLost, ScenarioOpenFails, ScenarioConfig,
	ScenarioQuestion, ScenarioQuestionStop, ScenarioPlan, ScenarioCommands,
	ScenarioCompact, ScenarioCompactEmpty, ScenarioCompactStop, ScenarioUntypedError,
	ScenarioExitMidTurn, ScenarioExitAfterAccept, ScenarioFailedQuietly,
}

const (
	SessionID         = "conformance-session"
	LostSessionID     = "conformance-lost"
	UntypedError      = "429 Too Many Requests: quota exceeded, the service is unavailable"
	QuietError        = "Reached the maximum number of turns (3)"
	ExitStatus        = 3
	ExitStderr        = "fatal: the harness lost its state"
	SecretVar         = "PADDOCK_CONFORMANCE_SECRET"
	secretPlaceholder = "paddock-placeholder-PADDOCK_CONFORMANCE_SECRET"
	credentialValue   = "conformance-credential"
)

type Harness struct {
	Capabilities types.Capabilities
	// Use puts the harness's end of a scenario in place, and returns how to open the adapter on it and the settings
	// that it starts with.
	Use func(t *testing.T, s Scenario) (Config, *corev1.Config)
	// UseEndpoint does so for a harness that reaches the models at e.
	UseEndpoint func(t *testing.T, e *adapter.ModelEndpoint) (Config, *corev1.Config)
	Questions   []*corev1.Question
	Plan        []*corev1.PlanItem
	Commands    []*corev1.Command
	// Unsupported are the settings, by their paths, that the harness never takes.
	Unsupported      []string
	UnsupportedModes []types.PermissionMode
	Timeout          time.Duration
	PartialStart     bool
	// Process is asked while a turn runs. gone says later whether the process of that turn has ended.
	Process          func(t *testing.T) (gone func() bool)
	Effort, NoEffort types.Effort
	Fast             bool
	Credential       string
	QuietFailure     string
}

func Run(t *testing.T, h Harness) {
	if h.Timeout <= 0 {
		h.Timeout = time.Minute
	}
	cases := map[Scenario]func(*suite){
		ScenarioTurn:            (*suite).turn,
		ScenarioTurnRejected:    (*suite).turnRejected,
		ScenarioDeliver:         (*suite).deliver,
		ScenarioDeliverRefused:  (*suite).deliverRefused,
		ScenarioStop:            (*suite).stop,
		ScenarioStopIgnored:     (*suite).stopIgnored,
		ScenarioPartialStart:    (*suite).partialStart,
		ScenarioIdleChild:       (*suite).idleChild,
		ScenarioReopen:          (*suite).reopen,
		ScenarioResumeLost:      (*suite).resumeLost,
		ScenarioOpenFails:       (*suite).openFails,
		ScenarioConfig:          (*suite).config,
		ScenarioQuestion:        (*suite).question,
		ScenarioQuestionStop:    (*suite).questionStop,
		ScenarioPlan:            (*suite).plan,
		ScenarioCommands:        (*suite).commands,
		ScenarioCompact:         (*suite).compact,
		ScenarioCompactEmpty:    (*suite).compactEmpty,
		ScenarioCompactStop:     (*suite).compactStop,
		ScenarioUntypedError:    (*suite).untypedError,
		ScenarioExitMidTurn:     (*suite).exitMidTurn,
		ScenarioExitAfterAccept: (*suite).exitAfterAccept,
		ScenarioFailedQuietly:   (*suite).failedQuietly,
	}
	for _, sc := range Scenarios {
		t.Run(string(sc), func(t *testing.T) {
			if sc == ScenarioPartialStart && !h.PartialStart {
				t.Skip("the harness takes all of a StartTurn's messages or none")
			}
			if sc == ScenarioConfig {
				t.Setenv(SecretVar, secretPlaceholder)
			}
			o := adapter.Options{}
			switch sc {
			case ScenarioReopen, ScenarioOpenFails:
				o.Conversation = proto.String(SessionID)
			case ScenarioResumeLost:
				o.Conversation = proto.String(LostSessionID)
			}
			c, now := h.Use(t, sc)
			s := &suite{Session: NewSession(t, c, o, now), t: t, h: h, resumed: o.Conversation != nil, stoppedAt: -1}
			s.Timeout = h.Timeout
			cases[sc](s)
			s.finish()
		})
	}
}

type suite struct {
	*Session
	t         *testing.T
	h         Harness
	resumed   bool
	stoppedAt int
}

func (s *suite) finish() {
	t := s.t
	t.Helper()
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	for _, problem := range CheckEvents(s.All(), s.h.Capabilities, s.resumed, s.stoppedAt) {
		t.Error(problem)
	}
	if t.Failed() {
		t.Logf("the harness reported %s", Describe(s.All()))
	}
}

func (s *suite) startTurn(msgs ...adapter.Message) {
	s.t.Helper()
	if err := s.StartTurn(msgs...); err != nil {
		s.t.Fatalf("StartTurn: %v", err)
	}
	s.wantUserTurn("a turn StartTurn started with user messages")
}

func (s *suite) wantUserTurn(what string) {
	s.t.Helper()
	ev := s.Next("the main thread's TurnStarted", onMain[turnStarted])
	if origin := ev.Data.(turnStarted).GetOrigin(); origin != string(types.OriginUser) {
		s.t.Errorf("%s has origin %q, want user", what, origin)
	}
}

func (s *suite) mainTurnEnd() adapter.Event {
	s.t.Helper()
	return s.Next("the main thread's turn end", onMain[turnEnded])
}

func endOf(ev adapter.Event) string {
	end := ev.Data.(turnEnded)
	if end.Error != nil {
		return fmt.Sprintf("%s (%s: %q, HTTP status %v)", end.Outcome, end.Error.Type, end.Error.Message, deref(end.Error.HttpStatus))
	}
	return end.Outcome
}

func (s *suite) wantCompleted(what string) {
	s.t.Helper()
	if ev := s.mainTurnEnd(); endOf(ev) != "completed" {
		s.t.Errorf("%s ended %s, want completed", what, endOf(ev))
	}
}

func (s *suite) wantStopped(what string) turnEnded {
	s.t.Helper()
	ev := s.mainTurnEnd()
	if endOf(ev) != "stopped" {
		s.t.Errorf("%s ended %s, want stopped", what, endOf(ev))
	}
	return ev.Data.(turnEnded)
}

func (s *suite) wantFailed(what string) (turnEnded, types.TurnError) {
	s.t.Helper()
	ev := s.mainTurnEnd()
	end := ev.Data.(turnEnded)
	if end.Error == nil || end.Outcome != string(types.OutcomeFailed) {
		s.t.Fatalf("%s ended %s, want failed", what, endOf(ev))
	}
	return end, why(end)
}

func (s *suite) stopTurn() {
	if s.stoppedAt < 0 {
		s.stoppedAt = len(s.All())
	}
	s.Adapter.StopTurn()
}

func (s *suite) turn() {
	t := s.t
	s.startTurn(Text("m1", "first"), Text("m2", "second"))
	s.wantCompleted("the turn")
	events := s.All()
	for _, ev := range events {
		if onMain[threadStarted](ev) {
			break
		}
		if onMain[turnStarted](ev) {
			t.Fatal("the main thread's TurnStarted comes before its ThreadStarted")
		}
	}
	streamed, pieces := false, map[string]bool{}
	for _, ev := range events {
		switch e := ev.Data.(type) {
		case *corev1.MessagePartialData:
			pieces[e.MessageId] = true
		case messageCreated:
			streamed = streamed || pieces[e.GetMessage().GetId()]
		}
	}
	if !streamed {
		t.Error("no MessageCreated completed a stream of MessagePartial pieces")
	}
	if main := s.Thread(types.MainThreadID); main == nil || main.Running {
		t.Errorf("the main thread after its turn is %v, want one that rests", main)
	}
	var refused *types.RefusedError
	if err := s.Deliver(Text("m3", "late")); !errors.As(err, &refused) {
		t.Errorf("Deliver after the turn ended = %v, want a *RefusedError so the message stays queued", err)
	}
}

func (s *suite) turnRejected() {
	if err := s.StartTurn(Text("m1", "hello")); err == nil {
		s.t.Fatal("StartTurn returned nil although the harness refused the turn")
	}
	s.absent(300*time.Millisecond, "a main-thread turn after a refused StartTurn", func(ev adapter.Event) bool {
		return onMain[turnStarted](ev) || onMain[turnEnded](ev)
	})
}

func (s *suite) untypedError() {
	t := s.t
	s.startTurn(Text("m1", "fail"))
	_, failed := s.wantFailed("a turn whose error has no typed signal")
	want := types.TurnError{Type: types.ErrorHarnessFailed, Message: UntypedError}
	if !reflect.DeepEqual(failed, want) {
		t.Errorf("TurnFailed error %+v, want harness_failed with the harness's message unchanged and no status", failed)
	}
	var raised []errorRaised
	for _, ev := range s.All() {
		if onMain[errorRaised](ev) {
			raised = append(raised, ev.Data.(errorRaised))
		}
	}
	if len(raised) == 0 {
		t.Fatal("no ErrorRaised for the failed turn")
	}
	for _, e := range raised {
		if e.Type != string(types.ErrorHarnessFailed) || e.Message != UntypedError || e.HttpStatus != nil {
			t.Errorf("ErrorRaised %v, want harness_failed with the harness's message unchanged and no status", e)
		}
	}
	if last := raised[len(raised)-1]; last.Type != string(failed.Type) || last.Message != failed.Message {
		t.Errorf("the turn failed with %+v, not with the error it raised last, %v", failed, last)
	}
}

func exited(e types.TurnError) bool {
	return e.Type == types.ErrorHarnessFailed && e.HTTPStatus == nil && strings.HasSuffix(e.Message, fmt.Sprintf("ended: exit status %d\n%s", ExitStatus, ExitStderr))
}

func (s *suite) wantExitError(what string) {
	s.t.Helper()
	failed, e := s.wantFailed(what)
	if !exited(e) {
		s.t.Errorf("the turn failed with %+v, want harness_failed saying the process ended with status %d and what it said last", e, ExitStatus)
	}
	if failed.Summary != nil {
		s.t.Errorf("the turn whose process exited has summary %v, want none", failed.Summary)
	}
}

// again sends one more message at once after the process of a turn has ended. A new one takes it, in the same
// conversation.
func (s *suite) again() {
	s.t.Helper()
	s.startTurn(Text("m2", "go on"))
	s.wantCompleted("the turn after that")
	if n := s.Count(onMain[threadStarted]); n != 1 {
		s.t.Errorf("the conversation started %d times, want once", n)
	}
}

func (s *suite) exitMidTurn() {
	t := s.t
	s.startTurn(Text("m1", "work"))
	s.wantExitError("a turn whose harness process exited")
	time.Sleep(300 * time.Millisecond)
	evs := s.All()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].ThreadID == types.MainThreadID {
			if end, _ := evs[i].Data.(turnEnded); end.GetError() == nil {
				t.Errorf("%s on the main thread after its turn failed", name(evs[i]))
			}
			break
		}
	}
	s.again()
}

func (s *suite) exitAfterAccept() {
	if err := s.StartTurn(Text("m1", "work")); err != nil {
		s.t.Fatalf("StartTurn: %v", err)
	}
	s.Next("the main thread's TurnStarted", onMain[turnStarted])
	s.wantExitError("a turn whose harness process exited after taking its messages")
	s.again()
}

func (s *suite) failedQuietly() {
	s.startTurn(Text("m1", "work"))
	_, failed := s.wantFailed("a turn the harness failed without an error report")
	want := s.h.QuietFailure
	if want == "" {
		want = QuietError
	}
	if failed.Type != types.ErrorHarnessFailed || failed.Message != want {
		s.t.Errorf("the turn failed with %+v, want harness_failed with %q", failed, want)
	}
}

func (s *suite) deliver() {
	s.startTurn(Text("m1", "start"))
	if err := s.Deliver(Text("m2", "also this")); err != nil {
		s.t.Fatalf("Deliver into the running turn: %v", err)
	}
	s.wantCompleted("the main turn")
}

func (s *suite) deliverRefused() {
	s.startTurn(Text("m1", "start"))
	var refused *types.RefusedError
	if err := s.Deliver(Text("m2", "refused")); !errors.As(err, &refused) {
		s.t.Fatalf("Deliver the harness refused = %v, want a *RefusedError", err)
	}
	s.wantCompleted("the main turn")
}

func (s *suite) stop() {
	t := s.t
	s.startTurn(Text("m1", "work"))
	var child string
	var task taskStarted
	if s.h.Capabilities.ChildThreads {
		child = s.Next("a child ThreadStarted", childStarted).ThreadID
	}
	if s.h.Capabilities.Tasks {
		task = s.Wait("a TaskStarted", is[taskStarted]).Data.(taskStarted)
	}
	childEnd := func(ev adapter.Event) bool { return child != "" && is[threadEnded](ev) && ev.ThreadID == child }
	taskEnd := func(ev adapter.Event) bool {
		e, ok := ev.Data.(taskEnded)
		return ok && task != nil && e.TaskId == task.TaskId
	}
	anEnd := func(ev adapter.Event) bool { return childEnd(ev) || taskEnd(ev) }
	s.stopTurn()
	s.wantStopped("the stopped turn")
	s.absent(300*time.Millisecond, "the end of a background child thread or task after StopTurn", anEnd)
	if child != "" {
		if !slices.Contains(s.Runs(), child) {
			t.Errorf("after StopTurn %v run, want also the background child thread %s", s.Runs(), child)
		}
		if err := s.StopThread(s.ctx(), child); err != nil {
			t.Fatalf("StopThread: %v", err)
		}
		if ended := s.Wait("the child thread's ThreadEnded", childEnd).Data.(threadEnded); ended.Outcome != string(types.OutcomeStopped) {
			t.Errorf("ThreadEnded after StopThread = %s, want stopped", ended.Outcome)
		}
		if slices.Contains(s.Runs(), child) {
			t.Errorf("the child thread %s runs after its end", child)
		}
		for _, id := range []string{child, "no-such-thread"} {
			if err := s.StopThread(s.ctx(), id); err != nil {
				t.Errorf("StopThread(%s) on a thread that is not running = %v, want nil", id, err)
			}
		}
	} else if err := s.StopThread(s.ctx(), "any"); !errors.Is(err, types.ErrUnsupported) {
		t.Errorf("StopThread without ChildThreads = %v, want ErrUnsupported", err)
	}
	if task != nil {
		if !slices.Contains(s.Runs(), task.TaskId) {
			t.Errorf("after StopTurn %v run, want also the task %s", s.Runs(), task.TaskId)
		}
		if err := s.StopTask(s.ctx(), task.TaskId); err != nil {
			t.Fatalf("StopTask: %v", err)
		}
		if ended := s.Wait("the task's TaskEnded", taskEnd).Data.(taskEnded); ended.Outcome != string(types.OutcomeStopped) {
			t.Errorf("TaskEnded after StopTask = %s, want stopped", ended.Outcome)
		}
		if slices.Contains(s.Runs(), task.TaskId) {
			t.Errorf("the task %s runs after its end", task.TaskId)
		}
		for _, id := range []string{task.TaskId, "no-such-task"} {
			if err := s.StopTask(s.ctx(), id); err != nil {
				t.Errorf("StopTask(%s) on a task that is not running = %v, want nil", id, err)
			}
		}
	} else if err := s.StopTask(s.ctx(), "any"); !errors.Is(err, types.ErrUnsupported) {
		t.Errorf("StopTask without Tasks = %v, want ErrUnsupported", err)
	}
	want := 0
	if child != "" {
		want++
	}
	if task != nil {
		want++
	}
	time.Sleep(300 * time.Millisecond)
	if n := s.Count(anEnd); n != want {
		t.Errorf("%d ends of the stopped child thread and task, want %d: a stop of a target that is not running reported one", n, want)
	}
}

func (s *suite) stopIgnored() {
	s.startTurn(Text("m1", "work"))
	gone := func() bool { return true }
	if s.h.Process != nil {
		gone = s.h.Process(s.t)
	}
	s.stopTurn()
	if ended := s.wantStopped("a turn whose harness ignored the stop"); ended.Summary != nil {
		s.t.Errorf("TurnEnded after an ignored stop has summary %v, want none", ended.Summary)
	}
	s.again()
	for deadline := time.Now().Add(s.h.Timeout); !gone(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatal("the harness process is still alive after an ignored stop")
		}
	}
}

func (s *suite) partialStart() {
	if err := s.StartTurn(Text("m1", "taken"), Text("m2", "refused")); err == nil {
		s.t.Error("StartTurn of which the harness took only m1 returned nil")
	}
	s.wantUserTurn("the partly started turn")
	s.wantCompleted("the main turn")
	taken := map[string]bool{}
	for _, ev := range s.All() {
		if d, ok := ev.Data.(accepted); ok {
			taken[d.MessageId] = ev.Err == nil
		}
	}
	if want := map[string]bool{"m1": true, "m2": false}; !maps.Equal(taken, want) {
		s.t.Errorf("the harness took %v, want %v", taken, want)
	}
	s.absent(100*time.Millisecond, "an event that takes the refused message m2 into the turn", func(ev adapter.Event) bool {
		m, ok := ev.Data.(messageCreated)
		return ok && (m.GetMessage().GetId() == "m2" || m.GetMessage().GetReplyTo().GetMessageId() == "m2")
	})
}

func (s *suite) idleChild() {
	t := s.t
	if !s.h.Capabilities.ChildThreads {
		return
	}
	s.startTurn(Text("m1", "delegate"))
	child := s.Next("a child ThreadStarted", childStarted).ThreadID
	childEnded := s.Wait("the child thread's turn end", func(ev adapter.Event) bool {
		return is[turnEnded](ev) && ev.ThreadID == child
	})
	if endOf(childEnded) != "completed" {
		t.Errorf("the child's turn ended %s, want completed", endOf(childEnded))
	}
	s.wantCompleted("the main turn")
	if got := s.Thread(child); got == nil || got.Running {
		t.Errorf("the child whose run completed is %v, want one that rests", got)
	}
	if err := s.StopThread(s.ctx(), child); err != nil {
		t.Errorf("StopThread on an idle child thread = %v, want nil", err)
	}
	s.absent(300*time.Millisecond, "the end of an idle child thread", func(ev adapter.Event) bool {
		return is[threadEnded](ev) && ev.ThreadID == child
	})
}

func childStarted(ev adapter.Event) bool {
	return is[threadStarted](ev) && ev.ThreadID != types.MainThreadID
}

func (s *suite) resumeLost() {
	if _, err := s.Reopen(); !errors.Is(err, types.ErrConversationLost) {
		s.t.Errorf("Open with a conversation the harness cannot resume = %v, want ErrConversationLost", err)
	}
}

// openFails has a harness go on with a conversation, begin something and exit before it is open.
func (s *suite) openFails() {
	_, err := s.Reopen()
	var failed *types.TurnError
	if !errors.As(err, &failed) || !exited(*failed) {
		s.t.Errorf("Open of a harness that exits = %v, want harness_failed saying the process ended with status %d and what it said last", err, ExitStatus)
	}
	begun, open := running(s.All())
	if begun == 0 && s.h.Capabilities.HarnessTurns {
		s.t.Error("the harness began nothing")
	}
	if len(open) > 0 {
		s.t.Errorf("still running after Open has failed: %v", open)
	}
}

func (s *suite) reopen() {
	t := s.t
	s.startTurn(Text("m1", "again"))
	s.wantCompleted("the main turn")
	for _, ev := range s.All() {
		if onMain[threadStarted](ev) && ev.Data.(threadStarted).GetHarnessSessionId() != SessionID {
			t.Errorf("the reopened conversation reported a new one: %v", ev.Data)
		}
	}
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// CompactMessage asks for a compaction.
func CompactMessage(id string) adapter.Message {
	return adapter.Message{Message: &corev1.Message{Id: id, Kind: string(types.KindUserCompact)}}
}

func (s *suite) startCompact() {
	s.t.Helper()
	if err := s.Compact(CompactMessage("c1")); err != nil {
		s.t.Fatalf("Compact: %v", err)
	}
	s.wantUserTurn("the turn Compact started")
}

func (s *suite) compact() {
	t := s.t
	s.startCompact()
	s.wantCompleted("the compaction's turn")
	inside := false
	var found []adapter.Event
	for _, ev := range s.All() {
		switch {
		case onMain[turnStarted](ev):
			inside = true
		case onMain[turnEnded](ev):
			inside = false
		case is[compacted](ev):
			if !inside {
				t.Errorf("ContextCompacted %v outside the compaction's turn", ev.Data)
			}
			found = append(found, ev)
		}
	}
	if len(found) != 1 || !onMain[compacted](found[0]) || found[0].Data.(compacted).Trigger != string(types.CompactManual) {
		t.Errorf("the compaction's turn reports %v, want one manual ContextCompacted on the main thread", found)
	}
}

func (s *suite) compactEmpty() {
	t := s.t
	s.startCompact()
	_, failed := s.wantFailed("a compaction with nothing to compact")
	if failed.Type != types.ErrorHarnessFailed || failed.Message == "" {
		t.Errorf("a compaction with nothing to compact failed with %+v, want harness_failed with the harness's error", failed)
	}
	if n := s.Count(is[compacted]); n > 0 {
		t.Errorf("a compaction with nothing to compact reports %d", n)
	}
}

func (s *suite) compactStop() {
	s.startCompact()
	s.stopTurn()
	s.wantStopped("the compaction's turn after StopTurn")
}
