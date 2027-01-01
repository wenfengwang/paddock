// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"reflect"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	"go.paddockai.dev/agentsdk/types"
)

func errorOf(r errorRaised) types.TurnError {
	out := types.TurnError{Type: types.ErrorType(r.Type), Message: r.Message}
	if r.HttpStatus != nil {
		status := int(*r.HttpStatus)
		out.HTTPStatus = &status
	}
	return out
}

func failedWith(t *testing.T, a *session, want types.TurnError) turnEnded {
	t.Helper()
	ev := a.Wait("the turn's end", mainTurnEnded)
	if !isFailed(ev) || !reflect.DeepEqual(failure(ev), want) {
		t.Errorf("the turn ended %+v, want failed with %+v", ev, want)
	}
	return ev.Data.(turnEnded)
}

func TestRunFailureCause(t *testing.T) {
	for _, tt := range []struct {
		name, line, want string
	}{
		{"errors", `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"","errors":["first","second"],"user_message_uuids":["m1"]}`, "first; second"},
		{"result text", `{"type":"result","subtype":"success","is_error":true,"result":"Prompt is too long","user_message_uuids":["m1"]}`, "Prompt is too long"},
		{"subtype", `{"type":"result","subtype":"error_max_turns","is_error":true,"result":"","user_message_uuids":["m1"]}`, "Claude Code reported the run failed without a reason."},
		{"empty errors", `{"type":"result","subtype":"success","is_error":true,"result":"denied","errors":[""," "],"user_message_uuids":["m1"]}`, "denied"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.recv(tt.line)
			e.process(tr, fakeharness.Invocation{})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "hi")); err != nil {
				t.Fatal(err)
			}
			if failed := failedWith(t, a, types.TurnError{Type: types.ErrorHarnessFailed, Message: tt.want}); failed.Summary != nil {
				t.Error("fabricated summary for a result without statistics")
			}
		})
	}
}

// TestCauseIsTheLastRunsError: a turn of two CLI runs fails with the last
// run's error, not with an error an earlier run raised, and completes when
// the last run succeeds after an earlier run failed.
func TestCauseIsTheLastRunsError(t *testing.T) {
	for _, last := range []string{"failed", "success"} {
		t.Run(last, func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.sendUser("m2")
			tr.lifecycle("m2", "queued")
			tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"error":"overloaded","message":{"id":"msg_1","content":[{"type":"text","text":"API Error: Overloaded"}]}}`)
			tr.result("error_during_execution", "m1")
			tr.init()
			tr.echo("m2")
			if last == "failed" {
				tr.recv(`{"type":"result","subtype":"error_max_turns","is_error":true,"result":"","errors":["Reached the maximum number of turns (3)"],"user_message_uuids":["m2"]}`)
			} else {
				tr.result("success", "m2")
			}
			e.process(tr, fakeharness.Invocation{})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "hi")); err != nil {
				t.Fatal(err)
			}
			a.Wait("TurnStarted", on[turnStarted](""))
			if err := a.Deliver(text("m2", "more")); err != nil {
				t.Fatalf("Deliver = %v", err)
			}
			if last == "success" {
				if ended := a.Wait("the turn's end", mainTurnEnded); !completed(ended) {
					t.Errorf("the turn ended %+v, want completed", ended)
				}
				return
			}
			failedWith(t, a, types.TurnError{Type: types.ErrorHarnessFailed, Message: "Reached the maximum number of turns (3)"})
		})
	}
}

// TestFixtureSubagentFailed replays Claude Code 2.1.352 failing a
// subagent's run, recorded against an endpoint that answered the
// subagent's model call with 400: the subagent's own error line is the
// error its turn fails with, the thread stays idle, and the task
// notification that follows starts a harness turn.
func TestFixtureSubagentFailed(t *testing.T) {
	e := newEnv(t)
	e.invs = append(e.invs, fakeharness.Invocation{Traffic: fixture(t, "subagent-failed")})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "DELEGATE_NOW please")); err != nil {
		t.Fatal(err)
	}
	const child = "a9277ed2f2c94f1c1"
	failed := a.Wait("the subagent's failed turn", func(ev adapter.Event) bool {
		return isFailed(ev) && ev.ThreadID == child
	})
	raised := a.Wait("the subagent's error", on[errorRaised](child)).Data.(errorRaised)
	want := types.TurnError{Type: types.ErrorHarnessFailed, Message: "API Error: 400 fake subagent failure 400"}
	if failure(failed) != want || errorOf(raised) != want {
		t.Errorf("the subagent's turn failed with %+v after raising %+v, want both %+v", failure(failed), raised, want)
	}
	a.Wait("the harness turn the notification started", func(ev adapter.Event) bool {
		e, ok := ev.Data.(turnStarted)
		return ok && ev.ThreadID == types.MainThreadID && e.GetOrigin() == string(types.OriginHarness)
	})
	var mainEnds int
	for _, ev := range a.All() {
		switch e := ev.Data.(type) {
		case threadEnded:
			t.Errorf("ThreadEnded for a failed subagent run: %+v", e)
		case turnEnded:
			if ev.ThreadID == types.MainThreadID {
				mainEnds++
				if !completed(ev) {
					t.Errorf("main turn end = %+v, want completed", ev)
				}
			}
		}
	}
	if threads := a.Works().Threads; len(threads) != 2 || threads[1].Id != child || threads[1].Running {
		t.Errorf("Threads = %+v, want the subagent at rest", threads)
	}
}

// TestChildRunFailedQuietly: a subagent run that fails without an error
// line of its own fails its turn when its task_notification arrives, with
// the notification's summary, or with the adapter's account when that is
// empty; a workflow agent fails with its progress entry's error.
func TestChildRunFailedQuietly(t *testing.T) {
	for _, tt := range []struct {
		name, summary, want string
	}{
		{"summary", "Agent terminated early: the tool loop broke", "Agent terminated early: the tool loop broke"},
		{"no summary", "", childFailedQuietly},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_A","name":"Agent","input":{"prompt":"go"}}]}}`)
			tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","tool_use_id":"toolu_A","description":"d","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent","prompt":"go"}`)
			tr.recv(`{"type":"assistant","uuid":"s1","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s1","content":[{"type":"text","text":"working"}]}}`)
			tr.recv(`{"type":"system","subtype":"task_updated","task_id":"agent-1","patch":{"status":"failed","end_time":1794870250147}}`)
			tr.recv(`{"type":"system","subtype":"task_progress","task_id":"agent-1","description":"d"}`)
			tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","tool_use_id":"toolu_A","status":"failed","summary":"` + tt.summary + `"}`)
			tr.result("success", "m1")
			e.process(tr, fakeharness.Invocation{})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "hi")); err != nil {
				t.Fatal(err)
			}
			a.Wait("the turn's end", mainTurnEnded)
			var ends []adapter.Event
			for _, ev := range a.All() {
				if endOf(ev) != "" && ev.ThreadID == "agent-1" {
					ends = append(ends, ev)
				}
			}
			want := types.TurnError{Type: types.ErrorHarnessFailed, Message: tt.want}
			if len(ends) != 1 || !isFailed(ends[0]) || failure(ends[0]) != want || ends[0].Data.(turnEnded).Summary != nil {
				t.Errorf("the subagent's turn ends = %+v, want one %+v", ends, want)
			}
		})
	}
}

func TestFailedChildWithoutNotification(t *testing.T) {
	for _, boundary := range []string{"unlisted", "already gone", "next run", "exit"} {
		t.Run(boundary, func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.recv(`{"type":"system","subtype":"task_started","task_id":"child","run_id":"r1","task_type":"local_agent","is_backgrounded":true}`)
			tr.recv(`{"type":"system","subtype":"task_started","task_id":"other","task_type":"local_agent","is_backgrounded":true}`)
			if boundary == "already gone" {
				tr.recv(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`)
			}
			tr.recv(`{"type":"system","subtype":"task_updated","task_id":"child","run_id":"r1","patch":{"status":"failed","error":"run one failed"}}`)
			switch boundary {
			case "unlisted":
				tr.recv(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`)
			case "next run":
				tr.recv(`{"type":"system","subtype":"task_started","task_id":"child","run_id":"r2","task_type":"local_agent"}`)
				tr.recv(`{"type":"system","subtype":"task_notification","task_id":"child","run_id":"r1","status":"failed","summary":"late"}`)
				tr.recv(`{"type":"system","subtype":"task_notification","task_id":"child","run_id":"r2","status":"completed"}`)
			}
			if boundary != "exit" {
				tr.result("success", "m1")
			}
			e.process(tr, fakeharness.Invocation{ExitAtEnd: boundary == "exit"})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "go")); err != nil {
				t.Fatal(err)
			}
			a.Wait("main end", mainTurnEnded)
			var got []string
			for _, ev := range a.All() {
				if ev.ThreadID == types.MainThreadID {
					continue
				}
				switch {
				case isFailed(ev):
					got = append(got, ev.ThreadID+": "+failure(ev).Message)
				case endOf(ev) != "":
					got = append(got, ev.ThreadID+": end")
				}
			}
			want := map[string][]string{
				"unlisted":     {"child: run one failed", "other: end"},
				"already gone": {"child: end", "other: end"},
				"next run":     {"child: run one failed", "child: end"},
				"exit":         {"child: run one failed", "other: end"},
			}[boundary]
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("ends %v, want %v", got, want)
			}
		})
	}
}

func TestExitBeforeAnyInputIsTaken(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	e.process(tr, fakeharness.Invocation{ExitAtEnd: true})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err == nil {
		t.Fatal("process exit accepted the input")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ev := range a.All() {
		switch ev.Data.(type) {
		case turnStarted, turnEnded:
			t.Fatalf("unexpected turn event: %T", ev.Data)
		}
	}
}
