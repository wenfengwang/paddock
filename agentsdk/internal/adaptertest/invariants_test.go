// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func on(thread string, data proto.Message) adapter.Event {
	return adapter.Event{ThreadID: thread, Data: data}
}

func failed(kind types.ErrorType, message string) adapter.Event {
	end := ended("failed")
	end.Error = adapter.Failed(&types.TurnError{Type: kind, Message: message})
	return on("main", end)
}

func conversation() adapter.Event {
	return on("main", threadStarted(&corev1.SessionThreadStartedData{Kind: "main", HarnessSessionId: proto.String("s")}))
}

func started(origin string) turnStarted {
	return &corev1.SessionTurnStartedData{Origin: proto.String(origin)}
}

func ended(outcome string) turnEnded { return &corev1.SessionTurnEndedData{Outcome: outcome} }

func piece(id, text string) *corev1.MessagePartialData {
	return &corev1.MessagePartialData{MessageId: id, Kind: "assistant.text", Text: text}
}

func said(id, text string) messageCreated {
	return &corev1.MessageCreatedData{Message: &corev1.Message{Id: id, Kind: "assistant.text",
		Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: text}}}}
}

func block[T interface {
	*corev1.MessagePartialData | messageCreated
}](data T, id *string, index *int64) T {
	switch e := any(data).(type) {
	case *corev1.MessagePartialData:
		e.ModelMessageId, e.BlockIndex = id, index
	case messageCreated:
		e.ModelMessageId, e.BlockIndex = id, index
	}
	return data
}

func wantProblems(t *testing.T, events []adapter.Event, resumed bool, wants ...string) {
	t.Helper()
	problems := strings.Join(CheckEvents(events, types.Capabilities{}, resumed, -1), "\n")
	for _, want := range wants {
		if !strings.Contains(problems, want) {
			t.Errorf("CheckEvents missed %q; it found:\n%s", want, problems)
		}
	}
}

func TestCheckEventsFindsBrokenStreams(t *testing.T) {
	other := block(said("under_another_id", "whole"), proto.String("m1"), proto.Int64(0))
	events := []adapter.Event{
		conversation(),
		on("main", piece("k", "a")),
		on("main", started("user")),
		on("main", piece("k", "b")),
		on("main", said("k", "abc")),
		on("main", piece("k", "late")),
		on("main", block(piece("x", "who"), proto.String("m1"), proto.Int64(0))),
		on("main", other),
		on("main", &corev1.SessionTaskStartedData{TaskId: "t", Kind: "shell"}),
		on("main", ended("stopped")),
		failed(types.ErrorHarnessFailed, "x"),
		on("main", started("user")),
		on("main", ended("completed")),
		on("main", started("user")),
		failed("interrupted", ""),
		on("main", started("user")),
		on("main", ended("failed")),
		on("main", started("user")),
		on("main", ended("interrupted")),
		on("main", &corev1.SessionThreadEndedData{Outcome: "interrupted"}),
	}
	wantProblems(t, events, false,
		"MessagePartial on thread \"main\" outside an open turn",
		"add up to \"ab\", but its message says \"abc\"",
		"stream \"k\" after the message that completed it",
		"\"under_another_id\" completes stream \"x\" under another id",
		"TaskStarted without the Tasks capability",
		"StopTurn was not called",
		"TurnFailed on thread \"main\" without an open turn",
		"TurnFailed with error type \"interrupted\"",
		"TurnFailed with message \"\"",
		"a turn failed without an error",
		"which only the daemon says",
		"outcome \"interrupted\"",
	)
}

func TestCheckEventsRejectsBadModelMessages(t *testing.T) {
	id, zero := proto.String("m1"), proto.Int64(0)
	stop := on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "stop"})
	plan := &corev1.MessageCreatedData{Message: &corev1.Message{Id: "p", Kind: "assistant.plan", Content: &corev1.Message_Plan{Plan: &corev1.PlanContent{}}}}
	events := []adapter.Event{
		on("main", started("user")),
		on("main", block(piece("bad", ""), proto.String(""), proto.Int64(-1))),
		on("main", block(piece("k", "he"), id, zero)),
		on("main", block(piece("k", "llo"), id, proto.Int64(1))),
		on("main", block(said("k", "hello"), nil, zero)),
		on("main", block(plan, id, nil)),
		stop, stop,
		on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1"}),
		on("main", ended("completed")), stop, on("main", &corev1.SessionRunEndedData{}),
		on("main", started("user")), stop,
		failed(types.ErrorHarnessFailed, "failed"),
	}
	wantProblems(t, events, true,
		"empty model message id", "negative block index", `stream "k" changed model block`,
		`"k" completes its stream with a different model block`, "assistant.plan has a model block",
		"stopped twice", "empty stop reason",
		`ModelMessageStopped on thread "main" outside an open turn`, `no block of model message "m1"`,
		"RunEnded outside the main thread's open turn",
	)
}

func TestCheckEventsRejectsWhatTheLogCannotHold(t *testing.T) {
	wrong := said("m1", "a")
	wrong.Message.Kind = "assistant.reason"
	badText := said("m2", "a\xff")
	mine := ended("completed")
	mine.Reason = proto.String("harness_failed")
	events := []adapter.Event{
		conversation(),
		on("main", &corev1.SessionTurnStartedData{Origin: proto.String("user"), Triggers: []*corev1.Trigger{{Kind: "agent", Outcome: "completed"}}}),
		on("main", wrong), on("main", badText), on("main", mine),
		on("main", &corev1.SessionContextCompactedData{}),
		on("main", &corev1.MessageCancelledData{Reason: "stopped"}),
	}
	wantProblems(t, events, false,
		`TurnStarted with kind "agent", want one of thread|task`,
		`MessageCreated "m1" of kind "assistant.reason" has the content`,
		"MessageCreated cannot be sent",
		"TurnEnded with reason set, which only the daemon fills",
		`ContextCompacted with trigger "", want one of auto|manual`,
		"MessageCancelled is nothing that a harness reports",
	)
}

func TestCheckEventsAcceptsAGoodTurn(t *testing.T) {
	id, zero := proto.String("m1"), proto.Int64(0)
	stopped := on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "stop"})
	events := []adapter.Event{
		conversation(),
		on("main", started("user")),
		on("main", block(piece("k", "he"), id, zero)),
		on("main", block(piece("k", "llo"), id, zero)),
		stopped,
		on("a1", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: proto.String("main")}),
		on("a1", &corev1.SessionTurnStartedData{}),
		on("a1", block(&corev1.MessageCreatedData{Message: &corev1.Message{Id: "call", Kind: "assistant.tool_call",
			Content: &corev1.Message_ToolCall{ToolCall: &corev1.ToolCallContent{Tool: "shell"}}}}, id, nil)),
		on("a1", block(&corev1.MessageCreatedData{Message: &corev1.Message{Id: "native-result", Kind: "assistant.tool_result", ReplyTo: adapter.Call(proto.String("call")),
			Content: &corev1.Message_ToolResult{ToolResult: &corev1.ToolResultContent{Tool: "shell"}}}}, id, proto.Int64(3))),
		on("a1", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "tool_use"}),
		on("main", block(said("k", "hello"), id, zero)),
		on("main", ended("completed")),
		on("a1", &corev1.SessionTaskStartedData{TaskId: "t1", Kind: "shell"}),
		on("a1", ended("stopped")),
		on("a1", &corev1.SessionThreadEndedData{Outcome: "stopped"}),
		on("a1", &corev1.SessionTaskStartedData{TaskId: "t2", Kind: "shell"}),
		on("a1", &corev1.SessionTaskEndedData{TaskId: "t1", Outcome: "completed"}),
		on("a1", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: proto.String("main")}),
		on("main", started("user")),
		on("main", ended("stopped")),
		on("main", started("user")),
		failed(types.ErrorHarnessFailed, "Codex ended: exit status 1"),
	}
	if problems := CheckEvents(events, types.Capabilities{ChildThreads: true, Tasks: true}, false, 19); len(problems) > 0 {
		t.Errorf("CheckEvents found problems in a good turn:\n%s", strings.Join(problems, "\n"))
	}
}

func TestCheckEventsOrdersTheMainThreadStartedBeforeTurns(t *testing.T) {
	good := []adapter.Event{
		on("main", &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{Model: proto.String("m")}}),
		on("main", started("user")),
		failed(types.ErrorHarnessFailed, "Pi ended: exit status 1"),
		conversation(),
		on("main", started("user")),
		on("main", ended("completed")),
	}
	if problems := CheckEvents(good, types.Capabilities{}, false, -1); len(problems) > 0 {
		t.Errorf("CheckEvents refused a HarnessChanged and an empty turn before the conversation:\n%s", strings.Join(problems, "\n"))
	}
	bad := []adapter.Event{
		on("main", started("user")),
		on("main", said("m", "hi")),
		conversation(),
		on("main", ended("completed")),
	}
	wantProblems(t, bad, false, "MessageCreated comes before the main thread's ThreadStarted")
}
