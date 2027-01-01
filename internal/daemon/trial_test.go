// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/modelcatalog/remedy"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type trialEnv struct {
	*env
	good, bad *linkv1.AgentLive
	seen      int
}

func newTrialEnv(t *testing.T) *trialEnv {
	e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
	e.good = e.version("m1", "The first version")
	e.gw.SetGood(e.good.GetLive().GetCommit())
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	return e
}

func (e *trialEnv) version(model, message string) *linkv1.AgentLive {
	al := e.gw.SetVersion(func(v *linkv1.Version) {
		v.Definition.Config, v.Message = &corev1.Config{Model: proto.String(model)}, message
	})
	if e.d != nil {
		e.waitUse(al)
	}
	return al
}

func (e *trialEnv) change() {
	e.bad = e.version("m2", "add a launch flag\n\nIt was slow.")
}

func (e *trialEnv) news() []string {
	e.t.Helper()
	e.settle()
	var out []string
	log := e.gw.Log()
	for _, l := range log[e.seen:] {
		if l.Type() != "session.config.applied" && l.Type() != "session.lifecycle.created" {
			out = append(out, l.String())
		}
	}
	e.seen = len(log)
	return out
}

func (e *trialEnv) wantNews(want ...string) {
	e.t.Helper()
	var got []string
	for end := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		got = append(got, e.news()...)
		if len(got) >= len(want) || time.Now().After(end) {
			break
		}
	}
	e.noMoreNews()
	if !slices.Equal(got, want) {
		e.t.Fatalf("the log has\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func (e *trialEnv) noMoreNews() {
	e.t.Helper()
	time.Sleep(30 * time.Millisecond)
	if got := e.news(); len(got) != 0 {
		e.t.Fatalf("the log also has\n  %s", strings.Join(got, "\n  "))
	}
}

func (e *trialEnv) failed(al *linkv1.AgentLive, attempt int, message string) string {
	return fmt.Sprintf("agent.commit.start_failed version=%s ses_1 %d %s", strings.TrimLeft(al.GetLive().GetCommit(), "0"), attempt, message)
}

func (e *trialEnv) wantStart(a *fakeadapter.Adapter, model string, ids ...string) *fakeadapter.Call {
	e.t.Helper()
	c := a.NextCall(e.t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), ids) || a.State().GetModel() != model {
		e.t.Fatalf("%s %v on %s, want StartTurn %v on %s", c.Method, c.IDs(), a.State().GetModel(), ids, model)
	}
	return c
}

func (e *trialEnv) starts(a *fakeadapter.Adapter, model string, ids ...string) {
	e.t.Helper()
	e.wantStart(a, model, ids...).Return(nil)
}

func (e *trialEnv) firstTurn() *fakeadapter.Adapter {
	e.t.Helper()
	m := e.gw.UserText("ses_1", "hello")
	a := e.op.Next(e.t)
	e.starts(a, "m1", m)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), textMessage("main", "hi"), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.news()
	return a
}

// question is what the next attempt asks: in a new conversation, on the model.
func (e *trialEnv) question(model string) (*fakeadapter.Adapter, *fakeadapter.Call) {
	e.t.Helper()
	a := e.op.NextTrial(e.t)
	c := a.NextCall(e.t)
	if c.Method != "StartTurn" || len(c.Messages) != 1 || a.State().GetModel() != model || a.Opts.Conversation != nil {
		e.t.Fatalf("the trial calls %s %v on %s in %+v, want one message on %s in a new conversation", c.Method, c.Messages, a.State().GetModel(), a.Opts, model)
	}
	return a, c
}

func (e *trialEnv) asked(model string) *fakeadapter.Adapter {
	e.t.Helper()
	a, c := e.question(model)
	c.Return(nil)
	return a
}

func (e *trialEnv) failThreeTimes(model string, fail func(*fakeadapter.Adapter)) {
	e.t.Helper()
	for range 3 {
		fail(e.asked(model))
	}
}

// refused are attempts that end before the model is asked.
func (e *trialEnv) refused(times int) {
	e.t.Helper()
	for range times {
		a := e.op.NextTrial(e.t)
		e.closes(a)
		a.NoCall(e.t)
	}
}

// fails is a trial of a version that does not start: the model answers on the last good one, and then once more not on
// this one.
func (e *trialEnv) fails(model string, fail func(*fakeadapter.Adapter)) {
	e.t.Helper()
	e.failThreeTimes(model, fail)
	answers(e.asked("m1"))
	fail(e.asked(model))
}

func answers(a *fakeadapter.Adapter) {
	a.Emit(threadStarted("hs_trial"), turnStarted(types.OriginUser), textMessage("main", "ok"))
}

func overloaded(a *fakeadapter.Adapter) {
	a.Emit(threadStarted("hs_trial"), turnStarted(types.OriginUser), crash("overloaded"))
}

func (e *trialEnv) started(session string) *linkv1.ReportVersionRequest {
	return &linkv1.ReportVersionRequest{Commit: e.bad.GetLive().GetCommit(), SessionId: session}
}

func (e *trialEnv) didNotStart(message string) *linkv1.ReportVersionRequest {
	return &linkv1.ReportVersionRequest{Commit: e.bad.GetLive().GetCommit(), SessionId: "ses_1", Error: didNotStart(message)}
}

func (e *trialEnv) wantReports(want ...*linkv1.ReportVersionRequest) {
	e.t.Helper()
	e.gw.Wait(func() bool { return len(e.gw.VersionReports()) >= len(want) })
	time.Sleep(20 * time.Millisecond)
	if got := e.gw.VersionReports(); !slices.EqualFunc(got, want, func(a, b *linkv1.ReportVersionRequest) bool { return proto.Equal(a, b) }) {
		e.t.Fatalf("the reports are %v, want %v", got, want)
	}
}

// trying says whether a trial goes on. One that has its result may still be closing its harness.
func (e *trialEnv) trying() bool {
	var on bool
	done := make(chan struct{})
	e.d.post(func() { on = e.d.trial != nil && e.d.verdict == verdictOpen; close(done) })
	<-done
	return on
}

func (e *trialEnv) closes(a *fakeadapter.Adapter) {
	e.t.Helper()
	e.gw.Wait(a.Closed)
}

func crash(message string) adapter.Event {
	return on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: message}})
}

var noModule = "Error: Cannot find module '/no/such.js'"

func didNotStart(message string) *corev1.HarnessError {
	return &corev1.HarnessError{Type: "harness_failed", Message: message}
}

func TestAVersionThatDoesNotStartGivesWayToTheLastGoodOne(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	first := e.asked("m2")
	m := e.gw.UserText("ses_1", "Look at today's issues")
	e.waitKnown("ses_1", m)
	e.op.FailNext(errors.New(noModule))
	first.Emit(turnStarted(types.OriginUser), on("main", &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "lost its process"}), crash(noModule))
	third, call := e.question("m2")
	call.Return(errors.New("the harness lost its process"))
	good := e.asked("m1")
	e.closes(first)
	e.closes(third)
	e.noCall(a)
	if got := e.gw.Queued("ses_1"); !slices.Equal(got, []string{m}) {
		t.Fatalf("queued during the trial: %v", got)
	}
	answers(good)
	e.closes(good)
	again := e.asked("m2")
	e.noCall(a)
	e.wantReports()
	again.Emit(turnStarted(types.OriginUser), crash("Error: bad flag"))
	e.wantReports(e.didNotStart("Error: bad flag"))
	e.closes(again)

	e.starts(a, "m1", m)
	a.Emit(turnStarted(types.OriginUser))
	back := e.waitApplied("ses_1", 2).GetData().GetSessionConfigApplied()
	if live := e.inUse().Live; live.Message != "Roll back to "+e.good.GetLive().GetCommit()[:7]+": The first version" || back.GetCommit() != live.Commit || len(fakegateway.Changes(back)) != 0 {
		t.Errorf("%q is live, and applied as %v", live.Message, back)
	}
	a.Emit(textMessage("main", "Three are open."), turnEnded(types.OutcomeCompleted))
	e.wantNews(
		"message.queued user.text Look at today's issues",
		e.failed(e.bad, 1, noModule),
		e.failed(e.bad, 2, noModule),
		e.failed(e.bad, 3, "the harness lost its process"),
		e.failed(e.bad, 4, "Error: bad flag"),
		"session.turn.started main origin=user",
		"message.accepted main "+m,
		"message.created main assistant.text",
		"session.turn.ended main completed",
	)
	if f := findEvent(e.env, "agent.commit.start_failed", ""); f.SessionId != nil || f.TurnId != nil || f.GetActor().GetKind() != "system" {
		t.Errorf("the attempt is %v", f)
	}
	if a.Closed() || e.trying() || len(e.gw.VersionReports()) != 1 || len(e.applied("ses_1")) != 2 {
		t.Errorf("after rolling back: the session's harness is closed %v, a trial runs %v, reports %v, settings applied %d times",
			a.Closed(), e.trying(), e.gw.VersionReports(), len(e.applied("ses_1")))
	}
}

func TestAVersionThatStartsAtTheThirdAttemptIsGood(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	first := e.asked("m2")
	m := e.gw.UserText("ses_1", "go on")
	first.Emit(turnStarted(types.OriginUser), crash(noModule))
	e.asked("m2").Emit(turnStarted(types.OriginUser), crash(noModule))
	third := e.asked("m2")
	third.Emit(turnStarted(types.OriginUser), finished("main", message(types.KindAssistantToolCall, "t1", `{"tool":"shell","rawName":"Bash","input":{}}`)))
	e.wantReports(e.started("ses_1"))
	e.closes(third)
	e.starts(a, "m2", m)
	a.Emit(turnStarted(types.OriginUser), textMessage("main", "done"), turnEnded(types.OutcomeCompleted))
	e.wantNews(
		"message.queued user.text go on",
		e.failed(e.bad, 1, noModule),
		e.failed(e.bad, 2, noModule),
		"session.turn.started main origin=user",
		"message.accepted main "+m,
		"message.created main assistant.text",
		"session.turn.ended main completed",
	)
	e.gw.Wait(func() bool { return e.inUse().Good.Commit == e.bad.GetLive().GetCommit() })
	e.wantReports(e.started("ses_1"))
}

func TestAModelThatNoProviderHasIsRolledBack(t *testing.T) {
	e := newTrialEnv(t)
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{"claude-code": {ProviderModels: []string{"m1"}}})
	e.firstTurn()
	e.change()
	e.refused(3)
	answers(e.asked("m1"))
	e.refused(1)
	missing := remedy.NoProvider("m2", "claude-code")
	e.wantReports(&linkv1.ReportVersionRequest{Commit: e.bad.GetLive().GetCommit(), SessionId: "ses_1", Error: &corev1.HarnessError{Type: "model_unavailable", Message: missing}})
	e.wantNews(e.failed(e.bad, 1, missing), e.failed(e.bad, 2, missing), e.failed(e.bad, 3, missing), e.failed(e.bad, 4, missing))
}

func TestAPieceOfTextProvesAVersion(t *testing.T) {
	for _, tt := range []struct {
		name  string
		event adapter.Event
		sign  bool
	}{
		{"text", on("main", &corev1.MessagePartialData{MessageId: "s", Kind: "assistant.text", Text: "H"}), true},
		{"reasoning", on("main", &corev1.MessagePartialData{MessageId: "s", Kind: "assistant.reason", Text: "H"}), true},
		{"a retry", on("main", &corev1.SessionErrorRaisedData{Type: "model_unavailable", Message: "Overloaded", Retrying: true}), false},
		{"a subagent", on("sub", &corev1.MessagePartialData{MessageId: "s", Kind: "assistant.text", Text: "H"}), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newTrialEnv(t)
			e.change()
			e.asked("m2").Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), tt.event)
			if tt.sign {
				e.wantReports(e.started("ses_1"))
			} else {
				e.wantReports()
			}
			if on := e.trying(); on == tt.sign {
				t.Fatalf("the trial goes on: %v", on)
			}
		})
	}
}

func TestAQuestionThatGetsNoWordIsAFailedAttempt(t *testing.T) {
	e := newTrialEnv(t)
	e.change()
	e.asked("m2").Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	_ = e.asked("m2").Close()
	e.asked("m2").Emit(turnStarted(types.OriginUser), on("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Message: "slow down"}), turnEnded(types.OutcomeCompleted))
	answers(e.asked("m1"))
	_ = e.asked("m2").Close()
	silent, ended := "The turn ended without a word of the model.", "The harness ended without a word of the model."
	e.wantReports(e.didNotStart(ended))
	e.wantNews(e.failed(e.bad, 1, silent), e.failed(e.bad, 2, ended), e.failed(e.bad, 3, silent), e.failed(e.bad, 4, ended))
}

func TestTheLastGoodVersionFailsAsWell(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	down := func(a *fakeadapter.Adapter) {
		code := 401
		a.Emit(turnStarted(types.OriginUser), on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "auth_failed", Message: "invalid x-api-key", HttpStatus: proto.Int64(int64(code))}}))
	}
	silent := func(a *fakeadapter.Adapter) { a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted)) }
	for turn, ends := range []struct {
		how  func(*fakeadapter.Adapter)
		news []string
	}{
		{down, []string{"session.error.raised main", "session.turn.ended main failed auth_failed summary=null"}},
		{silent, []string{"session.turn.ended main completed"}},
	} {
		m := e.gw.UserText("ses_1", "go on")
		e.waitKnown("ses_1", m)
		e.failThreeTimes("m2", down)
		e.failThreeTimes("m1", down)
		e.starts(a, "m2", m)
		ends.how(a)
		e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", "main") == turn+2 })
		e.wantNews(append([]string{
			"message.queued user.text go on",
			e.failed(e.bad, 1, "invalid x-api-key"),
			e.failed(e.bad, 2, "invalid x-api-key"),
			e.failed(e.bad, 3, "invalid x-api-key"),
			"session.turn.started main origin=user",
			"message.accepted main " + m,
		}, ends.news...)...)
	}
	f := findEvent(e.env, "agent.commit.start_failed", "").GetData().GetAgentCommitStartFailed()
	if f.GetError().GetType() != "auth_failed" || f.GetError().GetHttpStatus() != 401 {
		t.Errorf("the attempt's error is %v", f.GetError())
	}

	m := e.gw.UserText("ses_1", "still?")
	e.failThreeTimes("m2", down)
	e.failThreeTimes("m1", down)
	e.wantReports()
	e.starts(a, "m2", m)
	a.Emit(turnStarted(types.OriginUser), textMessage("main", "hi"), turnEnded(types.OutcomeCompleted))
	e.wantReports(e.started("ses_1"))
	e.starts(a, "m2", e.gw.UserText("ses_1", "And now?"))
}

func TestWithoutALastGoodVersionATurnFailsAtOnce(t *testing.T) {
	e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
	e.bad = e.version("m1", "The first version")
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	e.starts(a, "m1", m)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), crash(noModule))
	e.wantNews("message.queued user.text hello", "session.thread.started main", "session.turn.started main origin=user", "message.accepted main "+m,
		"session.error.raised main", "session.turn.ended main failed harness_failed summary=null")
	e.wantReports()
	m = e.gw.UserText("ses_1", "again")
	e.starts(a, "m1", m)
	a.Emit(turnStarted(types.OriginUser), textMessage("main", "hi"))
	e.wantReports(e.started("ses_1"))
	e.gw.Wait(func() bool { return e.inUse().Good != nil })
}

func TestASessionSaysNothingOfAChangeThatItsOwnSettingsCover(t *testing.T) {
	e := newTrialEnv(t)
	e.gw.Wait(func() bool { return e.knows("ses_1") })
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("mine")})
	e.gw.Wait(func() bool { return e.sessionModel("ses_1") == "mine" })
	e.change()
	m := e.gw.UserText("ses_1", "go on")
	a := e.op.Next(t)
	e.starts(a, "mine", m)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), crash(noModule))
	e.wantNews("session.config.updated", "message.queued user.text go on", "session.thread.started main", "session.turn.started main origin=user",
		"message.accepted main "+m, "session.error.raised main", "session.turn.ended main failed harness_failed summary=null")
	m = e.gw.UserText("ses_1", "again")
	e.starts(a, "mine", m)
	a.Emit(turnStarted(types.OriginUser), textMessage("main", "hi"))
	e.gw.WaitLog("ses_1", "message.created main assistant.text")
	e.wantReports()
	if e.trying() {
		t.Error("the version is tried for nobody")
	}

	e.gw.OpenSession("ses_2", "")
	answers(e.asked("m2"))
	e.wantReports(e.started("ses_2"))
}

func (e *trialEnv) sessionModel(id string) (model string) {
	done := make(chan struct{})
	e.d.post(func() { model = e.d.sessions[id].state.GetConfig().GetModel(); close(done) })
	<-done
	return model
}

func TestAnAttemptMayTakeThreeMinutesInAll(t *testing.T) {
	for _, at := range []string{"opening", "handed over", "accepted", "started"} {
		t.Run(at, func(t *testing.T) {
			e := newTrialEnv(t)
			gate := make(chan struct{})
			if at == "opening" {
				e.op.SetGate(gate)
			}
			e.change()
			var a *fakeadapter.Adapter
			if at == "opening" {
				<-e.op.Started
			} else {
				var call *fakeadapter.Call
				if a, call = e.question("m2"); at != "handed over" {
					call.Return(nil)
				} else {
					defer call.Return(nil)
				}
				if at == "started" {
					a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
				}
			}
			e.clk.Advance(3*time.Minute - time.Second)
			e.noMoreNews()
			e.clk.Advance(time.Second)
			if at == "opening" {
				e.op.SetGate(nil)
				close(gate)
				a = e.op.NextTrial(t)
			}
			b := e.asked("m1")
			e.closes(a)
			a.Emit(textMessage("main", "too late"))
			answers(b)
			e.asked("m2")
			e.clk.Advance(time.Minute)
			e.wantReports(e.didNotStart(noWord))
			e.wantNews(e.failed(e.bad, 1, noWord), e.failed(e.bad, 2, noWord))
		})
	}
}

func TestTheThreeMinutesEndBetweenTwoAttempts(t *testing.T) {
	e := newTrialEnv(t)
	e.change()
	a := e.asked("m2")
	e.clk.Advance(time.Minute)
	gate := make(chan struct{})
	e.op.SetGate(gate)
	<-e.op.Started
	a.Emit(turnStarted(types.OriginUser), crash(noModule))
	<-e.op.Started
	e.clk.Advance(2 * time.Minute)
	e.op.SetGate(nil)
	close(gate)
	e.closes(e.op.NextTrial(t))
	late := noWord + " The last error: " + noModule
	e.wantNews(e.failed(e.bad, 1, noModule), e.failed(e.bad, 2, late))
	answers(e.asked("m1"))
	e.asked("m2")
	e.clk.Advance(time.Minute)
	e.wantReports(e.didNotStart(late))
	e.wantNews(e.failed(e.bad, 3, late))
}

func TestTheThreeMinutesEndWhileTheHarnessTriesAgain(t *testing.T) {
	e := newTrialEnv(t)
	e.change()
	overloaded := 529
	a := e.asked("m2")
	a.Emit(turnStarted(types.OriginUser),
		on("main", &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "connection refused", Retrying: true}),
		on("main", &corev1.SessionErrorRaisedData{Type: "model_unavailable", Message: "overloaded", Retrying: true, HttpStatus: proto.Int64(int64(overloaded))}),
		on("sub", &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "a subagent's own", Retrying: true}))
	e.clk.Advance(3 * time.Minute)
	answers(e.asked("m1"))
	e.asked("m2").Emit(turnStarted(types.OriginUser), on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "auth_failed", Message: "this key has expired"}}))
	late := noWord + " The last error: overloaded (HTTP 529)"
	e.wantReports(&linkv1.ReportVersionRequest{Commit: e.bad.GetLive().GetCommit(), SessionId: "ses_1", Error: &corev1.HarnessError{Type: "auth_failed", Message: "this key has expired"}})
	e.wantNews(e.failed(e.bad, 1, late), e.failed(e.bad, 2, "this key has expired"))
	if log := e.gw.Log(); !slices.ContainsFunc(log, func(l fakegateway.Logged) bool {
		f := l.Event.GetData().GetAgentCommitStartFailed().GetError()
		return f.GetType() == "model_unavailable" && f.GetHttpStatus() == int64(overloaded)
	}) {
		t.Errorf("no attempt has the type and the status of the error before the time ran out: %v", log)
	}
}

func TestTheLastGoodVersionHasThreeMinutesAsWell(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	m := e.gw.UserText("ses_1", "go on")
	e.waitKnown("ses_1", m)
	e.asked("m2")
	e.clk.Advance(3 * time.Minute)
	b := e.asked("m1")
	e.clk.Advance(3*time.Minute - time.Second)
	e.noCall(a)
	e.clk.Advance(time.Second)
	e.closes(b)
	e.starts(a, "m2", m)
	e.wantReports()
}

func TestOneMoreAttemptMayTakeAMinute(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	m := e.gw.UserText("ses_1", "go on")
	e.waitKnown("ses_1", m)
	e.asked("m2")
	e.clk.Advance(3 * time.Minute)
	good := e.asked("m1")
	e.clk.Advance(3*time.Minute - time.Second)
	answers(good)
	again := e.asked("m2")
	e.clk.Advance(time.Minute - time.Second)
	e.noCall(a)
	e.wantReports()
	e.clk.Advance(time.Second)
	e.closes(again)
	e.starts(a, "m1", m)
	e.wantReports(e.didNotStart(noWord))
}

func TestAnOutageThatEndsDuringATrialTakesNothingBack(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	m := e.gw.UserText("ses_1", "go on")
	e.waitKnown("ses_1", m)
	e.failThreeTimes("m2", overloaded)
	overloaded(e.asked("m1"))
	answers(e.asked("m1"))
	answers(e.asked("m2"))
	e.wantReports(e.started("ses_1"))
	e.starts(a, "m2", m)
	a.Emit(turnStarted(types.OriginUser), textMessage("main", "done"), turnEnded(types.OutcomeCompleted))
	e.wantNews(
		"message.queued user.text go on",
		e.failed(e.bad, 1, "overloaded"),
		e.failed(e.bad, 2, "overloaded"),
		e.failed(e.bad, 3, "overloaded"),
		"session.turn.started main origin=user",
		"message.accepted main "+m,
		"message.created main assistant.text",
		"session.turn.ended main completed",
	)
	e.wantReports(e.started("ses_1"))
	if use := e.inUse(); use.Live.Commit != e.bad.GetLive().GetCommit() || use.Good.Commit != use.Live.Commit {
		t.Errorf("%.7s is live and %.7s is the last good version, want %.7s", use.Live.Commit, use.Good.Commit, e.bad.GetLive().GetCommit())
	}
}

func TestAStopDuringATrial(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	tried := e.asked("m2")
	m := e.gw.UserText("ses_1", "go on")
	stop := e.gw.UserStop("ses_1")
	e.wantNews("message.queued user.text go on", "message.queued user.stop", "message.accepted main "+stop, "message.cancelled "+m+" stopped")
	if tried.Closed() {
		t.Fatal("a session's stop ends the trial")
	}
	later := e.gw.UserText("ses_1", "and this")
	answers(tried)
	e.starts(a, "m2", later)
}

func TestOnlyTheSessionsThatTheVersionChangesWait(t *testing.T) {
	e := newTrialEnv(t)
	e.gw.OpenSession("ses_2", "")
	e.gw.SetSessionSettings("ses_2", &corev1.Config{Model: proto.String("mine")})
	a := e.firstTurn()
	a.Emit(turnStarted(types.OriginHarness))
	e.gw.Wait(func() bool { return countType(e.env, "session.turn.started", "main") == 2 })
	e.change()
	tried := e.asked("m2")
	m := e.gw.UserText("ses_2", "hello")
	e.starts(e.op.Next(t), "mine", m)
	steer := e.gw.UserText("ses_1", "be quick")
	if c := a.NextCall(t); c.Method != "Deliver" || !slices.Equal(c.IDs(), []string{steer}) {
		t.Fatalf("call %s %v, want the message in the turn that runs", c.Method, c.IDs())
	} else {
		c.Return(nil)
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	compact := e.gw.UserCompact("ses_1")
	e.waitKnown("ses_1", compact)
	e.noCall(a)
	answers(tried)
	if c := a.NextCall(t); c.Method != "Compact" || a.State().GetModel() != "m2" {
		t.Fatalf("%s on %s", c.Method, a.State().GetModel())
	}
}

func TestANewerVersionHasATrialOfItsOwn(t *testing.T) {
	for _, during := range []string{"the attempts", "the last good version", "one more attempt"} {
		t.Run(during, func(t *testing.T) {
			e := newTrialEnv(t)
			a := e.firstTurn()
			e.change()
			var news []string
			fail := func(n int) {
				overloaded(e.asked("m2"))
				news = append(news, e.failed(e.bad, n, "overloaded"))
			}
			fail(1)
			old := (*fakeadapter.Adapter)(nil)
			if during == "the attempts" {
				old = e.asked("m2")
			} else {
				fail(2)
				fail(3)
				old = e.asked("m1")
			}
			if during == "one more attempt" {
				answers(old)
				old = e.asked("m2")
			}
			e.settle()
			failed := e.version("m3", "another flag")
			for n := 1; n <= 3; n++ {
				e.asked("m3").Emit(turnStarted(types.OriginUser), crash("Error: bad flag"))
				news = append(news, e.failed(failed, n, "Error: bad flag"))
			}
			e.closes(old)
			e.wantNews(news...)
			m := e.gw.UserText("ses_1", "go on")
			answers(e.asked("m1"))
			e.asked("m3").Emit(turnStarted(types.OriginUser), crash("Error: bad flag"))
			e.starts(a, "m1", m)
			e.wantReports(&linkv1.ReportVersionRequest{Commit: failed.GetLive().GetCommit(), SessionId: "ses_1", Error: didNotStart("Error: bad flag")})
		})
	}
}

// unsure is a trial in which no version gets an answer: the session goes over to the live one, whose first turn has none
// either, so the trial begins again.
func (e *trialEnv) unsure(a *fakeadapter.Adapter) {
	e.t.Helper()
	e.change()
	e.failThreeTimes("m2", overloaded)
	e.failThreeTimes("m1", overloaded)
	e.waitApplied("ses_1", 2)
	a.Emit(turnStarted(types.OriginHarness), crash("overloaded"))
}

func TestAWordInASessionProvesTheVersion(t *testing.T) {
	for _, during := range []string{"the attempts", "the last good version", "one more attempt", "the report"} {
		t.Run(during, func(t *testing.T) {
			e := newTrialEnv(t)
			e.gw.KeepFailedVersions()
			a := e.firstTurn()
			e.unsure(a)
			a.Emit(turnStarted(types.OriginHarness))
			e.gw.Wait(func() bool { return countType(e.env, "session.turn.started", "main") == 3 })
			reports := []*linkv1.ReportVersionRequest{e.started("ses_1")}
			tried := (*fakeadapter.Adapter)(nil)
			if during == "the attempts" {
				tried = e.asked("m2")
			} else {
				e.failThreeTimes("m2", overloaded)
				tried = e.asked("m1")
			}
			if during == "one more attempt" || during == "the report" {
				answers(tried)
				tried = e.asked("m2")
			}
			if during == "the report" {
				reports = slices.Insert(reports, 0, e.didNotStart("overloaded"))
				overloaded(tried)
				e.wantReports(reports[0])
			}
			a.Emit(textMessage("main", "A command has ended."), turnEnded(types.OutcomeCompleted))
			e.wantReports(reports...)
			e.closes(tried)
			e.starts(a, "m2", e.gw.UserText("ses_1", "go on"))
			e.wantReports(reports...)
		})
	}
}

func TestATrialBeginsAgainInANewDaemon(t *testing.T) {
	for _, start := range []linkv1.Start{linkv1.Start_START_CRASH, linkv1.Start_START_REBOOT} {
		t.Run(start.String(), func(t *testing.T) {
			e := newTrialEnv(t)
			e.firstTurn()
			e.change()
			overloaded(e.asked("m2"))
			tried := e.asked("m2")
			e.wantNews(e.failed(e.bad, 1, "overloaded"))
			m := e.gw.UserText("ses_1", "go on")
			e.settle()
			e.boot(start)
			if !tried.Closed() {
				t.Error("the trial's harness outlives the daemon")
			}
			overloaded(e.asked("m2"))
			answers(e.asked("m2"))
			e.starts(e.op.Next(t), "m2", e.inherited(m))
			want := []string{"message.queued user.text go on", e.failed(e.bad, 1, "overloaded")}
			if start == linkv1.Start_START_REBOOT {
				want = slices.Insert(want, 1, "agent.sandbox.rebooted")
			}
			e.wantNews(want...)
			e.wantReports(e.started("ses_1"))
		})
	}
}

func TestAPlannedExitDuringATrial(t *testing.T) {
	e := newTrialEnv(t)
	e.firstTurn()
	e.change()
	tried := e.asked("m2")
	m := e.gw.UserText("ses_1", "go on")
	e.waitKnown("ses_1", m)
	e.d.Restart()
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("the daemon ended with %v", err)
	}
	if got := e.gw.Queued("ses_1"); !tried.Closed() || !slices.Equal(got, []string{m}) {
		t.Fatalf("closed %v, queued %v, want the message", tried.Closed(), got)
	}
	e.boot(linkv1.Start_START_RESTART)
	answers(e.asked("m2"))
	e.starts(e.op.Next(t), "m2", e.inherited(m))
}

func TestATrialGoesOnWithoutTheGateway(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	m := e.gw.UserText("ses_1", "go on")
	overloaded(e.asked("m2"))
	b := e.asked("m2")
	e.reconnect()
	e.gw.FailVersionReports(status.Error(codes.Unavailable, "down"))
	answers(b)
	e.starts(a, "m2", m)
	e.wantReports()
	e.gw.FailVersionReports(nil)
	e.gw.Wait(func() bool { e.clk.Advance(time.Second); return len(e.gw.VersionReports()) > 0 })
	e.wantReports(e.started("ses_1"))
}

func TestAReportWaitsUntilTheLogHasTheAttempts(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	e.change()
	e.gw.HoldAcks(true)
	e.fails("m2", overloaded)
	e.gw.Wait(func() bool { return countType(e.env, "agent.commit.start_failed", "") == 4 })
	e.wantReports()
	e.starts(a, "m1", e.gw.UserText("ses_1", "go on"))
	e.reconnect()
	e.wantReports()
	e.gw.HoldAcks(false)
	e.wantReports(e.didNotStart("overloaded"))
}

func TestAPlannedExitWaitsForTheReport(t *testing.T) {
	for _, works := range []bool{true, false} {
		t.Run(fmt.Sprintf("the version works %v", works), func(t *testing.T) {
			e := newTrialEnv(t)
			e.firstTurn()
			e.change()
			e.gw.FailVersionReports(status.Error(codes.Unavailable, "down"))
			report := e.started("ses_1")
			if works {
				answers(e.asked("m2"))
			} else {
				e.fails("m2", overloaded)
				report = e.didNotStart("overloaded")
			}
			e.gw.Wait(func() bool {
				reports := make(chan bool, 1)
				return e.d.post(func() { reports <- e.d.found != nil }) && <-reports
			})
			e.d.Restart()
			if !e.runningStill() {
				t.Fatal("the daemon ended, and its report is lost")
			}
			e.gw.FailVersionReports(nil)
			if err := e.exited(time.Second); !errors.Is(err, ErrRestart) {
				t.Fatalf("the daemon ended with %v", err)
			}
			e.wantReports(report)
		})
	}
}

func TestNobodyWaitsForTheGatewayToGoBack(t *testing.T) {
	for name, refusal := range map[string]error{"refused": status.Error(codes.FailedPrecondition, "the agent has another entry of that name"), "kept": nil} {
		t.Run(name, func(t *testing.T) {
			e := newTrialEnv(t)
			e.gw.KeepFailedVersions()
			a := e.firstTurn()
			e.change()
			e.gw.OpenSession("ses_2", "")
			m, other := e.gw.UserText("ses_1", "go on"), e.gw.UserText("ses_2", "hello")
			e.waitKnown("ses_2", other)
			e.gw.FailVersionReports(refusal)
			e.fails("m2", overloaded)
			e.starts(a, "m1", m)
			e.starts(e.op.Next(t), "m1", other)
			e.gw.Wait(func() bool { return e.gw.VersionReports() != nil || e.logged("daemon: reporting a version") })
			a.Emit(turnStarted(types.OriginUser), crash("overloaded"))
			e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
			e.starts(a, "m1", e.gw.UserText("ses_1", "again"))
			if e.trying() || e.inUse().Live.Commit != e.bad.GetLive().GetCommit() {
				t.Errorf("a trial runs: %v, and %s is live", e.trying(), e.inUse().Live.Commit)
			}
		})
	}
}

func (e *trialEnv) told(rule string) *linkv1.AgentLive {
	al := e.gw.SetVersion(func(v *linkv1.Version) {
		v.Definition.Instructions, v.Definition.Config = rule, &corev1.Config{Model: proto.String("m1")}
	})
	if e.d != nil {
		e.waitUse(al)
	}
	return al
}

func newToldEnv(t *testing.T) *trialEnv {
	e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
	e.good = e.told("Be brief.\n")
	e.gw.SetGood(e.good.GetLive().GetCommit())
	return e
}

func (e *trialEnv) tellsHarness(a *fakeadapter.Adapter, rule string) {
	e.t.Helper()
	if got := e.env.told(a); !strings.HasSuffix(got, rule) {
		e.t.Errorf("the harness was told %q, want %q at its end", got, rule)
	}
}

func TestWhatATrialStartsWith(t *testing.T) {
	e := newToldEnv(t)
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{"claude-code": {ProviderModels: []string{"m1"}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "You are a clerk.")
	e.bad = e.told("Be kind.\n")

	a := e.asked("m1")
	home := a.Launch.Home
	if filepath.Dir(home) != e.homeRoot || a.Launch.ToolServer != nil || a.Launch.WorkDir != e.workspace || a.Opts.SystemPrompt != "You are a clerk." {
		t.Errorf("the trial's harness has %+v, %+v", a.Launch, a.Opts)
	}
	if m := a.Launch.Model; m == nil || m.Session != "ses_1" || !strings.HasSuffix(m.BaseURL, "/models/ses_1") {
		t.Errorf("the trial's model calls go to %+v, want the session's own endpoint, which counts them as its usage", m)
	}
	e.tellsHarness(a, "Be kind.\n")
	if _, err := os.Stat(home); err != nil {
		t.Errorf("during the trial: %v", err)
	}
	answers(a)
	e.wantReports(e.started("ses_1"))
	e.gone(home)

	m := e.gw.UserText("ses_1", "hello")
	b := e.op.Next(t)
	if e.starts(b, "m1", m); b.Launch.Home == home || b.Opts.Conversation != nil {
		t.Errorf("the session's own harness has %+v, %+v", b.Launch, b.Opts)
	}
}

func (e *env) gone(home string) {
	e.t.Helper()
	e.gw.Wait(func() bool { _, err := os.Stat(home); return errors.Is(err, os.ErrNotExist) })
}

func TestTheHomeOfATrialThatWasKilledIsDeleted(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	home := filepath.Join(e.homeRoot, trialHome)
	if err := errors.Join(os.Mkdir(home, 0o755), os.WriteFile(filepath.Join(home, "state.sqlite"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	e.boot(linkv1.Start_START_CRASH)
	e.gone(home)
}

func TestASessionStaysOnItsVersionDuringATrial(t *testing.T) {
	for _, works := range []bool{true, false} {
		t.Run(fmt.Sprintf("the version works %v", works), func(t *testing.T) {
			e := newToldEnv(t)
			e.boot(linkv1.Start_START_FIRST_BOOT)
			e.gw.OpenSession("ses_1", "")
			a := e.firstTurn()
			a.Emit(turnStarted(types.OriginHarness))
			e.gw.Wait(func() bool { return countType(e.env, "session.turn.started", "main") == 2 })
			e.bad = e.gw.SetVersion(func(v *linkv1.Version) {
				v.Definition.Instructions, v.Definition.Config = "Be kind.\n", &corev1.Config{Model: proto.String("m2")}
			})
			tried := e.asked("m2")

			own := e.gw.SetSessionSettings("ses_1", &corev1.Config{Effort: proto.String("high")})
			if ev := e.waitApplied("ses_1", 2); ev.GetCause() != own || ev.GetData().GetSessionConfigApplied().GetCommit() != e.good.GetLive().GetCommit() {
				t.Fatalf("the session's own change during the trial is applied as %v", ev)
			}
			if got := a.Sets(); len(got) != 1 || got[0].GetModel() != "m1" || got[0].GetEffort() != "high" {
				t.Fatalf("during the trial the session's harness gets %v", got)
			}
			a.Emit(turnEnded(types.OutcomeCompleted))
			e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", "main") == 2 })
			m := e.gw.UserText("ses_1", "go on")
			e.waitKnown("ses_1", m)
			e.noCall(a)
			if works {
				answers(tried)
				b := e.op.Next(t)
				e.tellsHarness(b, "Be kind.\n")
				e.starts(b, "m2", m)
				if ev := e.waitApplied("ses_1", 3); ev.GetCause() != e.bad.GetCause() || ev.GetData().GetSessionConfigApplied().GetCommit() != e.bad.GetLive().GetCommit() {
					t.Errorf("after the trial the version is applied as %v", ev)
				}
				return
			}
			overloaded(tried)
			overloaded(e.asked("m2"))
			overloaded(e.asked("m2"))
			answers(e.asked("m1"))
			overloaded(e.asked("m2"))
			e.starts(a, "m1", m)
			e.tellsHarness(a, "Be brief.\n")
			for _, ev := range e.applied("ses_1") {
				if ev.GetData().GetSessionConfigApplied().GetCommit() == e.bad.GetLive().GetCommit() {
					t.Errorf("the session ran on the version that did not start: %v", ev)
				}
			}
			if got := a.Sets(); slices.ContainsFunc(got, func(c *corev1.Config) bool { return c.GetModel() != "m1" || c.GetEffort() != "high" }) {
				t.Errorf("the session's harness got %v", got)
			}
		})
	}
}

func TestEachHarnessInUseIsTried(t *testing.T) {
	e := newTrialEnv(t)
	e.gw.OpenHarnessSession("ses_2", "codex", "")
	e.gw.OpenHarnessSession("ses_3", "pi", "")
	e.gw.OpenHarnessSession("ses_4", "pi", "")
	e.gw.OpenHarnessSession("ses_5", "native", "")
	for _, id := range []string{"ses_2", "ses_3", "ses_4", "ses_5"} {
		e.gw.Wait(func() bool { return e.knows(id) })
	}
	e.change()
	once := func() {
		t.Helper()
		var tried []string
		for range 4 {
			a := e.asked("m2")
			tried = append(tried, string(a.Harness))
			overloaded(a)
		}
		slices.Sort(tried)
		if want := []string{"claude-code", "codex", "native", "pi"}; !slices.Equal(tried, want) {
			t.Fatalf("tried on %v, want %v", tried, want)
		}
	}
	once()
	for {
		if a := e.asked("m1"); a.Harness == "claude-code" {
			answers(a)
			break
		} else {
			overloaded(a)
		}
	}
	e.wantReports()
	once()
	e.gw.Wait(func() bool { return len(e.gw.VersionReports()) == 1 })
}

func (e *env) knows(session string) bool {
	known := make(chan bool, 1)
	return e.d.post(func() { known <- e.d.sessions[session] != nil }) && <-known
}

func TestASessionThatWaitsIsTriedFirst(t *testing.T) {
	e := &trialEnv{env: newEnvOnly(t, types.Capabilities{HarnessTurns: true})}
	e.good = e.version("m1", "The first version")
	e.gw.SetGood(e.good.GetLive().GetCommit())
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	a := e.firstTurn()
	e.gw.OpenSession("ses_2", "")
	e.gw.Wait(func() bool { return e.knows("ses_2") })
	a.Emit(turnStarted(types.OriginHarness))
	m := e.gw.UserText("ses_1", "go on")
	e.waitKnown("ses_1", m)
	e.change()
	answers(e.asked("m2"))
	e.wantReports(e.started("ses_1"))
}

func TestASessionWhoseDirectoryIsGoneSaysNothingOfAVersion(t *testing.T) {
	e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
	e.good = e.version("m1", "The first version")
	e.gw.SetGood(e.good.GetLive().GetCommit())
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSessionIn("ses_1", "/no/such/directory")
	m := e.gw.UserText("ses_1", "hello")
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	e.news()
	e.change()
	why := "the session's working directory /no/such/directory does not exist"
	e.wantNews(e.failed(e.bad, 1, why), e.failed(e.bad, 2, why), e.failed(e.bad, 3, why))
	e.wantReports()
	e.gw.OpenSession("ses_2", "")
	m = e.gw.UserText("ses_2", "hello")
	a := e.op.Next(t)
	e.starts(a, "m2", m)
	a.Emit(threadStarted("hs_2"), turnStarted(types.OriginUser), textMessage("main", "hi"))
	e.wantReports(e.started("ses_2"))
}

func TestGoingBackTakesOutAnEnvironmentThatCannotBeRead(t *testing.T) {
	e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
	with := func(env map[string]string) *linkv1.AgentLive {
		return e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Config = &corev1.Config{Env: env} })
	}
	e.good = with(map[string]string{"PADDOCK_TEST_KEEP": "1"})
	e.gw.SetGood(e.good.GetLive().GetCommit())
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	e.wantTurn(a, m)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), textMessage("main", "hi"), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.bad = with(map[string]string{"PADDOCK_TEST_KEEP": "1", "PADDOCK_TEST_KILLS": "yes"})
	killed := func(times int) {
		t.Helper()
		for range times {
			_, call := e.question("fake-model")
			call.Return(errors.New(noModule))
		}
	}
	killed(3)
	e.failThreeTimes("fake-model", overloaded)
	e.waitApplied("ses_1", 2)
	a.FailSet(errors.New(noModule))
	a.Emit(turnStarted(types.OriginHarness), crash(noModule))
	killed(3)
	answers(e.asked("fake-model"))
	killed(1)
	a = e.op.Next(t)
	e.wantTurn(a, e.gw.UserText("ses_1", "go on"))
	if got := a.State().GetEnv(); got["PADDOCK_TEST_KILLS"] != "" || got["PADDOCK_TEST_KEEP"] != "1" {
		t.Fatalf("the last good version runs with %v", got)
	}
}

func TestAChangedEnvironmentIsTriedByAHarnessThatStartsWithIt(t *testing.T) {
	e := newTrialEnv(t)
	e.firstTurn()
	e.bad = e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Config.Env = map[string]string{"PADDOCK_TEST_LEVEL": "2"} })
	a := e.asked("m1")
	if env := a.Now.GetEnv(); env["PADDOCK_TEST_LEVEL"] != "2" || len(a.Sets()) != 0 {
		t.Errorf("the harness that is asked was opened with %v, and was given settings %d times after that", env, len(a.Sets()))
	}
	answers(a)
	e.wantReports(e.started("ses_1"))
	e.gone(a.Launch.Home)
}

func TestSecretsStayOutOfAFailedAttempt(t *testing.T) {
	e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
	e.secretEnv = filepath.Join(t.TempDir(), "secrets")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"GITHUB_TOKEN","value":"ghp_topsecret0123","hosts":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.good = e.version("m1", "The first version")
	e.gw.SetGood(e.good.GetLive().GetCommit())
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	e.firstTurn()
	e.change()
	leaks := func() {
		t.Helper()
		_, call := e.question("m2")
		call.Return(errors.New("bad token ghp_topsecret0123"))
	}
	leaks()
	leaks()
	leaks()
	answers(e.asked("m1"))
	leaks()
	e.gw.Wait(func() bool { return len(e.gw.VersionReports()) == 1 })
	for _, f := range e.gw.Frames() {
		if strings.Contains(f.String(), "topsecret") {
			t.Fatalf("a secret in %v", f)
		}
	}
	if got := e.gw.VersionReports()[0]; strings.Contains(got.String(), "topsecret") || !strings.Contains(got.GetError().GetMessage(), "bad token") {
		t.Fatalf("the report is %v", got)
	}
	if e.logged("topsecret") {
		t.Fatal("a secret in the daemon's log")
	}
}

func TestASubagentThatHasFinishedHoldsBackNothing(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	told := func(text string) *linkv1.AgentLive {
		return e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Instructions = text })
	}
	told("Be brief.\n")
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	a.Emit(on("sub", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("sub", &corev1.SessionTurnStartedData{}))
	e.gw.WaitLog("ses_1", "session.turn.started sub")
	e.waitUse(told("Be kind.\n"))
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	m := e.gw.UserText("ses_1", "while it works")
	e.wantTurn(a, m)
	a.Emit(turnStarted(types.OriginUser), over("sub", types.OutcomeCompleted), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended sub completed")
	e.gw.Wait(func() bool { return countType(e, "session.turn.ended", "main") == 2 })
	m = e.gw.UserText("ses_1", "once it is done")
	b := e.op.Next(t)
	e.wantTurn(b, m)
	if got := e.told(b); !strings.HasSuffix(got, "Be kind.\n") {
		t.Fatalf("the harness was told %q", got)
	}
}

func TestATurnOnWhatTheHarnessHadBeforeProvesNoVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		config *corev1.Config
		reason types.ErrorType
		why    string
	}{
		"model":  {&corev1.Config{Model: proto.String("m2")}, types.ErrorModelUnavailable, `could not confirm config.model "m2"; choose an available model or retry: no such model`},
		"effort": {&corev1.Config{Model: proto.String("m1"), Effort: proto.String("max")}, types.ErrorHarnessFailed, "could not verify effort max for model m1; choose a supported config.effort or retry"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTrialEnv(t)
			e.op.OnOpen = func(a *fakeadapter.Adapter) {
				a.Refuse("model=m2", errors.New("no such model"))
				a.Offer("m1", "low")
			}
			a := e.firstTurn()
			e.bad = e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Config, v.Message = tc.config, "think harder" })
			turns := 1
			provesNothing := func() {
				t.Helper()
				turns++
				a.Emit(turnStarted(types.OriginHarness), textMessage("main", "a task has ended"), turnEnded(types.OutcomeCompleted))
				e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", "main") == turns })
				e.wantReports()
			}
			e.refused(3)
			good := e.asked("m1")
			provesNothing()
			overloaded(good)
			overloaded(e.asked("m1"))
			overloaded(e.asked("m1"))
			if got := changeJSON(t, e.waitApplied("ses_1", 2), name); !strings.Contains(got, `"error"`) {
				t.Fatalf("applied %s", got)
			}
			provesNothing()
			a.Emit(turnStarted(types.OriginHarness), crash("overloaded"))
			e.refused(3)
			answers(e.asked("m1"))
			e.refused(1)
			e.gw.Wait(func() bool { return len(e.gw.VersionReports()) == 1 })
			if r := e.gw.VersionReports()[0]; r.GetCommit() != e.bad.GetLive().GetCommit() || r.GetError().GetType() != string(tc.reason) || !strings.HasPrefix(r.GetError().GetMessage(), tc.why) {
				t.Errorf("reported %v, want %s: %s", r, tc.reason, tc.why)
			}
		})
	}
}

func TestATrialKeepsTheSandboxAwake(t *testing.T) {
	e := newTrialEnv(t)
	holds := func() []string {
		got := make(chan []string, 1)
		e.d.post(func() { got <- e.d.holds() })
		return <-got
	}
	e.change()
	a := e.asked("m2")
	if got := holds(); !slices.Equal(got, []string{"commit"}) {
		t.Errorf("during a trial it holds %v", got)
	}
	answers(a)
	e.gw.Wait(func() bool { return len(holds()) == 0 })
}
