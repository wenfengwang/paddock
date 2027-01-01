// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"slices"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func partialIDs(e *env) map[string]string {
	ids := map[string]string{}
	for _, f := range e.gw.Live() {
		if p := f.GetPartial(); p != nil {
			ids[p.GetData().GetText()] = p.GetData().GetMessageId()
		}
	}
	return ids
}

type cutText struct {
	id, kind, text string
	modelMessage   *string
	index          *int64
}

// wantCut checks the texts that ev cut off: messages of its thread, its turn and its time, which stand right before it.
func (e *env) wantCut(ev *linkv1.Event, state string, want ...cutText) {
	e.t.Helper()
	log := e.gw.Log()
	at := slices.IndexFunc(log, func(l fakegateway.Logged) bool { return l.Event.GetId() == ev.GetId() })
	var got []*linkv1.Event
	for i := at - 1; i >= 0 && log[i].Event.GetData().GetMessageCreated().GetState() == state; i-- {
		got = append(got, log[i].Event)
	}
	if len(got) != len(want) {
		e.t.Fatalf("%s texts %v, want %v", state, got, want)
	}
	for _, w := range want {
		m := &corev1.Message{Id: w.id, Kind: w.kind, Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: w.text}}}
		if w.kind == "assistant.reason" {
			m.Content = &corev1.Message_Text{Text: &corev1.TextContent{Text: w.text}}
		}
		data := &corev1.MessageCreatedData{State: state, Message: m, ModelMessageId: w.modelMessage, BlockIndex: w.index}
		i := slices.IndexFunc(got, func(c *linkv1.Event) bool { return proto.Equal(c.GetData().GetMessageCreated(), data) })
		if w.id == "" || i < 0 || got[i].GetThreadId() != ev.GetThreadId() || got[i].GetTurnId() != ev.GetTurnId() || got[i].GetOccurredAt() != ev.GetOccurredAt() ||
			got[i].GetActor().GetKind() != "agent" || !sameAppend(e.gw.Frames(), got[i].GetId(), ev.GetId()) {
			e.t.Fatalf("%s texts %v, want %v before %v", state, got, want, ev)
		}
	}
}

func (e *env) wantUnfinished(end *linkv1.Event) {
	e.t.Helper()
	ids := partialIDs(e)
	e.wantCut(end, "unfinished", cutText{id: ids["Hel"], kind: "assistant.text", text: "Hel"}, cutText{id: ids["hmm"], kind: "assistant.reason", text: "hmm"})
}

func emitOpenStreams(e *env, a *fakeadapter.Adapter) {
	a.Emit(
		on(types.MainThreadID, &corev1.MessagePartialData{MessageId: "t1", Kind: "assistant.text", Text: "Hel"}),
		on(types.MainThreadID, &corev1.MessagePartialData{MessageId: "r1", Kind: "assistant.reason", Text: "hmm"}),
	)
	e.gw.Wait(func() bool { return len(partialIDs(e)) == 2 })
}

func TestRetryRetiresOpenStreams(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	emitOpenStreams(e, a)
	ids := partialIDs(e)
	timers := e.clk.Pending()
	delta := func(text string) adapter.Event {
		return on("main", &corev1.MessagePartialData{MessageId: "t1", Kind: "assistant.text", Text: text})
	}
	a.Emit(delta("lo"), on("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Retrying: true}))
	e.settle()
	if e.clk.Pending() != timers {
		t.Error("the retry left a partial flush scheduled")
	}
	e.wantCut(findEvent(e, "session.error.raised", "main"), "superseded",
		cutText{id: ids["Hel"], kind: "assistant.text", text: "Hello"},
		cutText{id: ids["hmm"], kind: "assistant.reason", text: "hmm"})

	e.clk.Advance(PartialInterval)
	a.Emit(delta("answer"), finished("main", fakeadapter.Text("t1", "answer")), turnEnded(types.OutcomeCompleted))
	e.settle()
	id := partialIDs(e)["answer"]
	if len(e.gw.Live()) != 3 || id == "" || id == ids["Hel"] || id == ids["hmm"] {
		t.Fatalf("partials after retry: %v", e.gw.Live())
	}
	if m := findEvent(e, "message.created", "main").GetData().GetMessageCreated(); m.GetMessage().GetId() != id || m.GetState() != "complete" {
		t.Fatalf("completed message %v, want id %s", m, id)
	}
	e.wantCut(lastMainEnd(e), "unfinished")
}

func TestModelMessageStreamsAcrossRetryAndInterrupt(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	delta := func(thread, text string, id *string, index *int64) adapter.Event {
		return on(thread, &corev1.MessagePartialData{MessageId: "same", Kind: "assistant.reason", Text: text, ModelMessageId: id, BlockIndex: index})
	}
	a.Emit(on("sub", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("sub", &corev1.SessionTurnStartedData{}),
		delta("main", "old", ptr("m1"), ptr(int64(0))), delta("sub", "other", nil, ptr(int64(3))),
		delta("main", "...", nil, nil), on("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Retrying: true}),
		delta("main", "new", ptr("m2"), nil), delta("main", "...", nil, ptr(int64(5))),
		over("sub", types.OutcomeStopped))
	e.settle()
	ids := partialIDs(e)
	if len(ids) != 3 || ids["old"] == ids["new"] {
		t.Fatalf("live snapshots %v", e.gw.Live())
	}
	e.wantCut(findEvent(e, "session.error.raised", "main"), "superseded",
		cutText{id: ids["old"], kind: "assistant.reason", text: "old...", modelMessage: ptr("m1"), index: ptr(int64(0))})
	e.wantCut(findEvent(e, "session.turn.ended", "sub"), "unfinished",
		cutText{id: ids["other"], kind: "assistant.reason", text: "other", index: ptr(int64(3))})
	e.d.Restart()
	e.gw.WaitLog("ses_1", "session.turn.ended main interrupted daemon_restart summary=null")
	e.wantCut(lastMainEnd(e), "unfinished",
		cutText{id: ids["new"], kind: "assistant.reason", text: "new...", modelMessage: ptr("m2"), index: ptr(int64(5))})
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
}

func TestRetryOnlySupersedesItsThreadsCurrentAttempt(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	for _, thread := range []string{"left", "right"} {
		a.Emit(on(thread, &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: ptr("main")}), on(thread, &corev1.SessionTurnStartedData{}))
	}
	delta := func(text string) adapter.Event {
		return on("left", &corev1.MessagePartialData{MessageId: text, Kind: "assistant.text", Text: text})
	}
	retry := func() adapter.Event {
		return on("left", &corev1.SessionErrorRaisedData{Type: "model_unavailable", Retrying: true})
	}
	a.Emit(delta("done"), finished("left", fakeadapter.Text("done", "done")),
		on("right", &corev1.MessagePartialData{MessageId: "other", Kind: "assistant.text", Text: "sibling"}),
		delta("first"), retry(), delta("second"), retry(),
		delta("stopped"), on("left", &corev1.SessionErrorRaisedData{Type: "harness_failed"}),
		over("left", types.OutcomeStopped),
		over("right", types.OutcomeStopped), turnEnded(types.OutcomeCompleted))
	e.settle()
	ids := partialIDs(e)
	stream := func(text string) cutText {
		return cutText{id: ids[text], kind: "assistant.text", text: text}
	}
	var raised []*linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "session.error.raised" && l.Event.GetThreadId() == "left" {
			raised = append(raised, l.Event)
		}
	}
	if len(raised) != 3 {
		t.Fatalf("errors %v", raised)
	}
	e.wantCut(raised[0], "superseded", stream("first"))
	e.wantCut(raised[1], "superseded", stream("second"))
	e.wantCut(raised[2], "superseded")
	e.wantCut(findEvent(e, "session.turn.ended", "left"), "unfinished", stream("stopped"))
	e.wantCut(findEvent(e, "session.turn.ended", "right"), "unfinished", stream("sibling"))
}

func TestRetryKeepsToolProgressAndAnswers(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	for _, id := range []string{"done", "running"} {
		a.Emit(finished("main", message(types.KindAssistantToolCall, id, `{"tool":"shell","rawName":"Bash","input":{}}`)))
	}
	a.Emit(finished("main", message(types.KindAssistantToolResult, "", `{"tool":"shell","output":"ok","isError":false}`, "done")),
		on("main", &corev1.MessageProgressData{CallId: "running", Text: "one"}),
		on("main", &corev1.MessageProgressData{CallId: "running", Text: " two"}),
		on("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Retrying: true}),
		on("main", &corev1.MessageProgressData{CallId: "done", Text: "late"}))
	e.settle()
	e.clk.Advance(PartialInterval)
	a.Emit(turnEnded(types.OutcomeStopped))
	e.settle()
	if live := e.gw.Live(); len(live) != 2 || live[1].GetProgress().GetData().GetText() != "one two" {
		t.Fatalf("progress across retry: %v", live)
	}
}

func TestTurnEndRecordsUnfinishedStreams(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	emitOpenStreams(e, a)
	a.Emit(on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "stopped"}))
	e.gw.Wait(func() bool { return lastMainEnd(e) != nil })
	e.wantUnfinished(lastMainEnd(e))

	m := e.gw.UserText("ses_1", "again")
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	first := lastMainEnd(e)
	a.Emit(textMessage(types.MainThreadID, "done"), turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool { return lastMainEnd(e) != first })
	e.wantCut(lastMainEnd(e), "unfinished")
}

func TestInterruptedEndRecordsUnfinishedStreams(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	emitOpenStreams(e, a)
	e.d.Restart()
	e.gw.WaitLog("ses_1", "session.turn.ended main interrupted daemon_restart summary=null")
	e.wantUnfinished(lastMainEnd(e))
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
}
