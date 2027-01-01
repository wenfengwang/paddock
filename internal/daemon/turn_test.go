// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m := e.open("ses_1")
	if a.Harness != "claude-code" || a.Opts.SystemPrompt != "be brief" || a.Opts.Conversation != nil {
		t.Fatalf("open options %+v", a.Opts)
	}
	if a.Launch.WorkDir != "/workspace" || a.Launch.Home != filepath.Join(e.homeRoot, "ses_1") {
		t.Fatalf("launch %+v", a.Launch)
	}
	c.Return(nil)
	key := "s1"
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser),
		on("main", &corev1.MessagePartialData{MessageId: key, Kind: "assistant.text", Text: "Hel"}),
		on("main", &corev1.MessagePartialData{MessageId: key, Kind: "assistant.text", Text: "lo"}))
	a.Emit(finished("main", fakeadapter.Text(key, "Hello")), on("main", &corev1.SessionTurnEndedData{Outcome: "completed", Summary: &corev1.TurnStats{Usage: &corev1.Usage{InputTokens: 3}}}))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"session.thread.started main",
		"session.turn.started main origin=user",
		"message.accepted main "+m,
		"message.created main assistant.text",
		"session.turn.ended main completed",
	)
	log := e.gw.Log()
	var started, accepted *linkv1.Event
	var created *linkv1.Event
	for _, l := range log {
		switch l.Type() {
		case "session.turn.started":
			started = l.Event
		case "message.accepted":
			accepted = l.Event
		case "message.created":
			created = l.Event
		}
	}
	if accepted.GetTurnId() != started.GetTurnId() || started.GetActor().GetKind() != "user" || started.GetCause() == "" {
		t.Fatalf("turn start %v, accepted %v", started, accepted)
	}
	if !sameAppend(e.gw.Frames(), started.GetId(), accepted.GetId()) {
		t.Fatal("the accepted message is not in the turn start's Append")
	}
	partial := e.gw.Live()[0].GetPartial()
	if partial.GetData().GetMessageId() != created.GetData().GetMessageCreated().GetMessage().GetId() {
		t.Fatalf("partial id %s, created id %s", partial.GetData().GetMessageId(), created.GetData().GetMessageCreated().GetMessage().GetId())
	}
	if partial.GetTurnId() != started.GetTurnId() || partial.GetData().GetText() != "Hel" {
		t.Fatalf("partial %v", partial)
	}
	if mt := e.gw.MainTurn("ses_1"); mt.GetEnd().GetOutcome() != "completed" {
		t.Fatalf("main turn %v", mt)
	}
}

func sameAppend(frames []*linkv1.DaemonFrame, ids ...string) bool {
	for _, f := range frames {
		var in []string
		for _, ev := range f.GetAppend().GetEvents() {
			in = append(in, ev.GetId())
		}
		if !slices.ContainsFunc(ids, func(id string) bool { return !slices.Contains(in, id) }) {
			return true
		}
	}
	return false
}

func TestQueuedMessagesFoldIntoTheNextStartTurn(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, m1 := e.open("ses_1")
	m2 := e.gw.UserText("ses_1", "two")
	m3 := e.gw.UserText("ses_1", "three")
	e.noCall(a)
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.noCall(a)
	a.Emit(turnEnded(types.OutcomeCompleted))
	c2 := a.NextCall(t)
	if c2.Method != "StartTurn" || !slices.Equal(c2.IDs(), []string{m2 + "-2", m3}) {
		t.Fatalf("second call %s %v", c2.Method, c2.IDs())
	}
	c2.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"message.queued user.text two",
		"message.queued user.text three",
		"session.thread.started main",
		"session.turn.started main origin=user",
		"message.accepted main "+m1,
		"session.turn.ended main completed",
		"session.turn.started main origin=user",
		"message.accepted main "+m2,
		"message.accepted main "+m3,
	)
}

func TestMessagesDuringEachTurnState(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m1 := e.open("ses_1")
	// While the turn starts, the message waits.
	m2 := e.gw.UserText("ses_1", "during starting")
	e.noCall(a)
	c.Return(nil)
	// It still waits when the harness has the first one.
	e.noCall(a)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	// Into the turn that runs, it is delivered.
	d := a.NextCall(t)
	if d.Method != "Deliver" || !slices.Equal(d.IDs(), []string{m2}) {
		t.Fatalf("call %s %v", d.Method, d.IDs())
	}
	m3 := e.gw.UserText("ses_1", "during deliver")
	e.noCall(a)
	d.Return(nil)
	d3 := a.NextCall(t)
	if !slices.Equal(d3.IDs(), []string{m3}) {
		t.Fatalf("call %v", d3.IDs())
	}
	d3.Return(nil)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.settle()
	// With none, a new one starts.
	m4 := e.gw.UserText("ses_1", "idle")
	c4 := a.NextCall(t)
	if c4.Method != "StartTurn" || !slices.Equal(c4.IDs(), []string{m4}) {
		t.Fatalf("call %s %v", c4.Method, c4.IDs())
	}
	c4.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m4)
	log := e.log("ses_1")
	want := []string{"message.accepted main " + m1, "message.accepted main " + m2, "message.accepted main " + m3, "session.turn.ended main completed", "message.accepted main " + m4}
	var got []string
	for _, l := range log {
		if slices.Contains(want, l) {
			got = append(got, l)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", log)
	}
}

func TestRefusedDeliverKeepsMessagesForTheNextTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m2 := e.gw.UserText("ses_1", "two")
	d := a.NextCall(t)
	d.Return(&types.RefusedError{Reason: "compacting"})
	m3 := e.gw.UserText("ses_1", "three")
	e.noCall(a)
	if q := e.gw.Queued("ses_1"); !slices.Equal(q, []string{m2, m3}) {
		t.Fatalf("queued %v", q)
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	c := a.NextCall(t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m2 + "-2", m3}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
}

func TestFailedStartTurnWaitsForTheNextTrigger(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m1 := e.open("ses_1")
	c.Return(errBoom)
	e.noCall(a)
	if q := e.gw.Queued("ses_1"); !slices.Equal(q, []string{m1}) {
		t.Fatalf("queued %v", q)
	}
	m2 := e.gw.UserText("ses_1", "again")
	c2 := a.NextCall(t)
	if !slices.Equal(c2.IDs(), []string{m1 + "-2", m2}) {
		t.Fatalf("call %v", c2.IDs())
	}
	c2.Return(errBoom)
	e.noCall(a)
	// A new Welcome is a trigger too.
	e.reconnect()
	c3 := a.NextCall(t)
	if !slices.Equal(c3.IDs(), []string{m1 + "-3", m2 + "-2"}) {
		t.Fatalf("call %v", c3.IDs())
	}
}

func TestPartialStart(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, first, left := e.open("ses_1")
	taken := e.gw.UserText("ses_1", "three")
	e.waitKnown("ses_1", taken)
	first.Return(errBoom)
	c := a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{left + "-2", taken}) {
		t.Fatalf("partial batch %v", c.IDs())
	}
	a.Emit(turnStarted(types.OriginUser))
	e.settle()
	if q := e.gw.Queued("ses_1"); !slices.Equal(q, []string{left, taken}) {
		t.Fatalf("before the answers: %v", q)
	}
	c.Answer(nil, taken)
	c.Answer(&types.RefusedError{Reason: "later"}, left)
	e.gw.WaitLog("ses_1", "message.accepted main "+taken)
	if q := e.gw.Queued("ses_1"); !slices.Equal(q, []string{left}) || len(turnErrors(e, "")) != 0 {
		t.Fatalf("after the answers: %v, log %v", q, e.log("ses_1"))
	}
	e.noCall(a)
	a.Emit(on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: "failed after acceptance"}}))
	if c := a.NextCall(t); !slices.Equal(c.IDs(), []string{left + "-3"}) {
		t.Fatalf("retry %v", c.IDs())
	}
	e.settle()
	end, _ := failedEnd(t, e, "main", "harness_failed")
	if end.GetTurnId() != acceptedOf(e, taken).GetTurnId() {
		t.Fatal("wrong turn for accepted input")
	}
}

func (e *env) waitBlocked() {
	e.t.Helper()
	e.gw.Wait(func() bool {
		done := make(chan struct{})
		var blocked bool
		e.d.post(func() {
			s := e.d.sessions["ses_1"]
			blocked = !s.busy && !s.running() && s.main() == nil && s.tried == s.news
			close(done)
		})
		<-done
		return blocked
	})
	e.settle()
}

func TestZeroAcceptedReportsOnlyWhileBlocked(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, call, id := e.open("ses_1")
	call.Return(errBoom)
	e.waitBlocked()
	errs := turnErrors(e, "")
	if len(errs) != 1 || errs[0].GetThreadId() != "main" || errs[0].TurnId != nil || errs[0].GetActor().GetKind() != "system" {
		t.Fatalf("standalone error: %v", errs)
	}
	d := errs[0].GetData().GetSessionErrorRaised()
	if d.GetType() != "harness_failed" || d.GetRetrying() || !strings.Contains(d.GetMessage(), "boom") || !strings.Contains(d.GetMessage(), "queued") {
		t.Fatalf("start error %v", d)
	}
	if len(e.sessionLog("ses_1")) != 3 || !slices.Equal(e.gw.Queued("ses_1"), []string{id}) {
		t.Fatalf("attempt consumed or duplicated input: %v", e.sessionLog("ses_1"))
	}
	e.noCall(a)
	e.reconnect()
	c := a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{id + "-2"}) {
		t.Fatalf("retry %v", c.IDs())
	}
	c.Return(errBoom)
	e.waitBlocked()
	if len(turnErrors(e, "")) != 1 {
		t.Fatalf("duplicate on Welcome: %v", turnErrors(e, ""))
	}
	e.gw.SetConfig(&corev1.Config{Env: map[string]string{"K": "v"}})
	c = a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{id + "-3"}) {
		t.Fatalf("config retry %v", c.IDs())
	}
	c.Return(&types.TurnError{Type: types.ErrorRateLimited, Message: "try later", HTTPStatus: ptr(429)})
	e.waitBlocked()
	errs = turnErrors(e, "")
	if len(errs) != 2 || errs[1].GetData().GetSessionErrorRaised().GetHttpStatus() != 429 || errs[1].GetData().GetSessionErrorRaised().GetType() != "rate_limited" {
		t.Fatalf("changed cause %v", errs)
	}
	other := e.gw.UserText("ses_1", "new input")
	c = a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{id + "-4", other}) {
		t.Fatalf("next batch %v", c.IDs())
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	if len(e.gw.Queued("ses_1")) != 0 || len(turnErrors(e, "")) != 2 {
		t.Fatal("retry changed prior facts")
	}
}

func TestZeroAcceptedMatchesOnlyThisCallsError(t *testing.T) {
	same := func() *corev1.SessionErrorRaisedData {
		return &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "boom"}
	}
	for _, tt := range []struct {
		name   string
		thread string
		change func(*corev1.SessionErrorRaisedData)
		want   int
	}{
		{"same", "main", func(*corev1.SessionErrorRaisedData) {}, 0},
		{"retry", "main", func(e *corev1.SessionErrorRaisedData) { e.Retrying = true }, 1},
		{"child", "child", func(*corev1.SessionErrorRaisedData) {}, 1},
		{"other text", "main", func(e *corev1.SessionErrorRaisedData) { e.Message = "different" }, 1},
		{"other type", "main", func(e *corev1.SessionErrorRaisedData) { e.Type = string(types.ErrorAuthFailed) }, 1},
		{"present status", "main", func(e *corev1.SessionErrorRaisedData) { e.HttpStatus = proto.Int64(0) }, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			a, _ := e.running("ses_1")
			a.Emit(on("main", same()), turnEnded(types.OutcomeCompleted), on("main", same()))
			e.settle()
			e.gw.UserText("ses_1", "next")
			c := a.NextCall(t)
			raised := same()
			tt.change(raised)
			a.Emit(on(tt.thread, raised))
			c.Return(errBoom)
			e.waitBlocked()
			got := turnErrors(e, "")
			if len(got) != 2+tt.want || got[1].GetActor().GetKind() != "agent" || tt.want == 1 && got[2].GetActor().GetKind() != "system" {
				t.Fatalf("errors %v", got)
			}
			a.Emit(on("main", same()))
			e.settle()
			if len(turnErrors(e, "")) != len(got)+1 {
				t.Fatal("lost an asynchronous report")
			}
		})
	}
}

func TestZeroAcceptedWaitsForStop(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		e := newEnv(t, fakeadapter.AllCaps)
		_, c, id := e.open("ses_1")
		stop := e.gw.UserStopTarget("ses_1", &corev1.StopContent{CancelQueued: cancel})
		e.waitKnown("ses_1", stop)
		c.Return(errors.New("unavailable"))
		e.waitBlocked()
		got := turnErrors(e, "")
		q := e.gw.Queued("ses_1")
		if cancel && (len(got) != 0 || len(q) != 0) || !cancel && (len(got) != 1 || !slices.Equal(q, []string{id})) {
			t.Fatalf("cancel %v: queued %v, errors %v", cancel, q, got)
		}
	}
}

func TestZeroAcceptedIgnoresObsoleteAdapter(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, _ := e.open("ses_1")
	e.gw.DeleteSession("ses_1")
	e.gw.Wait(a.Closed)
	c.Return(errBoom)
	e.settle()
	if len(turnErrors(e, "")) != 0 {
		t.Fatal("reported a stale call")
	}
}

func nativeStart(t *testing.T) (*env, *fakeadapter.Adapter, *fakeadapter.Call, string) {
	t.Helper()
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{PermissionMode: proto.String("bypass"), Model: proto.String("example")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", "native", "")
	m := e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	return e, a, a.NextCall(t), m
}

func TestNativeChildKeepsToolLinks(t *testing.T) {
	e, a, c, _ := nativeStart(t)
	c.Return(nil)
	call := func(id, name string) adapter.Event {
		return finished("main", message(types.KindAssistantToolCall, id, `{"tool":"other","rawName":"`+name+`","input":{}}`))
	}
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), call("spawn", "Agent"),
		on("child", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: proto.String("main"), SpawnedBy: adapter.Call(proto.String("spawn"))}),
		on("child", &corev1.SessionTurnStartedData{}), on("child", &corev1.SessionTurnEndedData{Outcome: "completed"}),
		call("resume", "SendMessage"), on("child", &corev1.SessionTurnStartedData{Via: adapter.Call(proto.String("resume"))}),
		turnEnded(types.OutcomeCompleted), on("child", &corev1.SessionTurnEndedData{Outcome: "completed"}),
		on("main", &corev1.SessionTurnStartedData{Origin: proto.String("harness"), Triggers: []*corev1.Trigger{{Kind: "thread", Id: "child", Outcome: "completed"}}}))
	e.gw.WaitLog("ses_1", "session.turn.started main origin=harness")
	var lastCall, childEnd string
	for _, l := range e.gw.Log() {
		data := l.Event.GetData()
		switch l.Type() {
		case "message.created":
			lastCall = data.GetMessageCreated().GetMessage().GetId()
		case "session.thread.started":
			if l.Event.GetThreadId() == "child" && (lastCall == "" || data.GetSessionThreadStarted().GetSpawnedBy().GetMessageId() != lastCall) {
				t.Errorf("child did not follow its Agent call: %v", l.Event)
			}
		case "session.turn.ended":
			if l.Event.GetThreadId() == "child" {
				childEnd = l.Event.GetId()
			}
		case "session.turn.started":
			if l.Event.GetThreadId() == "child" && childEnd != "" && (lastCall == "" || data.GetSessionTurnStarted().GetVia().GetMessageId() != lastCall) {
				t.Errorf("child did not follow its SendMessage call: %v", l.Event)
			}
		}
	}
}

func nativeWake() adapter.Event {
	return on("main", &corev1.SessionTurnStartedData{Origin: proto.String("harness"), HarnessTurnId: proto.String("wake"), Triggers: []*corev1.Trigger{{Kind: "task", Id: "shell", Outcome: "completed"}}})
}

func TestNativeWakeDoesNotAcceptConcurrentCompact(t *testing.T) {
	e, a, c, _ := nativeStart(t)
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	compact := e.gw.UserCompact("ses_1")
	c = a.NextCall(t)
	if c.Method != "Compact" {
		t.Fatalf("want Compact, got %s", c.Method)
	}
	a.Emit(nativeWake())
	c.Return(adapter.ErrTurnRunning)
	e.noCall(a)
	a.Emit(turnEnded(types.OutcomeCompleted))
	if c = a.NextCall(t); c.Method != "Compact" || !slices.Equal(c.IDs(), []string{compact}) {
		t.Fatalf("after the harness's own turn: %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser), on("main", &corev1.SessionContextCompactedData{Trigger: "manual"}), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.context.compacted main manual")
	if acceptedOf(e, compact).GetTurnId() != findEvent(e, "session.context.compacted", "main").GetTurnId() {
		t.Fatalf("wake took the compact: %v", e.sessionLog("ses_1"))
	}
}

func TestNativeWakeFinishesWhileStartIsRefused(t *testing.T) {
	e, a, c, m := nativeStart(t)
	a.Emit(threadStarted("hs_1"), nativeWake())
	c.Return(&types.RefusedError{Reason: "a turn is already running"})
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	if acceptedOf(e, m) != nil {
		t.Fatal("a refused message was accepted by the harness turn")
	}
	if next := a.NextCall(t); next.Method != "StartTurn" || !slices.Equal(next.IDs(), []string{m + "-2"}) {
		t.Fatalf("user input not retried after wake: %s %v", next.Method, next.IDs())
	}
}

func TestNativeWakeTakesTheMessageAndFailsIndependently(t *testing.T) {
	e, a, c, m := nativeStart(t)
	a.Emit(threadStarted("hs_1"), nativeWake())
	c.Return(adapter.ErrTurnRunning)
	if steer := a.NextCall(t); steer.Method != "Deliver" || !slices.Equal(steer.IDs(), []string{m}) {
		t.Fatalf("steer %s %v", steer.Method, steer.IDs())
	}
	a.Emit(on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "model_unavailable", Message: "busy"}}))
	next := a.NextCall(t)
	if next.Method != "StartTurn" || !slices.Equal(next.IDs(), []string{m + "-2"}) {
		t.Fatalf("retry %s %v", next.Method, next.IDs())
	}
	next.Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	raised := findEvent(e, "session.error.raised", "main")
	if raised.GetActor().GetKind() != "agent" || raised.GetTurnId() == acceptedOf(e, m).GetTurnId() || acceptedOf(e, m).GetTurnId() != lastMainEnd(e).GetTurnId() {
		t.Fatalf("failed wake took concurrent input: %v", e.sessionLog("ses_1"))
	}
}

func TestNativeWakeDuringAStartDoesNotBypassTheNextRefusal(t *testing.T) {
	e, a, c, m := nativeStart(t)
	a.Emit(threadStarted("hs_1"), nativeWake())
	c.Return(adapter.ErrTurnRunning)
	steer := a.NextCall(t)
	if steer.Method != "Deliver" || !slices.Equal(steer.IDs(), []string{m}) {
		t.Fatalf("steer %s %v", steer.Method, steer.IDs())
	}
	steer.Return(&types.RefusedError{Reason: "busy"})
	a.Emit(turnEnded(types.OutcomeCompleted))
	retry := a.NextCall(t)
	if retry.Method != "StartTurn" || !slices.Equal(retry.IDs(), []string{m + "-2"}) {
		t.Fatalf("retry %s %v", retry.Method, retry.IDs())
	}
	retry.Return(errBoom)
	e.waitBlocked()
	e.noCall(a)
	if acceptedOf(e, m) != nil || len(turnErrors(e, "")) != 1 {
		t.Fatalf("unexpected retry after refusal: %v", e.sessionLog("ses_1"))
	}
	next := e.gw.UserText("ses_1", "retry")
	c = a.NextCall(t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m + "-3", next}) {
		t.Fatalf("next trigger %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
}

func TestHarnessTurnThatBeginsDuringStartTurnTakesItsMessages(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m := e.open("ses_1")
	a.Emit(threadStarted("hs_1"), on("main", &corev1.SessionTurnStartedData{Origin: proto.String("harness"), Triggers: []*corev1.Trigger{{Kind: "task", Id: "t1", Outcome: "completed"}}}))
	e.sync()
	c.Return(nil)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"session.thread.started main",
		"session.turn.started main origin=harness",
		"message.accepted main "+m,
		"session.turn.ended main completed",
	)
	for _, l := range e.gw.Log() {
		if l.Type() == "session.turn.started" && l.Event.GetActor().GetKind() != "agent" {
			t.Fatalf("harness turn actor %v", l.Event.GetActor())
		}
	}
}

func TestHarnessTurnCausedByTaskEnd(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(on("main", &corev1.SessionTaskStartedData{TaskId: "t1", Kind: "shell"}), turnEnded(types.OutcomeCompleted),
		on("main", &corev1.SessionTaskEndedData{TaskId: "t1", Outcome: "completed", ExitCode: proto.Int64(0), Output: &corev1.TaskOutput{Text: "ok\n[exited with code 0]\n", TotalBytes: 26}}),
		on("main", &corev1.SessionTurnStartedData{Origin: proto.String("harness"), Triggers: []*corev1.Trigger{{Kind: "task", Id: "t1", Outcome: "completed"}}}))
	e.gw.WaitLog("ses_1", "session.turn.started main origin=harness")
	var taskEnd, start *linkv1.Event
	for _, l := range e.gw.Log() {
		switch l.Type() {
		case "session.task.ended":
			taskEnd = l.Event
		case "session.turn.started":
			start = l.Event
		}
	}
	if start.GetCause() != taskEnd.GetId() || start.GetData().GetSessionTurnStarted().GetTriggers()[0].GetId() != "t1" {
		t.Fatalf("start %v", start)
	}
	if taskEnd.TurnId != nil {
		t.Fatalf("task end on turn %v after the turn ended", taskEnd.GetTurnId())
	}
	if d := taskEnd.GetData().GetSessionTaskEnded(); d.GetExitCode() != 0 || d.ExitCode == nil || d.GetOutput().GetText() != "ok\n[exited with code 0]\n" || d.GetOutput().GetTotalBytes() != 26 {
		t.Fatalf("task end %v", d)
	}
}

func TestMessageIDsAndReplyTo(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(
		finished("main", message(types.KindAssistantToolCall, "toolu_1", `{"tool":"shell","rawName":"Bash","input":{"command":"ls"}}`)),
		on("main", &corev1.MessageProgressData{CallId: "toolu_1", Text: "a\n"}),
		finished("main", message(types.KindAssistantToolResult, "r1", `{"tool":"shell","output":"a","isError":false}`, "toolu_1")),
	)
	e.gw.Wait(func() bool { return len(e.sessionLog("ses_1")) == 7 })
	var created []*linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "message.created" {
			created = append(created, l.Event)
		}
	}
	call := created[0].GetData().GetMessageCreated().GetMessage()
	result := created[1].GetData().GetMessageCreated().GetMessage()
	if call.GetId() == "toolu_1" || call.GetId()[:4] != "msg_" || result.GetReplyTo().GetMessageId() != call.GetId() {
		t.Fatalf("call %v, result %v", call, result)
	}
	if call.GetToolCall().GetInput().GetStructValue().GetFields()["command"].GetStringValue() != "ls" {
		t.Fatalf("call content %v", call)
	}
	e.gw.Wait(func() bool { return len(e.gw.Live()) == 1 })
	if p := e.gw.Live()[0].GetProgress(); p.GetData().GetCallId() != call.GetId() || p.GetData().GetText() != "a\n" {
		t.Fatalf("progress %v", p)
	}

	a.Emit(on("main", &corev1.MessageProgressData{CallId: "toolu_1", Text: "late\n"}), textMessage("main", "after"))
	e.gw.Wait(func() bool { return len(e.sessionLog("ses_1")) == 8 })
	if n := len(e.gw.Live()); n != 1 {
		t.Fatalf("%d live frames: progress after the call's result was sent", n)
	}
}

func TestModelMessageStopsDoNotReplaceMessagesOrRuns(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	turn := e.gw.MainTurn("ses_1").GetTurnId()
	a.Emit(on("main", &corev1.MessagePartialData{MessageId: "key", Kind: "assistant.text", Text: "sa", ModelMessageId: ptr("m1"), BlockIndex: ptr(int64(0))}),
		finished("main", fakeadapter.Text("key", "same")))
	e.settle()
	if len(e.gw.Live()) != 1 {
		t.Fatalf("live frames %v", e.gw.Live())
	}
	partial := e.gw.Live()[0].GetPartial().GetData()
	created := proto.CloneOf(findEvent(e, "message.created", "main").GetData().GetMessageCreated())
	if partial.GetModelMessageId() != "m1" || partial.BlockIndex == nil || *partial.BlockIndex != 0 ||
		created.GetMessage().GetId() != partial.GetMessageId() || created.GetModelMessageId() != "m1" || created.BlockIndex == nil || *created.BlockIndex != 0 {
		t.Fatalf("partial %v, created %v", partial, created)
	}
	e.reconnect()
	call := on("main", &corev1.MessageCreatedData{Message: message(types.KindAssistantToolCall, "tool", `{"tool":"shell","rawName":"Bash","input":{}}`), ModelMessageId: ptr("m1"), BlockIndex: ptr(int64(4))})
	result := finished("main", message(types.KindAssistantToolResult, "", `{"tool":"shell","output":"ok","isError":false}`, "tool"))
	stop := func(id, reason string) adapter.Event {
		return on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: id, StopReason: reason})
	}
	run := func() adapter.Event {
		return on("main", &corev1.SessionRunEndedData{Subtype: "success", Text: ptr("same")})
	}
	second := on("main", &corev1.MessageCreatedData{Message: fakeadapter.Text("", "same"), ModelMessageId: ptr("m2")})
	end := turnEnded(types.OutcomeCompleted)
	end.Data.(*corev1.SessionTurnEndedData).Summary.StopReason = ptr("turn_reason")
	a.Emit(call, result, stop("m1", "tool_use"), stop("m1", "tool_use"), run(), second, stop("m2", "nativeReason"), run(), end)
	e.settle()
	var msgs []*corev1.MessageCreatedData
	var stops, runs []*linkv1.Event
	for _, l := range e.gw.Log() {
		switch l.Type() {
		case "message.created":
			msgs = append(msgs, l.Event.GetData().GetMessageCreated())
		case "session.model_message.stopped":
			stops = append(stops, l.Event)
		case "session.run.ended":
			runs = append(runs, l.Event)
		case "session.harness.emitted":
			t.Fatalf("unexpected fallback %v", l.Event)
		}
	}
	if len(msgs) != 4 || !proto.Equal(msgs[0], created) ||
		msgs[1].GetModelMessageId() != "m1" || msgs[1].GetBlockIndex() != 4 || msgs[2].Message.GetReplyTo().GetMessageId() != msgs[1].Message.GetId() ||
		msgs[2].ModelMessageId != nil || msgs[2].BlockIndex != nil || msgs[3].GetModelMessageId() != "m2" || msgs[3].BlockIndex != nil ||
		msgs[3].Message.GetId() == msgs[0].Message.GetId() {
		t.Fatalf("created messages %v", msgs)
	}
	if len(stops) != 2 || len(runs) != 2 || runs[0].GetId() == runs[1].GetId() || lastMainEnd(e).GetData().GetSessionTurnEnded().GetSummary().GetStopReason() != "turn_reason" {
		t.Fatalf("stops %v, runs %v, turn end %v", stops, runs, lastMainEnd(e))
	}
	for i, want := range []*corev1.SessionModelMessageStoppedData{{ModelMessageId: "m1", StopReason: "tool_use"}, {ModelMessageId: "m2", StopReason: "nativeReason"}} {
		s := stops[i]
		if s.GetTurnId() != turn || s.GetThreadId() != "main" || s.GetActor().GetKind() != "agent" || !proto.Equal(s.GetData().GetSessionModelMessageStopped(), want) {
			t.Fatalf("stop %d = %v, want %v in %s", i, s, want, turn)
		}
	}
}

func TestModelMessageStopsRequireTheGroupInTheOpenTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	stop := func(thread, reason string) adapter.Event {
		return on(thread, &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: reason})
	}
	child := on("sub", &corev1.MessageCreatedData{Message: message(types.KindAssistantToolCall, "c", `{"tool":"shell","rawName":"Bash","input":{}}`), ModelMessageId: ptr("m1")})
	a.Emit(on("main", &corev1.MessagePartialData{MessageId: "key", Kind: "assistant.text", Text: "f", ModelMessageId: ptr("m1")}),
		on("sub", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("sub", &corev1.SessionTurnStartedData{}),
		stop("sub", "wrong_thread"), child, stop("sub", "toolUse"), over("sub", types.OutcomeCompleted),
		stop("main", ""), stop("main", "end_turn"))
	e.settle()
	if findEvent(e, "session.model_message.stopped", "main") == nil || findEvent(e, "message.created", "main") != nil {
		t.Fatalf("stop before the final block: %v", e.gw.Log())
	}
	a.Emit(finished("main", fakeadapter.Text("key", "first")), stop("main", "end_turn"), stop("main", "conflict"),
		turnEnded(types.OutcomeCompleted), stop("main", "closed"), turnStarted(types.OriginHarness), stop("main", "stale"))
	a.Emit(on("main", &corev1.MessageCreatedData{Message: fakeadapter.Text("key", "first"), ModelMessageId: ptr("m1")}), stop("main", "stop"), turnEnded(types.OutcomeCompleted))
	e.settle()
	var stops, fallback []string
	for _, l := range e.gw.Log() {
		switch l.Type() {
		case "session.model_message.stopped":
			stops = append(stops, l.Event.GetThreadId()+" "+l.Event.GetData().GetSessionModelMessageStopped().GetStopReason())
		case "session.harness.emitted":
			d := l.Event.GetData().GetSessionHarnessEmitted()
			if d.GetRawType() != "paddock.session.model_message.stopped" || d.GetRaw().GetFields()["error"].GetStringValue() == "" {
				t.Fatalf("fallback %v", l.Event)
			}
			raw := d.GetRaw().GetFields()["event"].GetStructValue()
			fallback = append(fallback, raw.GetFields()["stopReason"].GetStringValue())
		}
	}
	if !slices.Equal(stops, []string{"sub toolUse", "main end_turn", "main stop"}) || !slices.Equal(fallback, []string{"wrong_thread", "", "conflict", "closed", "stale"}) {
		t.Fatalf("stops %v, fallback %q", stops, fallback)
	}
}

func TestModelMessageBlockFactsAreIndependent(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	call := on("main", &corev1.MessageCreatedData{Message: message(types.KindAssistantToolCall, "server", `{"tool":"other","rawName":"search","input":{}}`), BlockIndex: ptr(int64(0))})
	result := on("main", &corev1.MessageCreatedData{Message: message(types.KindAssistantToolResult, "", `{"tool":"other","output":"ok","isError":false}`, "server"), ModelMessageId: ptr("m1"), BlockIndex: ptr(int64(2))})
	a.Emit(call)
	e.settle()
	c := findEvent(e, "message.created", "main").GetData().GetMessageCreated()
	a.Emit(result, on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "stop"}), turnEnded(types.OutcomeCompleted))
	e.settle()
	r := findEvent(e, "message.created", "main").GetData().GetMessageCreated()
	if c.ModelMessageId != nil || c.BlockIndex == nil || *c.BlockIndex != 0 || r.GetModelMessageId() != "m1" || r.GetBlockIndex() != 2 ||
		r.GetMessage().GetReplyTo().GetMessageId() != c.GetMessage().GetId() || findEvent(e, "session.model_message.stopped", "main") == nil {
		t.Fatalf("call %v, result %v", c, r)
	}
}

func TestModelMessageInvalidBlocksDoNotEstablishGroups(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	bad := on("main", &corev1.MessageCreatedData{Message: fakeadapter.Text("", "bad"), ModelMessageId: ptr("m1"), BlockIndex: ptr(int64(-1))})
	a.Emit(bad, on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "stop"}),
		on("main", &corev1.MessagePartialData{MessageId: "key", Kind: "assistant.text", Text: "part", ModelMessageId: ptr("")}),
		on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "", StopReason: "stop"}), turnEnded(types.OutcomeStopped),
		on("main", &corev1.MessagePartialData{MessageId: "key", Kind: "assistant.text", Text: "late"}))
	e.settle()
	var kept []string
	for _, l := range e.gw.Log() {
		if d := l.Event.GetData().GetSessionHarnessEmitted(); d != nil {
			kept = append(kept, d.GetRawType())
		}
	}
	if !slices.Equal(kept, []string{"paddock.message.created", "paddock.session.model_message.stopped", "paddock.message.partial", "paddock.session.model_message.stopped", "paddock.message.partial"}) ||
		findEvent(e, "session.model_message.stopped", "main") != nil || len(e.gw.Live()) != 0 {
		t.Fatalf("fallback %v, log %v, live %v", kept, e.gw.Log(), e.gw.Live())
	}
}

func TestEveryAdapterEventMaps(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	bg := true
	model := "opus"
	servers := []*corev1.LiveMCPServer{{Name: "fs", State: string(types.MCPLoaded)}}
	a.Emit(
		on("ag1", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: proto.String("main"), Background: &bg}),
		on("ag1", &corev1.SessionTurnStartedData{}),
		textMessage("ag1", "child"),
		on("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Message: "429", Retrying: true}),
		on("main", &corev1.SessionContextCompactedData{Trigger: "auto"}),
		on("main", &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{Model: &model, McpServers: &corev1.LiveMCPServerList{Values: servers}}}),
		on("main", &corev1.SessionHarnessEmittedData{RawType: "vcs_state_changed", Raw: &structpb.Struct{Fields: map[string]*structpb.Value{"a": structpb.NewNumberValue(1)}}}),
		over("ag1", types.OutcomeCompleted),
		on("ag1", &corev1.SessionThreadEndedData{Outcome: "completed"}),
		on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "rate_limited", Message: "429"}}),
	)
	e.gw.WaitLog("ses_1", "session.turn.ended main failed rate_limited summary=null")
	got := e.log("ses_1")[5:]
	want := []string{
		"session.thread.started ag1",
		"session.turn.started ag1",
		"message.created ag1 assistant.text",
		"session.error.raised main",
		"session.context.compacted main auto",
		"session.harness.changed main",
		"session.harness.emitted main",
		"session.turn.ended ag1 completed",
		"session.thread.ended ag1 completed",
		"session.error.raised main",
		"session.turn.ended main failed rate_limited summary=null",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	var raised []*linkv1.Event
	var ended *linkv1.Event
	for _, l := range e.gw.Log() {
		switch {
		case l.Type() == "session.error.raised":
			raised = append(raised, l.Event)
		case l.Type() == "session.turn.ended" && l.Event.GetThreadId() == "main":
			ended = l.Event
		}
	}
	cause := raised[len(raised)-1]
	if !proto.Equal(ended.GetData().GetSessionTurnEnded().GetError(), said(cause.GetData().GetSessionErrorRaised())) || cause.GetTurnId() != ended.GetTurnId() ||
		cause.GetData().GetSessionErrorRaised().GetRetrying() || cause.GetActor().GetKind() != "agent" {
		t.Fatalf("error %v, end %v: a failed turn's error is never the retry", cause, ended)
	}
}

func TestRetriedErrorIsNotACompletedTurnsError(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(
		on("main", &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "unknown", Retrying: true, Attempt: proto.Int64(1)}),
		textMessage("main", "pong"),
		over("main", types.OutcomeCompleted),
	)
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	if err := lastMainEnd(e).GetData().GetSessionTurnEnded().Error; err != nil {
		t.Fatalf("a completed turn's error is %v after a successful retry", err)
	}

	m := e.gw.UserText("ses_1", "again")
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	a.Emit(
		on("main", &corev1.SessionErrorRaisedData{Type: "model_unavailable", Message: "overloaded"}),
		on("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Message: "429", Retrying: true}),
		over("main", types.OutcomeCompleted),
	)
	e.gw.Wait(func() bool {
		var n int
		for _, l := range e.gw.SessionLog("ses_1") {
			if l == "session.turn.ended main completed" {
				n++
			}
		}
		return n == 2
	})
	var final *corev1.HarnessError
	for _, l := range e.gw.Log() {
		if l.Type() == "session.error.raised" && l.Event.GetData().GetSessionErrorRaised().GetType() == "model_unavailable" {
			final = said(l.Event.GetData().GetSessionErrorRaised())
		}
	}
	if final == nil {
		t.Fatal("no model_unavailable error in the log")
	}
	if got := lastMainEnd(e).GetData().GetSessionTurnEnded().GetError(); !proto.Equal(got, final) {
		t.Fatalf("error %v, want the error not retried %v", got, final)
	}
}

func lastMainEnd(e *env) *linkv1.Event {
	var end *linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "session.turn.ended" && l.Event.GetThreadId() == "main" {
			end = l.Event
		}
	}
	return end
}

func ptr[T any](v T) *T { return &v }

func startError(t *testing.T, e *env, end *linkv1.Event, reason string) string {
	t.Helper()
	d := end.GetData().GetSessionTurnEnded()
	if end.GetActor().GetKind() != "system" || d.GetOutcome() != "failed" || d.GetReason() != reason || d.Summary != nil {
		t.Fatalf("turn end = %v", end)
	}
	var raised []*linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "session.error.raised" && l.Event.GetTurnId() == end.GetTurnId() {
			raised = append(raised, l.Event)
		}
	}
	if len(raised) != 1 || !proto.Equal(d.GetError(), said(raised[0].GetData().GetSessionErrorRaised())) || raised[0].GetActor().GetKind() != "system" || raised[0].GetThreadId() != "main" {
		t.Fatalf("turn end error %v, errors raised in the turn %v", d.GetError(), raised)
	}
	r := raised[0].GetData().GetSessionErrorRaised()
	if r.GetType() != reason || r.GetRetrying() {
		t.Fatalf("error raised = %v", r)
	}
	return r.GetMessage()
}

// TestFailedOpenFailsTheTurn: a harness that cannot be opened fails the turn
// that would have taken the messages, and the next message opens it again.
func TestFailedOpenFailsTheTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.op.FailNext(errBoom)
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hello")
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	end := findEvent(e, "session.turn.ended", "main")
	if got := startError(t, e, end, "harness_failed"); got != errBoom.Error() {
		t.Errorf("turn error %q", got)
	}
	if acc := acceptedOf(e, m); acc == nil || acc.GetTurnId() != end.GetTurnId() {
		t.Errorf("accepted = %v, want by turn %s", acc, end.GetTurnId())
	}
	if q := e.gw.Queued("ses_1"); len(q) != 0 {
		t.Errorf("queued %v", q)
	}
	m2 := e.gw.UserText("ses_1", "again")
	a := e.op.Next(t)
	if c := a.NextCall(t); c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m2}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
}

// TestMissingWorkDirFailsTheTurn: a session whose cwd is not a directory
// fails each turn at once, naming the directory as the session gives it, and
// never opens its harness.
func TestMissingWorkDirFailsTheTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSessionIn("ses_1", "retry")
	m := e.gw.UserText("ses_1", "hello")
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	end := findEvent(e, "session.turn.ended", "main")
	if got := startError(t, e, end, "harness_failed"); got != "the session's working directory /home/user/workspace/retry does not exist" {
		t.Errorf("turn error %q", got)
	}
	if acc := acceptedOf(e, m); acc == nil || acc.GetTurnId() != end.GetTurnId() {
		t.Errorf("accepted = %v", acc)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.gw.OpenSessionIn("ses_2", file)
	e.gw.UserText("ses_2", "hello")
	e.gw.WaitLog("ses_2", "session.turn.ended main failed harness_failed summary=null")
	if got := startError(t, e, findEvent(e, "session.turn.ended", "main"), "harness_failed"); got != "the session's working directory "+file+" is not a directory" {
		t.Errorf("turn error %q", got)
	}
	if n := len(e.op.Opened()); n != 0 {
		t.Errorf("%d adapters opened", n)
	}
	dir := t.TempDir()
	e.gw.OpenSessionIn("ses_3", dir)
	m3 := e.gw.UserText("ses_3", "hello")
	a := e.op.Next(t)
	if c := a.NextCall(t); c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m3}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	if got := e.op.Opened()[0].Launch.WorkDir; got != dir {
		t.Errorf("work dir %q, want %q", got, dir)
	}
}

func TestQueuedReplyToIsDelivered(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	id := e.gw.QueueMessage("ses_1", &corev1.Message{Id: "msg_reply", Kind: "user.text", ReplyTo: &corev1.MessageRef{TurnId: "trn_asked", MessageId: "msg_question"},
		Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: "answer"}}, Metadata: &structpb.Struct{}},
		&corev1.Actor{Kind: "agent", Id: proto.String("agt_2")})
	d := a.NextCall(t)
	if d.Method != "Deliver" || !slices.Equal(d.IDs(), []string{id}) {
		t.Fatalf("call %s %v", d.Method, d.IDs())
	}
	d.Return(nil)
	e.gw.WaitLog("ses_1", "message.accepted main "+id)
	for _, l := range e.gw.Log() {
		if l.Type() == "message.cancelled" {
			t.Fatalf("cancelled %v", l.Event)
		}
	}
}

func TestAThreadsStartHasTheTurnItBeganIn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	spawn := func(id, parent string) adapter.Event {
		return on(id, &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: ptr(parent)})
	}
	a.Emit(spawn("child", "main"), on("child", &corev1.SessionTurnStartedData{}), spawn("grandchild", "child"), spawn("of a stranger", "nobody"),
		over("child", types.OutcomeCompleted), spawn("late", "child"))
	e.settle()
	turn := func(thread string) string { return findEvent(e, "session.turn.started", thread).GetTurnId() }
	for thread, want := range map[string]string{"main": "", "child": turn("main"), "grandchild": turn("child"), "of a stranger": turn("main"), "late": ""} {
		if got := findEvent(e, "session.thread.started", thread).GetTurnId(); got != want {
			t.Errorf("%s began in turn %q, want %q", thread, got, want)
		}
	}
}

func TestSpawnedByAndViaArePaddockIDs(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	call := func(id string) adapter.Event {
		return finished("main", message(types.KindAssistantToolCall, id, `{"tool":"shell","rawName":"Bash","input":{"command":"ls"}}`))
	}
	a.Emit(
		call("toolu_spawn"),
		on("ag1", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: proto.String("main"), SpawnedBy: adapter.Call(proto.String("toolu_spawn"))}),
		on("ag1", &corev1.SessionTurnStartedData{}),
		over("ag1", types.OutcomeCompleted),
		call("toolu_send"),
		on("ag1", &corev1.SessionTurnStartedData{Via: adapter.Call(proto.String("toolu_send"))}),
		over("ag1", types.OutcomeCompleted),
		on("ag2", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: proto.String("main"), SpawnedBy: adapter.Call(proto.String("toolu_unknown"))}),
		on("ag2", &corev1.SessionTurnStartedData{Via: adapter.Call(proto.String("toolu_unknown"))}),
		on("main", &corev1.MessageProgressData{CallId: "toolu_unknown", Text: "x"}),
		on("main", &corev1.MessageProgressData{CallId: "toolu_spawn", Text: "y"}),
		finished("main", message(types.KindAssistantToolResult, "r1", `{"tool":"shell","output":"ok","isError":false}`, "toolu_unknown")),
	)
	e.gw.WaitLog("ses_1", "session.turn.started ag2")
	e.gw.Wait(func() bool {
		n := 0
		for _, l := range e.gw.Log() {
			if l.Type() == "message.created" {
				n++
			}
		}
		return n == 3
	})
	var calls, replyTo, spawned, via []*corev1.MessageRef
	for _, l := range e.gw.Log() {
		switch l.Type() {
		case "message.created":
			m := l.Event.GetData().GetMessageCreated().GetMessage()
			if m.GetKind() == string(types.KindAssistantToolResult) {
				replyTo = append(replyTo, m.ReplyTo)
			} else {
				calls = append(calls, &corev1.MessageRef{TurnId: l.Event.GetTurnId(), MessageId: m.GetId()})
			}
		case "session.thread.started":
			if l.Event.GetThreadId() != "main" {
				spawned = append(spawned, l.Event.GetData().GetSessionThreadStarted().SpawnedBy)
			}
		case "session.turn.started":
			if l.Event.GetThreadId() != "main" {
				via = append(via, l.Event.GetData().GetSessionTurnStarted().Via)
			}
		}
	}
	if len(calls) != 2 || len(spawned) != 2 || len(via) != 3 {
		t.Fatalf("calls %v, spawned %v, via %v", calls, spawned, via)
	}
	if !proto.Equal(spawned[0], calls[0]) || spawned[1] != nil {
		t.Fatalf("spawnedBy %v, calls %v", spawned, calls)
	}
	if via[0] != nil || !proto.Equal(via[1], calls[1]) || via[2] != nil {
		t.Fatalf("via %v, calls %v", via, calls)
	}
	if len(replyTo) != 1 || replyTo[0] != nil {
		t.Fatalf("replyTo %v, calls %v", replyTo, calls)
	}
	e.gw.Wait(func() bool { return len(e.gw.Live()) >= 1 })
	e.sync()
	live := e.gw.Live()
	if len(live) != 1 || live[0].GetProgress().GetData().GetCallId() != calls[0].GetMessageId() {
		t.Fatalf("live %v", live)
	}
}
