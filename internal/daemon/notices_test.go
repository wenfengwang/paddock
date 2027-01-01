// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func notices(e *env, sid string) []*linkv1.Event {
	e.settle()
	var out []*linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "message.queued" && l.Event.GetSessionId() == sid && l.Event.GetData().GetMessageQueued().GetMessage().GetKind() == "system" {
			out = append(out, l.Event)
		}
	}
	return out
}

func TestCrashContinuationAtMostOncePerCause(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.running("ses_1")
	e.settle()
	first := findEvent(e, "session.turn.started", "main")

	e.boot(linkv1.Start_START_CRASH)
	e.settle()
	end := findEvent(e, "session.turn.ended", "main")
	if end.GetData().GetSessionTurnEnded().GetReason() != "daemon_crash" {
		t.Fatalf("end %v", end)
	}
	a2 := e.op.Next(t)
	if a2.Opts.Conversation == nil || *a2.Opts.Conversation != "hs_1" {
		t.Fatalf("reopened with %+v", a2.Opts)
	}
	c := a2.NextCall(t)
	ns := notices(e, "ses_1")
	if len(ns) != 1 || ns[0].GetCause() != end.GetId() || ns[0].GetActor().GetKind() != "system" {
		t.Fatalf("notices %v", ns)
	}
	if len(c.Messages) != 1 || c.Messages[0].GetId() != ns[0].GetData().GetMessageQueued().GetMessage().GetId() || c.Messages[0].GetKind() != string(types.KindSystem) {
		t.Fatalf("continuation %v", c.IDs())
	}
	// The user message that arrives first goes into the continuation.
	c.Return(errBoom)
	m := e.gw.UserText("ses_1", "go on")
	c2 := a2.NextCall(t)
	if !slices.Equal(c2.IDs()[1:], []string{m}) || c2.Messages[0].GetKind() != string(types.KindSystem) {
		t.Fatalf("continuation %v", c2.IDs())
	}
	c2.Return(nil)
	a2.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "session.turn.started main origin=user continues")
	cont := findEvent(e, "session.turn.started", "main")
	if cont.GetData().GetSessionTurnStarted().GetContinues() != first.GetTurnId() || cont.GetActor().GetKind() != "system" {
		t.Fatalf("continuation %v", cont)
	}

	// A reconnect queues nothing again.
	e.reconnect()
	e.settle()
	if n := len(notices(e, "ses_1")); n != 1 {
		t.Fatalf("%d notices after a reconnect", n)
	}

	// The continuation is interrupted by the same cause: no second notice.
	e.boot(linkv1.Start_START_CRASH)
	e.settle()
	if mt := e.gw.MainTurn("ses_1"); mt.GetEnd().GetReason() != "daemon_crash" || mt.GetContinuesReason() != "daemon_crash" {
		t.Fatalf("main turn %v", mt)
	}
	if n := len(notices(e, "ses_1")); n != 1 {
		t.Fatalf("%d notices after a second crash", n)
	}
}

// noticed is what the agent reads after a turn of which the log has nothing that it said or did, or something.
func noticed(by string, untouched bool, quote string) string {
	text := "Your previous turn (started at 14:02 UTC) was interrupted by " + by + " Check the current state before you continue."
	if untouched {
		text = "Your previous turn (started at 14:02 UTC) was interrupted before you had answered, by " + by
	}
	if quote != "" {
		text += " This is what you were given last, in case it is missing above:\n\n" + quote
	}
	return text
}

// interrupted cuts off the turn of a session, and wants its notice to have this text.
func (e *env) interrupted(away, back func(*env), want string) {
	e.t.Helper()
	away(e)
	back(e)
	ns := notices(e, "ses_1")
	if len(ns) == 0 || ns[0].GetData().GetMessageQueued().GetMessage().GetSystem().GetReason() != "interrupted" {
		e.t.Fatalf("notices %v", ns)
	}
	if got := noticeOf(ns[0]); got != want {
		e.t.Fatalf("the notice has %d bytes: %.400q\nwant %d: %.400q", len(got), got, len(want), want)
	}
}

// TestEveryNoticeOfAnInterruptionSaysWhatCausedIt: after a hang nobody knows whether the agent has done something.
func TestEveryNoticeOfAnInterruptionSaysWhatCausedIt(t *testing.T) {
	for _, cut := range cuts {
		t.Run(cut.name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			e.running("ses_1")
			e.interrupted(cut.away, cut.back, noticed(cut.by, !strings.Contains(cut.by, "stopped responding"), "hello"))
		})
	}
}

// TestTheNoticeQuotesWhatTheAgentHasNotReactedTo: a harness can die with a message that it has taken and not yet written
// down, so the notice has what the turn took since the agent last said or did something in it. A daemon that ends its
// turns itself knows that, and the next one after a crash has it from the log.
func TestTheNoticeQuotesWhatTheAgentHasNotReactedTo(t *testing.T) {
	gives := func(e *env, a *fakeadapter.Adapter, text string, then ...adapter.Event) {
		m := e.gw.UserText("ses_1", text)
		a.NextCall(e.t).Return(nil)
		e.gw.WaitLog("ses_1", "message.accepted main "+m)
		a.Emit(then...)
		e.settle()
	}
	begins := func(e *env, then ...adapter.Event) *fakeadapter.Adapter {
		a, _ := e.running("ses_1")
		a.Emit(then...)
		e.settle()
		return a
	}
	says, calls := textMessage("main", "hi"), finished("main", message(types.KindAssistantToolCall, "c1", `{"tool":"shell","rawName":"Bash","input":{"command":"make"}}`))
	returns := finished("main", message(types.KindAssistantToolResult, "", `{"tool":"shell","output":"ok","isError":false}`, "c1"))
	plans := finished("main", message(types.KindAssistantPlan, "p1", `{"items":[{"text":"look","status":"pending"}]}`))
	for _, tc := range []struct {
		name      string
		turn      func(e *env)
		untouched bool
		quote     string
	}{
		{"several messages, one with a file", func(e *env) {
			a, c, _ := e.open("ses_1")
			look := e.gw.UserText("ses_1", "look", &corev1.Attachment{Name: "a.png", Path: "/home/user/workspace/.paddock/attachments/msg_a/a.png"})
			e.waitKnown("ses_1", look)
			c.Return(errBoom)
			a.NextCall(e.t).Return(nil)
			a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
			e.gw.WaitLog("ses_1", "message.accepted main "+look)
		}, true, "hello\n\nlook\n\nAttachment: /workspace/.paddock/attachments/msg_a/a.png"},
		{"the agent has said something", func(e *env) { begins(e, says) }, false, ""},
		{"it has called a tool", func(e *env) { begins(e, calls) }, false, ""},
		{"it has asked a question", func(e *env) { ask(e, begins(e), "main", "req-1") }, false, ""},
		{"it has made a plan", func(e *env) { begins(e, plans) }, false, ""},
		{"it was given more at work", func(e *env) { gives(e, begins(e, calls, returns), "stop it") }, false, "stop it"},
		{"it has gone on since", func(e *env) { gives(e, begins(e, calls), "stop it", returns, says) }, false, ""},
		{"a compaction", func(e *env) {
			a := begins(e, says, turnEnded(types.OutcomeCompleted))
			e.gw.UserCompact("ses_1")
			a.NextCall(e.t).Return(nil)
			a.Emit(turnStarted(types.OriginUser))
			e.gw.Wait(func() bool { return countType(e, "session.turn.started", "main") == 2 })
		}, false, ""},
	} {
		for _, cut := range cuts[:2] {
			t.Run(tc.name+"/"+cut.name, func(t *testing.T) {
				e := newEnv(t, fakeadapter.AllCaps)
				tc.turn(e)
				e.interrupted(cut.away, cut.back, noticed(cut.by, tc.untouched, tc.quote))
			})
		}
	}
}

// TestANoticeFitsIntoTheLog: together the messages that a turn has taken can be larger than an event may be.
func TestANoticeFitsIntoTheLog(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	bg := true
	a.Emit(on("bg1", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &bg}), textMessage("main", "hi"), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	first, second := strings.Repeat("x", 5<<20), strings.Repeat("y", 5<<20)
	e.gw.UserText("ses_1", first)
	c := a.NextCall(t)
	e.waitKnown("ses_1", e.gw.UserText("ses_1", second))
	c.Return(errBoom)
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.Wait(func() bool { return countType(e, "session.turn.started", "main") == 2 })
	all := first + "\n\n" + second
	restart := cuts[0]
	e.interrupted(restart.away, restart.back, noticed(restart.by+" Background subagent bg1 is no longer running. Check the current state before you continue.",
		true, all[:resultLimit]+fmt.Sprintf("… (%d bytes in all)", len(all))))
}

func TestNoNoticeForHarnessTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	e.sync()
	m := e.gw.UserText("ses_1", "x")
	a := e.op.Next(t)
	c := a.NextCall(t)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginHarness))
	c.Return(errBoom)
	e.gw.WaitLog("ses_1", "session.turn.started main origin=harness")
	e.boot(linkv1.Start_START_CRASH)
	e.settle()
	if n := len(notices(e, "ses_1")); n != 0 {
		t.Fatalf("%d notices for a harness turn", n)
	}
	_, _ = m, c
}

func (e *env) nextTurn(sid string, a *fakeadapter.Adapter) (*fakeadapter.Adapter, []adapter.Message) {
	e.t.Helper()
	m := e.gw.UserText(sid, "go on")
	if a == nil {
		a = e.op.Next(e.t)
	}
	c := a.NextCall(e.t)
	before := len(c.Messages) - 1
	if c.Method != "StartTurn" || !strings.HasPrefix(c.IDs()[before], m) {
		e.t.Fatalf("call %s %v, want StartTurn with %s at its end", c.Method, c.IDs(), m)
	}
	c.Return(nil)
	if a.Opts.Conversation == nil {
		a.Emit(threadStarted("hs_" + sid))
	}
	a.Emit(turnStarted(types.OriginUser), textMessage("main", "done"), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog(sid, "message.accepted main "+m)
	e.gw.Wait(func() bool { return e.gw.MainTurn(sid).GetEnd() != nil })
	return a, c.Messages[:before]
}

func (e *env) hears(sid string, read []adapter.Message, change, reason string) {
	e.t.Helper()
	all := notices(e, sid)
	var ns []*linkv1.Event
	for _, n := range all {
		if n.GetCause() == change {
			ns = append(ns, n)
		}
	}
	if len(ns) != 1 {
		e.t.Fatalf("notices of %s: %v, want one of %s", sid, all, change)
	}
	m := ns[0].GetData().GetMessageQueued().GetMessage()
	if m.GetSystem().GetReason() != reason || !strings.Contains(m.GetSystem().GetText(), "before this turn") {
		e.t.Fatalf("notice of %s: %v, want one that is %s", sid, m, reason)
	}
	if len(read) != 1 || read[0].GetKind() != string(types.KindSystem) || read[0].GetId() != m.GetId() {
		e.t.Fatalf("%s reads %v in front of the message", sid, read)
	}
}

func (e *env) hearsNothing(sid string, read []adapter.Message) {
	e.t.Helper()
	if len(read) != 0 {
		e.t.Fatalf("%s reads %v in front of the message", sid, read)
	}
}

func TestEverySessionHearsOfAChangedSandboxInItsNextTurn(t *testing.T) {
	for _, reason := range []string{"recreated", "rolled_back"} {
		t.Run(reason, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			for _, sid := range []string{"ses_1", "ses_2", "ses_3"} {
				e.gw.OpenSession(sid, "")
			}
			e.settle()
			change := e.gw.SandboxChange(reason)
			e.gw.OpenSession("ses_later", "")
			e.reconnect()
			quiet := func(turns int) {
				t.Helper()
				e.settle()
				for _, sid := range []string{"ses_1", "ses_2", "ses_3", "ses_later"} {
					if q := e.gw.Queued(sid); len(q) != 0 {
						t.Fatalf("%s has %v queued", sid, q)
					}
				}
				if n := countType(e, "session.turn.started", "main"); n != turns {
					t.Fatalf("%d turns, want %d", n, turns)
				}
			}
			quiet(0)

			one, read := e.nextTurn("ses_1", nil)
			e.hears("ses_1", read, change, reason)
			_, read = e.nextTurn("ses_1", one)
			e.hearsNothing("ses_1", read)

			e.boot(linkv1.Start_START_CRASH)
			quiet(2)
			_, read = e.nextTurn("ses_1", nil)
			e.hearsNothing("ses_1", read)
			two, read := e.nextTurn("ses_2", nil)
			e.hears("ses_2", read, change, reason)

			e.reconnect()
			quiet(4)
			_, read = e.nextTurn("ses_2", two)
			e.hearsNothing("ses_2", read)
			_, read = e.nextTurn("ses_3", nil)
			e.hears("ses_3", read, change, reason)
			_, read = e.nextTurn("ses_later", nil)
			e.hearsNothing("ses_later", read)
		})
	}
}

func TestASandboxOfAnOlderSnapshotGoesOnWithTheConversationItHas(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	a, _ := e.nextTurn("ses_1", nil)
	e.gw.SetHarnessSessionID("ses_1", "hs_after_the_snapshot")
	change := e.gw.SandboxChange("rolled_back")
	e.reconnect()

	e.waitUse(e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Instructions = "Be kind.\n" }))
	tried := e.op.NextTrial(t)
	tried.NextCall(t).Return(nil)
	answers(tried)
	b, read := e.nextTurn("ses_1", nil)
	if has := cmp.Or(b.Opts.Conversation, new(string)); !a.Closed() || *has != "hs_ses_1" {
		t.Errorf("the harness starts again with the conversation %q", *has)
	}
	e.hears("ses_1", read, change, "rolled_back")
	_, read = e.nextTurn("ses_1", b)
	e.hearsNothing("ses_1", read)
	if ns := notices(e, "ses_1"); len(ns) != 1 {
		t.Errorf("notices %v", ns)
	}
}

func TestAContinuedTurnHearsOfTheChangedSandbox(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.running("ses_1")
	e.gw.OpenSession("ses_2", "")
	e.settle()
	change := e.gw.SandboxChange("rolled_back")
	e.boot(linkv1.Start_START_CRASH)
	c := e.op.Next(t).NextCall(t)
	ns := notices(e, "ses_1")
	if len(ns) != 2 || ns[1].GetCause() != change {
		t.Fatalf("notices %v", ns)
	}
	var ids []string
	for i, reason := range []string{"interrupted", "rolled_back"} {
		m := ns[i].GetData().GetMessageQueued().GetMessage()
		if ids = append(ids, m.GetId()); m.GetSystem().GetReason() != reason {
			t.Fatalf("notice %d is %v, want %s", i, m, reason)
		}
	}
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), ids) {
		t.Fatalf("call %s %v, want StartTurn %v", c.Method, c.IDs(), ids)
	}
	if n := len(notices(e, "ses_2")); n != 0 {
		t.Fatalf("%d notices for the session that was idle", n)
	}
}

func TestARecreateIsToldBeforeARollbackThatFollowsIt(t *testing.T) {
	for _, tc := range []struct {
		name, first, then string
		turnBetween       bool
		told              int
	}{
		{"recreated, then rolled back", "recreated", "rolled_back", false, 0},
		{"rolled back, then recreated", "rolled_back", "recreated", false, 1},
		{"rolled back twice", "rolled_back", "rolled_back", false, 1},
		{"recreated and told, then rolled back", "recreated", "rolled_back", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			e.gw.OpenSession("ses_1", "")
			e.settle()
			reasons := []string{tc.first, tc.then}
			changes := []string{e.gw.SandboxChange(tc.first)}
			e.reconnect()
			var a *fakeadapter.Adapter
			var read []adapter.Message
			if tc.turnBetween {
				a, read = e.nextTurn("ses_1", nil)
				e.hears("ses_1", read, changes[0], tc.first)
			}
			changes = append(changes, e.gw.SandboxChange(tc.then))
			e.reconnect()
			a, read = e.nextTurn("ses_1", a)
			e.hears("ses_1", read, changes[tc.told], reasons[tc.told])
			_, read = e.nextTurn("ses_1", a)
			e.hearsNothing("ses_1", read)
		})
	}
}

func TestACompactionLeavesTheNoticeToTheNextTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	e.settle()
	change := e.gw.SandboxChange("rolled_back")
	e.reconnect()
	compact := e.gw.UserCompact("ses_1")
	a := e.op.Next(t)
	c := a.NextCall(t)
	if c.Method != "Compact" || !slices.Equal(c.IDs(), []string{compact}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser), on(types.MainThreadID, &corev1.SessionContextCompactedData{Trigger: "manual"}), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	_, read := e.nextTurn("ses_1", a)
	e.hears("ses_1", read, change, "rolled_back")
}

func TestATurnThatDoesNotStartLeavesTheNoticeToTheNext(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.refuseBadPermissions()
	e.gw.SetConfig(&corev1.Config{Rules: denies(badRule)})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	change := e.gw.SandboxChange("rolled_back")
	e.reconnect()
	e.gw.UserText("ses_1", "first")
	a := e.op.Next(t)
	e.turnFails(a, 1, rulesRefused)
	if ns := notices(e, "ses_1"); len(ns) != 0 {
		t.Fatalf("the turn that did not start took %v", ns)
	}
	e.gw.SetConfig(&corev1.Config{})
	_, read := e.nextTurn("ses_1", a)
	e.hears("ses_1", read, change, "rolled_back")
	_, read = e.nextTurn("ses_1", a)
	e.hearsNothing("ses_1", read)
}

func TestANoticeOnItsWayIsNotWrittenAgain(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	a, _ := e.nextTurn("ses_1", nil)
	change := e.gw.SandboxChange("rolled_back")
	e.reconnect()
	a.BeforeSet(func() { e.gw.SetDown(true) })
	m := e.gw.UserText("ses_1", "go on")
	c := a.NextCall(t)
	if len(c.Messages) != 2 || c.Messages[1].GetId() != m || strings.Contains(strings.Join(e.gw.SessionLog("ses_1"), "\n"), "rolled_back") {
		t.Fatalf("call %v, log %v", c.IDs(), e.gw.SessionLog("ses_1"))
	}
	a.BeforeSet(nil)
	e.comesBack()
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	e.hears("ses_1", c.Messages[:1], change, "rolled_back")
	_, read := e.nextTurn("ses_1", a)
	e.hearsNothing("ses_1", read)
}

// TestConversationLost: a conversation without a turn is gone without a word.
func TestConversationLost(t *testing.T) {
	for _, turns := range []int{1, 0} {
		t.Run(fmt.Sprintf("%d turns", turns), func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			e.gw.OpenSession("ses_1", "")
			for range turns {
				e.nextTurn("ses_1", nil)
			}
			e.gw.SetHarnessSessionID("ses_1", "hs_gone")
			e.boot(linkv1.Start_START_CRASH)
			e.op.FailNext(fmt.Errorf("%w: it is not there", types.ErrConversationLost))
			m := e.gw.UserText("ses_1", "hello")
			a := e.op.Next(t)
			if a.Opts.Conversation != nil {
				t.Fatalf("reopened with %v", *a.Opts.Conversation)
			}
			if lost := e.logged("the conversation is lost", "it is not there"); lost != (turns > 0) {
				t.Errorf("the log says so and why: %v", lost)
			}
			c, ns := a.NextCall(t), notices(e, "ses_1")
			if len(ns) != turns || len(c.Messages) != turns+1 || c.Messages[turns].GetId() != m {
				t.Fatalf("call %v, notices %v", c.IDs(), ns)
			}
			for i, n := range ns {
				if n.GetData().GetMessageQueued().GetMessage().GetSystem().GetReason() != "conversation_lost" || n.Cause != nil || c.Messages[i].GetKind() != string(types.KindSystem) {
					t.Errorf("notice %v", n)
				}
			}
		})
	}
}

// TestContinuationOfAHarnessThatCannotOpenFails: a continuation whose
// harness cannot be opened is a turn that cannot start; it ends failed with
// the notice, so the session does not wait for it.
func TestContinuationOfAHarnessThatCannotOpenFails(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.running("ses_1")
	e.settle()
	e.op.FailNext(errBoom)
	e.boot(linkv1.Start_START_CRASH)
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	if got := startError(t, e, findEvent(e, "session.turn.ended", "main"), "harness_failed"); got != errBoom.Error() {
		t.Errorf("turn error %q", got)
	}
	ns := notices(e, "ses_1")
	if len(ns) != 1 {
		t.Fatalf("notices %v", ns)
	}
	if acc := acceptedOf(e, ns[0].GetData().GetMessageQueued().GetMessage().GetId()); acc == nil {
		t.Fatal("the notice was not accepted")
	}
	var origin string
	for _, l := range e.gw.Log() {
		if l.Type() == "session.turn.started" {
			origin = l.Event.GetData().GetSessionTurnStarted().GetOrigin()
		}
	}
	if origin != "system" {
		t.Errorf("origin %q", origin)
	}
}
