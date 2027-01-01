// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.paddockai.dev/agentsdk/adapter"
	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type stream struct {
	thread         string
	kind           string
	modelMessageID *string
	blockIndex     *int64
	text           strings.Builder
	done           bool
}

func (s *stream) sameBlock(id *string, index *int64) bool {
	return deref(id) == deref(s.modelMessageID) && deref(index) == deref(s.blockIndex)
}

type modelMessages map[string]bool

func (messages modelMessages) block(fail func(int, string, ...any), i int, kind string, id *string, index *int64) {
	if id == nil && index == nil {
		return
	}
	switch types.Kind(kind) {
	case types.KindAssistantText, types.KindAssistantReason, types.KindAssistantToolCall, types.KindAssistantToolResult:
	default:
		fail(i, "%s has a model block", kind)
		return
	}
	if index != nil && *index < 0 {
		fail(i, "negative block index %d", *index)
	}
	if id == nil || messages == nil {
		return
	}
	if strings.TrimSpace(*id) == "" {
		fail(i, "empty model message id")
	} else if _, ok := messages[*id]; !ok {
		messages[*id] = false
	}
}

// name is what an event is called in a problem, such as TurnEnded.
func name(ev adapter.Event) string {
	n := strings.TrimSuffix(string(ev.Data.ProtoReflect().Descriptor().Name()), "Data")
	return strings.TrimPrefix(n, "Session")
}

func CheckEvents(events []adapter.Event, caps types.Capabilities, resumed bool, stoppedAt int) []string {
	var problems []string
	fail := func(i int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("event %d: ", i)+fmt.Sprintf(format, args...))
	}
	openTurn := map[string]modelMessages{}
	threads := map[string]bool{}
	ended := map[string]bool{}
	tasks := map[string]bool{}
	tasksEnded := map[string]bool{}
	streams := map[string]*stream{}
	planIDs := map[string]bool{}
	taken := map[string]bool{}
	mainStarted := false

	for i, ev := range events {
		thread, what := ev.ThreadID, name(ev)
		main := thread == types.MainThreadID
		models := openTurn[thread]
		if thread == "" {
			fail(i, "%s names no thread", what)
			continue
		}
		checkValues(ev.Data.ProtoReflect(), func(field, problem string) { fail(i, "%s with %s %s", what, field, problem) })
		if _, err := proto.Marshal(ev.Data); err != nil {
			fail(i, "%s cannot be sent: %v", what, err)
		}
		started, _ := ev.Data.(*corev1.SessionThreadStartedData)
		switch ev.Data.(type) {
		case *corev1.SessionThreadStartedData, *corev1.SessionTaskStartedData, *corev1.SessionTaskEndedData:
		default:
			if ended[thread] {
				fail(i, "%s on thread %q after its ThreadEnded", what, thread)
			}
		}
		if !mainStarted && !resumed {
			switch ev.Data.(type) {
			case *corev1.MessageCreatedData, *corev1.MessagePartialData, *corev1.SessionModelMessageStoppedData, *corev1.MessageProgressData,
				*corev1.SessionQuestionAskedData, *corev1.SessionTaskStartedData, *corev1.SessionTaskEndedData:
				fail(i, "%s comes before the main thread's ThreadStarted", what)
			case *corev1.SessionThreadStartedData:
				if !main {
					fail(i, "child ThreadStarted %q comes before the main thread's ThreadStarted", thread)
				}
			}
		}
		if !main && !threads[thread] && started == nil {
			fail(i, "%s on thread %q, which no ThreadStarted reported", what, thread)
		}
		switch e := ev.Data.(type) {
		case *corev1.SessionThreadStartedData:
			if main {
				mainStarted = true
				if e.Kind != string(types.ThreadMain) || e.HarnessSessionId == nil || e.ParentThreadId != nil || e.SpawnedBy != nil {
					fail(i, "the main thread's ThreadStarted needs kind main and a harness session id, and no parent or spawning call: %v", e)
				}
				continue
			}
			if !caps.ChildThreads {
				fail(i, "child ThreadStarted %q without the ChildThreads capability", thread)
			}
			if threads[thread] && !ended[thread] {
				fail(i, "thread %q started twice", thread)
			}
			threads[thread], ended[thread] = true, false
			if e.Kind == string(types.ThreadMain) || e.HarnessSessionId != nil || e.ParentThreadId == nil {
				fail(i, "child ThreadStarted %q needs a child kind and a parent, and no harness session id: %v", thread, e)
			}
		case *corev1.SessionThreadEndedData:
			if main {
				fail(i, "the main thread ended")
			}
			ended[thread] = true
		case *corev1.SessionTurnStartedData:
			if models != nil {
				fail(i, "TurnStarted on thread %q while its turn is open", thread)
			}
			openTurn[thread] = modelMessages{}
			switch {
			case !main:
				if e.Origin != nil || len(e.Triggers) > 0 {
					fail(i, "child-thread TurnStarted with origin %q and %d triggers", e.GetOrigin(), len(e.Triggers))
				}
			case e.Origin == nil:
				fail(i, "main-thread TurnStarted without an origin")
			case e.GetOrigin() == string(types.OriginHarness) && !caps.HarnessTurns:
				fail(i, "a harness-origin turn without the HarnessTurns capability")
			case e.GetOrigin() != string(types.OriginHarness) && len(e.Triggers) > 0:
				fail(i, "triggers on a %s-origin turn", e.GetOrigin())
			case e.Via != nil:
				fail(i, "Via on a main-thread turn")
			}
		case *corev1.SessionTurnEndedData:
			if models == nil {
				fail(i, "%s on thread %q without an open turn", outcome(e), thread)
			}
			delete(openTurn, thread)
			switch types.Outcome(e.Outcome) {
			case types.OutcomeStopped:
				if main && (stoppedAt < 0 || i < stoppedAt) {
					fail(i, "the main thread's turn ended stopped, but StopTurn was not called")
				}
			case types.OutcomeInterrupted:
				fail(i, "a turn ended interrupted, which only the daemon says")
			case types.OutcomeFailed:
				checkTurnError(fail, i, e.Error)
			}
			if e.Error != nil && e.Outcome != string(types.OutcomeFailed) {
				fail(i, "a turn that ended %s has the error %v", e.Outcome, e.Error)
			}
			for key, s := range streams {
				if s.thread == thread && !s.done {
					delete(streams, key)
				}
			}
		case *corev1.MessageCreatedData:
			m := e.GetMessage()
			if models == nil {
				fail(i, "MessageCreated %q on thread %q outside an open turn", m.GetId(), thread)
			}
			if m.GetId() == "" {
				fail(i, "MessageCreated without a message id")
			}
			if !fits(m) {
				fail(i, "MessageCreated %q of kind %q has the content %v", m.GetId(), m.GetKind(), m)
			}
			models.block(fail, i, m.GetKind(), e.ModelMessageId, e.BlockIndex)
			checkStreamEnd(fail, i, streams, thread, e)
			if m.GetPlan() != nil {
				if planIDs[m.GetId()] {
					fail(i, "two assistant.plan messages share the id %q", m.GetId())
				}
				planIDs[m.GetId()] = true
			}
		case *corev1.MessagePartialData:
			if models == nil {
				fail(i, "MessagePartial on thread %q outside an open turn", thread)
			}
			models.block(fail, i, e.Kind, e.ModelMessageId, e.BlockIndex)
			s := streams[e.MessageId]
			if s == nil {
				s = &stream{thread: thread, kind: e.Kind, modelMessageID: e.ModelMessageId, blockIndex: e.BlockIndex}
				streams[e.MessageId] = s
			} else if !s.sameBlock(e.ModelMessageId, e.BlockIndex) {
				fail(i, "stream %q changed model block", e.MessageId)
			}
			if s.done {
				fail(i, "MessagePartial of stream %q after the message that completed it", e.MessageId)
			}
			if s.thread != thread || s.kind != e.Kind {
				fail(i, "stream %q changed thread or kind", e.MessageId)
			}
			s.text.WriteString(e.Text)
		case *corev1.SessionModelMessageStoppedData:
			if models == nil {
				fail(i, "ModelMessageStopped on thread %q outside an open turn", thread)
				continue
			}
			stopped, ok := models[e.ModelMessageId]
			if !ok {
				fail(i, "no block of model message %q reported on thread %q before its stop", e.ModelMessageId, thread)
				continue
			}
			if stopped {
				fail(i, "model message %q stopped twice", e.ModelMessageId)
			}
			if strings.TrimSpace(e.StopReason) == "" {
				fail(i, "empty stop reason for model message %q", e.ModelMessageId)
			}
			models[e.ModelMessageId] = true
		case *corev1.SessionRunEndedData:
			if models == nil || !main {
				fail(i, "RunEnded outside the main thread's open turn")
			}
		case *corev1.MessageProgressData:
			if models == nil {
				fail(i, "MessageProgress on thread %q outside an open turn", thread)
			}
		case *corev1.SessionTaskStartedData:
			if !caps.Tasks {
				fail(i, "TaskStarted without the Tasks capability")
			}
			if tasks[e.TaskId] {
				fail(i, "task %q started twice", e.TaskId)
			}
			tasks[e.TaskId] = true
		case *corev1.SessionTaskEndedData:
			if !caps.Tasks {
				fail(i, "TaskEnded without the Tasks capability")
			}
			if !tasks[e.TaskId] || tasksEnded[e.TaskId] {
				fail(i, "TaskEnded %q without a running task", e.TaskId)
			}
			tasksEnded[e.TaskId] = true
		case *corev1.SessionQuestionAskedData:
			if models == nil {
				fail(i, "QuestionAsked %q on thread %q outside an open turn", ev.Request, thread)
			}
			if ev.Request == "" {
				fail(i, "QuestionAsked without a request id")
			}
			if err := checkQuestions(e.Questions); err != nil {
				fail(i, "QuestionAsked %q: %v", ev.Request, err)
			}
		case *corev1.MessageAcceptedData:
			if ev.Err == nil && models == nil {
				fail(i, "message %q was taken by no turn", e.MessageId)
			}
			if taken[e.MessageId] {
				fail(i, "message %q has an answer after it was taken", e.MessageId)
			}
			taken[e.MessageId] = ev.Err == nil
		case *corev1.SessionErrorRaisedData, *corev1.SessionContextCompactedData, *corev1.SessionHarnessChangedData, *corev1.SessionHarnessEmittedData:
		default:
			fail(i, "%s is nothing that a harness reports", what)
		}
	}
	return problems
}

func outcome(e *corev1.SessionTurnEndedData) string {
	if e.Outcome == string(types.OutcomeFailed) {
		return "TurnFailed"
	}
	return "TurnEnded"
}

// daemons are the fields that an adapter leaves to the daemon.
var daemons = []protoreflect.FullName{"paddock.core.v1.SessionTurnStartedData.continues", "paddock.core.v1.SessionTurnEndedData.reason",
	"paddock.core.v1.MessageCreatedData.state", "paddock.core.v1.MessageRef.turn_id", "paddock.core.v1.Message.metadata"}

// checkValues reports each field that has a value the log does not list for it, and each one that only the daemon fills.
func checkValues(m protoreflect.Message, fail func(field, problem string)) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if slices.Contains(daemons, fd.FullName()) {
			fail(string(fd.Name()), "set, which only the daemon fills")
		}
		switch {
		case fd.Kind() != protoreflect.MessageKind || fd.IsMap():
		case fd.IsList():
			for i := range v.List().Len() {
				checkValues(v.List().Get(i).Message(), fail)
			}
		default:
			checkValues(v.Message(), fail)
		}
		return true
	})
	for i := range m.Descriptor().Fields().Len() {
		fd := m.Descriptor().Fields().Get(i)
		values := proto.GetExtension(fd.Options(), optionspb.E_Values).(string)
		if values == "" || fd.HasPresence() && !m.Has(fd) || slices.Contains(daemons, fd.FullName()) {
			continue
		}
		if v := m.Get(fd).String(); !slices.Contains(strings.Split(values, "|"), v) {
			fail(string(fd.Name()), fmt.Sprintf("%q, want one of %s", v, values))
		}
	}
}

func checkTurnError(fail func(int, string, ...any), i int, e *corev1.HarnessError) {
	if e == nil {
		fail(i, "a turn failed without an error")
		return
	}
	switch types.ErrorType(e.Type) {
	case types.ErrorModelUnavailable, types.ErrorRateLimited, types.ErrorAuthFailed, types.ErrorContextTooLong, types.ErrorHarnessFailed:
	default:
		fail(i, "TurnFailed with error type %q", e.Type)
	}
	if strings.TrimSpace(e.Message) == "" || !utf8.ValidString(e.Message) {
		fail(i, "TurnFailed with message %q: it says what went wrong, in valid UTF-8", e.Message)
	}
}

func textOf(m *corev1.Message) string {
	if t := m.GetAssistantText(); t != nil {
		return t.Text
	}
	return m.GetText().GetText()
}

// checkStreamEnd: a text that was streamed is finished under the id of its pieces.
func checkStreamEnd(fail func(int, string, ...any), i int, streams map[string]*stream, thread string, e *corev1.MessageCreatedData) {
	msg := e.GetMessage()
	id, text := msg.GetId(), textOf(msg)
	s := streams[id]
	if s == nil {
		for other, s := range streams {
			if !s.done && s.thread == thread && s.kind == msg.GetKind() && (s.text.String() == text || e.ModelMessageId != nil && e.BlockIndex != nil && s.sameBlock(e.ModelMessageId, e.BlockIndex)) {
				fail(i, "MessageCreated %q completes stream %q under another id", id, other)
			}
		}
		return
	}
	switch {
	case s.done:
		fail(i, "stream %q completed twice", id)
		return
	case s.thread != thread:
		fail(i, "MessageCreated on thread %q completes stream %q of thread %q", thread, id, s.thread)
	}
	s.done = true
	if !s.sameBlock(e.ModelMessageId, e.BlockIndex) {
		fail(i, "MessageCreated %q completes its stream with a different model block", id)
	}
	if msg.GetKind() != s.kind {
		fail(i, "MessageCreated of kind %q completes a %q stream", msg.GetKind(), s.kind)
	}
	if text != s.text.String() {
		fail(i, "the pieces of stream %q add up to %q, but its message says %q", id, s.text.String(), text)
	}
}

func fits(m *corev1.Message) bool {
	var kind types.Kind
	switch m.GetContent().(type) {
	case *corev1.Message_AssistantText:
		kind = types.KindAssistantText
	case *corev1.Message_Text:
		kind = types.KindAssistantReason
	case *corev1.Message_ToolCall:
		kind = types.KindAssistantToolCall
	case *corev1.Message_ToolResult:
		kind = types.KindAssistantToolResult
	case *corev1.Message_Plan:
		kind = types.KindAssistantPlan
	}
	return kind != "" && m.GetKind() == string(kind)
}

func checkQuestions(qs []*corev1.Question) error {
	if len(qs) == 0 {
		return errors.New("no question")
	}
	ids := map[string]bool{}
	for _, q := range qs {
		if q.Id == "" || ids[q.Id] {
			return fmt.Errorf("a question with an empty or repeated id %q", q.Id)
		}
		ids[q.Id] = true
		if q.Prompt == "" {
			return fmt.Errorf("question %q has no prompt", q.Id)
		}
		if len(q.Options) == 0 && !q.FreeText {
			return fmt.Errorf("question %q can be answered neither with an option nor with text", q.Id)
		}
		opts := map[string]bool{}
		for _, o := range q.Options {
			if o.Id == "" || opts[o.Id] {
				return fmt.Errorf("question %q has an option with an empty or repeated id %q", q.Id, o.Id)
			}
			opts[o.Id] = true
		}
	}
	return nil
}
