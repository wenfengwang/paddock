// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	"go.paddockai.dev/agentsdk/types"
)

func (tr *traffic) lifecycle(id, state string) {
	tr.recv(`{"type":"command_lifecycle","command_uuid":"` + id + `","state":"` + state + `"}`)
}

// cancelAsync scripts cancel_async_message and Claude Code's answer.
func (tr *traffic) cancelAsync(reqID string, cancelled bool) {
	tr.send(`{"type":"control_request","request_id":"` + reqID + `","request":{"subtype":"cancel_async_message"}}`)
	tr.recv(fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":{"cancelled":%v}}}`, reqID, cancelled))
}

// waitWritten waits until the fake received the user line id.
func waitWritten(t *testing.T, e *env, id string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		for _, l := range received(t, e, 1) {
			if l["type"] == "user" && l["uuid"] == id {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the user line %s was never written", id)
}

func deliverAsync(a *session, id string) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- a.Deliver(text(id, "more")) }()
	return ch
}

func waitErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(time.Minute):
		t.Fatal("the call did not return")
		return nil
	}
}

// TestDeliverLifecycleRefusal: Claude Code reports a delivered message
// cancelled, discarded or refused; Deliver refuses it and the turn ends at
// its result.
func TestDeliverLifecycleRefusal(t *testing.T) {
	for _, state := range []string{"cancelled", "discarded", "refused"} {
		t.Run(state, func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.sendUser("m2")
			tr.lifecycle("m2", "queued")
			tr.lifecycle("m2", state)
			tr.result("success", "m1")
			e.process(tr, fakeharness.Invocation{})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "hi")); err != nil {
				t.Fatal(err)
			}
			a.Wait("TurnStarted", on[turnStarted](""))
			var refused *types.RefusedError
			if err := a.Deliver(text("m2", "more")); !errors.As(err, &refused) {
				t.Errorf("Deliver = %v, want a RefusedError", err)
			}
			if ended := a.Wait("the turn's end", mainTurnEnded); endOf(ended) != types.OutcomeCompleted {
				t.Errorf("TurnEnded = %+v", ended)
			}
		})
	}
}

// TestStartTurnLifecycle: a refused message is not taken and starts no
// turn; a uuid Claude Code has already seen reports only completed, which
// takes it and ends the turn instead of hanging.
func TestStartTurnLifecycle(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		e := newEnv(t)
		var tr traffic
		tr.sendUser("m1")
		tr.lifecycle("m1", "refused")
		e.process(tr, fakeharness.Invocation{})
		a := e.open(adapter.Launch{})
		if err := a.StartTurn(text("m1", "hi")); err == nil {
			t.Fatal("StartTurn of a refused message succeeded")
		}
		if st := a.state(); st != adaptercore.Idle {
			t.Errorf("turn state %v after a refused start", st)
		}
		if err := a.Deliver(text("m9", "x")); err == nil {
			t.Error("Deliver with no turn succeeded")
		}
		for _, ev := range a.All() {
			if _, ok := ev.Data.(turnStarted); ok {
				t.Errorf("a turn started: %+v", ev)
			}
		}
	})
	t.Run("partial", func(t *testing.T) {
		// Claude Code takes m1 and refuses m2, and the turn runs with m1 alone.
		e := newEnv(t)
		var tr traffic
		tr.sendUser("m1")
		tr.sendUser("m2")
		tr.init()
		tr.echo("m1")
		tr.lifecycle("m2", "refused")
		tr.addedResult("m1")
		e.process(tr, fakeharness.Invocation{})
		a := e.open(adapter.Launch{})
		err := a.StartTurn(text("m1", "hi"), text("m2", "more"))
		if ids := taken(a.All()); err == nil || !slices.Equal(ids, []string{"m1"}) {
			t.Fatalf("StartTurn = %v, and Claude Code took %v, want m1 alone", err, ids)
		}
		if ended := a.Wait("the turn's end", mainTurnEnded); endOf(ended) != types.OutcomeCompleted {
			t.Errorf("TurnEnded = %+v", ended)
		}
	})
	t.Run("discarded after it was taken", func(t *testing.T) {
		e := newEnv(t)
		var tr traffic
		tr.sendUser("m1")
		tr.lifecycle("m1", "started")
		tr.lifecycle("m1", "discarded")
		tr.init()
		tr.result("success")
		e.process(tr, fakeharness.Invocation{})
		a := e.open(adapter.Launch{})
		if err := a.StartTurn(text("m1", "hi")); err != nil {
			t.Fatal(err)
		}
		if ended := a.Wait("the turn's end", mainTurnEnded); endOf(ended) != types.OutcomeCompleted {
			t.Errorf("TurnEnded = %+v", ended)
		}
	})
	t.Run("duplicate", func(t *testing.T) {
		e := newEnv(t)
		var tr traffic
		tr.sendUser("m1")
		tr.lifecycle("m1", "completed")
		e.process(tr, fakeharness.Invocation{})
		a := e.open(adapter.Launch{})
		if err := a.StartTurn(text("m1", "hi")); err != nil {
			t.Fatal(err)
		}
		if ended := a.Wait("the turn's end", mainTurnEnded); endOf(ended) != types.OutcomeCompleted {
			t.Errorf("TurnEnded = %+v", ended)
		}
	})
}

func (tr *traffic) addedResult(id string) {
	tr.recv(`{"type":"result","subtype":"success","is_error":false,"result":"","user_message_uuid":"` + id + `","user_message_uuids":["` + id + `"],"stop_reason":null,"total_cost_usd":0,"num_turns":0,"duration_ms":9,"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"modelUsage":{}}`)
}

func TestMessagesThatStartATurnTogether(t *testing.T) {
	for name, c := range map[string]struct {
		texts []string
		image int
		added []bool
	}{
		"one":                            {[]string{"a"}, -1, []bool{false}},
		"only the last asks":             {[]string{"a", "b", "c"}, -1, []bool{true, true, false}},
		"a command runs on its own":      {[]string{"a", "/greet", "b"}, -1, []bool{true, false, false}},
		"a command does not ask":         {[]string{"a", "b", "/context"}, -1, []bool{true, false, false}},
		"only commands":                  {[]string{"/greet", "/context"}, -1, []bool{false, false}},
		"a command with an argument":     {[]string{"a", "/greet Ada", "b", "/greet\nAda"}, -1, []bool{true, false, false, false}},
		"a path is no command":           {[]string{"/tmp/x is gone", "/api/users"}, -1, []bool{true, false}},
		"a slash later is no command":    {[]string{" /greet", "b"}, -1, []bool{true, false}},
		"with an image it is no command": {[]string{"/greet", "b"}, 0, []bool{true, false}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			var msgs []adapter.Message
			runs := 0
			for i, body := range c.texts {
				m := text(fmt.Sprint("m", i), body)
				if i == c.image {
					m = withAttachments(m, types.Attachment{Path: "/w/a.png", MediaType: "image/png", Data: []byte("x")})
				}
				msgs = append(msgs, m)
				tr.sendUser(m.Id)
			}
			for i, m := range msgs {
				tr.lifecycle(m.Id, "started")
				tr.init()
				tr.echo(m.Id)
				if c.added[i] {
					tr.addedResult(m.Id)
				} else {
					tr.result("success", m.Id)
					runs++
				}
				tr.lifecycle(m.Id, "completed")
			}
			e.process(tr, fakeharness.Invocation{})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(msgs...); err != nil {
				t.Fatal(err)
			}
			ended := a.Wait("the turn's end", mainTurnEnded)
			if s := ended.Data.(turnEnded).Summary; isFailed(ended) || s == nil || deref(s.RoundTrips) != int64(runs) {
				t.Errorf("the turn ended %+v, want %d round trips", ended, runs)
			}
			starts, reported := 0, 0
			for _, ev := range a.All() {
				switch ev.Data.(type) {
				case turnStarted:
					starts++
				case runEnded:
					reported++
				}
			}
			if starts != 1 || reported != runs {
				t.Errorf("%d turns with %d runs, want 1 with %d", starts, reported, runs)
			}
			var added []bool
			for _, l := range received(t, e, 1) {
				if l["type"] == "user" {
					asks, set := l["shouldQuery"].(bool)
					added = append(added, set && !asks)
				}
			}
			if !slices.Equal(added, c.added) {
				t.Errorf("the lines that ask nothing are %v, want %v", added, c.added)
			}
		})
	}
}

// TestFoldedWithoutEcho: a message folded into the running turn is taken
// when Claude Code reports it started, with no echo, and the turn ends at
// the result that lists it.
func TestFoldedWithoutEcho(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.sendUser("m2")
	tr.lifecycle("m2", "queued")
	tr.lifecycle("m2", "started")
	tr.result("success", "m1", "m2")
	tr.lifecycle("m2", "completed")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("TurnStarted", on[turnStarted](""))
	if err := a.Deliver(text("m2", "more")); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	a.Wait("the turn's end", mainTurnEnded)
}

// TestOutputBeforeEcho: Claude Code begins a CLI turn and produces output
// before it echoes the turn's message; nothing is lost and it all belongs
// to the user's turn.
func TestOutputBeforeEcho(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"message_start","message":{"id":"msg_0"}}}`)
	tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`)
	tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"early"}}}`)
	tr.recv(`{"type":"assistant","uuid":"a0","parent_tool_use_id":null,"message":{"id":"msg_0","content":[{"type":"text","text":"early"}]}}`)
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]}}`)
	tr.recv(`{"type":"user","uuid":"u1","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`)
	tr.echo("m1")
	tr.recv(`{"type":"assistant","uuid":"a2","parent_tool_use_id":null,"message":{"id":"msg_2","content":[{"type":"text","text":"done"}]}}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	var starts, deltas int
	var kinds []types.Kind
	for _, ev := range a.All() {
		switch e := ev.Data.(type) {
		case turnStarted:
			starts++
			if e.GetOrigin() != string(types.OriginUser) {
				t.Errorf("TurnStarted = %+v", e)
			}
		case partial:
			deltas++
		case created:
			kinds = append(kinds, types.Kind(e.Message.Kind))
		}
	}
	want := []types.Kind{types.KindAssistantText, types.KindAssistantToolCall, types.KindAssistantToolResult, types.KindAssistantText}
	if starts != 1 || deltas != 1 || fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Errorf("%d turns, %d deltas, messages %v; want 1, 1, %v", starts, deltas, kinds, want)
	}
}

// TestStopTakesBackWhatWaits: a stop takes back every message that waits,
// of a Deliver or of a StartTurn in flight, before it interrupts, because an
// interrupted Claude Code begins a turn of its own with what waits. A
// message Claude Code had taken by then is accepted.
func TestStopTakesBackWhatWaits(t *testing.T) {
	for _, call := range []string{"Deliver", "StartTurn"} {
		for _, took := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/taken=%v", call, took), func(t *testing.T) {
				e := newEnv(t)
				var tr traffic
				tr.sendUser("m1")
				if call == "StartTurn" {
					tr.sendUser("m2")
				}
				tr.init()
				tr.lifecycle("m1", "started")
				if call == "Deliver" {
					tr.sendUser("m2")
				}
				tr.lifecycle("m2", "queued")
				tr.cancelAsync("w1", !took)
				want := []string{"m1"}
				if took {
					want = append(want, "m2")
					tr.lifecycle("m2", "started")
				}
				tr.lifecycle("m2", "cancelled")
				tr.send(`{"type":"control_request","request_id":"i1","request":{"subtype":"interrupt"}}`)
				tr.result("error_during_execution", "m1")
				e.process(tr, fakeharness.Invocation{})
				a := e.open(adapter.Launch{})
				batch := []adapter.Message{text("m1", "/wait")}
				if call == "StartTurn" {
					batch = append(batch, text("m2", "more"))
				}
				started := make(chan error, 1)
				go func() { started <- a.StartTurn(batch...) }()
				a.Wait("TurnStarted", on[turnStarted](""))
				var err error
				if call == "Deliver" {
					if err := waitErr(t, started); err != nil {
						t.Fatal(err)
					}
					delivered := deliverAsync(a, "m2")
					waitWritten(t, e, "m2")
					a.StopTurn()
					err = waitErr(t, delivered)
				} else {
					a.StopTurn()
					err = waitErr(t, started)
				}
				var refused *types.RefusedError
				switch {
				case took && err != nil:
					t.Errorf("%s = %v; Claude Code had taken the message", call, err)
				case !took && !errors.As(err, &refused):
					t.Errorf("%s = %v, want a RefusedError", call, err)
				}
				if ids := taken(a.All()); !slices.Equal(ids, want) {
					t.Errorf("Claude Code took %v, want %v", ids, want)
				}
				if ended := a.Wait("the turn's end", mainTurnEnded); !stopped(ended) {
					t.Errorf("the turn ended %+v, want stopped", ended)
				}
				var asked []string
				for _, l := range received(t, e, 1) {
					if r, ok := l["request"].(map[string]any); ok {
						asked = append(asked, fmt.Sprint(r["subtype"], " ", r["message_uuid"]))
					} else if l["type"] == "user" {
						asked = nil // what came before has given it the settings
					}
				}
				if want := []string{"cancel_async_message m2", "interrupt <nil>"}; !slices.Equal(asked, want) {
					t.Errorf("asked %q, want %q", asked, want)
				}
			})
		}
	}
}

// TestDeliverProcessExit: the process ends before it takes the line.
func TestDeliverProcessExit(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.sendUser("m2")
	tr.lifecycle("m2", "queued")
	e.process(tr, fakeharness.Invocation{ExitAtEnd: true})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("TurnStarted", on[turnStarted](""))
	want := "Claude Code ended: exit status 0"
	var why *types.TurnError
	if err := a.Deliver(text("m2", "more")); !errors.As(err, &why) || !strings.HasPrefix(why.Message, want) {
		t.Errorf("Deliver = %v, want %q", err, want)
	}
	ended := a.Wait("the turn's end", mainTurnEnded)
	if failure(ended).Type != types.ErrorHarnessFailed || !strings.HasPrefix(failure(ended).Message, want) || ended.Data.(turnEnded).Summary != nil {
		t.Errorf("the turn ended %+v, want failed with %q and no summary", ended, want)
	}
}

// TestTextBeforeTheEnd: a text message is reported before the turn ends,
// when the turn stops without a result and when the process ends mid-turn.
func TestTextBeforeTheEnd(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprint("crash=", crash), func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"text","text":"half"}]}}`)
			inv := fakeharness.Invocation{HangAfter: &fakeharness.Hang{Lines: 3, OnInterrupt: fakeharness.OnInterruptIgnore}}
			if crash {
				inv = fakeharness.Invocation{CrashAfter: &fakeharness.Crash{Lines: 3, ExitCode: 1}}
			}
			e.process(tr, inv)
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "hi")); err != nil {
				t.Fatal(err)
			}
			if !crash {
				a.Wait("the assistant line", on[turnStarted](""))
				time.Sleep(100 * time.Millisecond)
				a.StopTurn()
			}
			a.Wait("the turn's end", mainTurnEnded)
			var got bool
			for _, ev := range a.All() {
				if m, ok := ev.Data.(created); ok && m.Message.Kind == string(types.KindAssistantText) {
					got = true
				}
				if mainTurnEnded(ev) && !got {
					t.Error("the turn ended before the text message was reported")
				}
			}
			if !got {
				t.Error("the text message was lost")
			}
		})
	}
}

// TestSteeredStepResult: Claude Code answers, then runs a delivered message
// as its next CLI turn. The answer before the steer is a result of its own,
// and the turn goes on to the steered message's answer.
func TestSteeredStepResult(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.sendUser("m2")
	tr.lifecycle("m2", "queued")
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"text","text":"first"}]}}`)
	tr.result("success", "m1")
	tr.init()
	tr.echo("m2")
	tr.recv(`{"type":"assistant","uuid":"a2","parent_tool_use_id":null,"message":{"id":"msg_2","content":[{"type":"text","text":"second"}]}}`)
	tr.result("success", "m2")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("TurnStarted", on[turnStarted](""))
	if err := a.Deliver(text("m2", "more")); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	var starts, ends int
	var got []string
	for _, ev := range a.All() {
		switch m := ev.Data.(type) {
		case turnStarted:
			starts++
		case turnEnded:
			if completed(ev) {
				ends++
			}
		case created:
			got = append(got, m.Message.Kind+" "+msgText(m.Message))
		}
	}
	want := []string{"assistant.text first", "assistant.text second"}
	if starts != 1 || ends != 1 || !slices.Equal(got, want) {
		t.Errorf("%d turns started, %d ended, messages %q; want 1, 1, %q", starts, ends, got, want)
	}
}

// TestSubagentContinued: SendMessage continues a subagent whose run
// completed: one thread, a turn per run, and nothing after ThreadEnded.
func TestSubagentContinued(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_A","name":"Agent","input":{"prompt":"go","run_in_background":true}}]}}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","tool_use_id":"toolu_A","description":"d","subagent_type":"general-purpose","is_backgrounded":true,"task_type":"local_agent","prompt":"go"}`)
	tr.recv(`{"type":"assistant","uuid":"s1","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s1","content":[{"type":"text","text":"first"}]}}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"agent-1","patch":{"status":"completed","end_time":1794870250147}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","tool_use_id":"toolu_A","status":"completed","summary":"ok"}`)
	tr.recv(`{"type":"assistant","uuid":"a2","parent_tool_use_id":null,"message":{"id":"msg_2","content":[{"type":"tool_use","id":"toolu_S","name":"SendMessage","input":{"to":"agent-1","message":"more"}}]}}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","tool_use_id":"toolu_S","description":"d","task_type":"local_agent"}`)
	tr.recv(`{"type":"assistant","uuid":"s2","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s2","content":[{"type":"text","text":"second"}]}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","tool_use_id":"toolu_S","status":"completed","summary":"ok"}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","tool_use_id":"toolu_T","description":"d","task_type":"local_agent"}`)
	tr.send(`{"type":"control_request","request_id":"t1","request":{"subtype":"stop_task"}}`)
	tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"t1","response":{}}}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"agent-1","patch":{"status":"killed"}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","tool_use_id":"toolu_T","status":"stopped","summary":"stopped"}`)
	tr.recv(`{"type":"assistant","uuid":"s3","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s3","content":[{"type":"text","text":"late"}]}}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	turns := func() int {
		n := 0
		for _, ev := range a.All() {
			if on[turnStarted]("agent-1")(ev) {
				n++
			}
		}
		return n
	}
	deadline := time.Now().Add(time.Minute)
	for turns() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := a.StopThread(ctx(t), "agent-1"); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	var starts, threadEnds, turnEnds int
	var vias []string
	afterEnd := false
	for _, ev := range a.All() {
		if ev.ThreadID != "agent-1" {
			continue
		}
		if afterEnd {
			t.Errorf("an event after ThreadEnded: %+v", ev)
		}
		switch e := ev.Data.(type) {
		case threadStarted:
			starts++
		case turnStarted:
			vias = append(vias, e.GetVia().GetMessageId())
		case turnEnded:
			turnEnds++
		case threadEnded:
			threadEnds++
			afterEnd = true
			if e.Outcome != string(types.OutcomeStopped) {
				t.Errorf("ThreadEnded = %+v", e)
			}
		}
	}
	if starts != 1 || fmt.Sprint(vias) != "[ toolu_S toolu_T]" || turnEnds != 3 || threadEnds != 1 {
		t.Errorf("%d ThreadStarted, turns via %v, %d TurnEnded, %d ThreadEnded; want 1, [ toolu_S toolu_T], 3, 1", starts, vias, turnEnds, threadEnds)
	}
	if err := a.StopThread(ctx(t), "agent-1"); err != nil {
		t.Errorf("StopThread on an ended child = %v, want nil", err)
	}
	if stops := requests(received(t, e, 1), "stop_task"); len(stops) != 1 || stops[0]["task_id"] != "agent-1" {
		t.Errorf("stop_task = %v, want task_id agent-1", stops)
	}
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// TestStopTaskID: StopTask names a running task in stop_task, and returns
// nil without a call for a task the adapter does not know.
func TestStopTaskID(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"shell-7","tool_use_id":"toolu_B","description":"sleep","is_backgrounded":true,"task_type":"local_bash"}`)
	tr.control("stop_task", "t1", `{}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the task's start", func(ev adapter.Event) bool {
		s, ok := ev.Data.(taskStarted)
		return ok && s.TaskId == "shell-7"
	})
	if err := a.StopTask(ctx(t), "shell-8"); err != nil {
		t.Fatalf("StopTask of an unknown task = %v, want nil", err)
	}
	if err := a.StopThread(ctx(t), "agent-9"); err != nil {
		t.Fatalf("StopThread of an unknown thread = %v, want nil", err)
	}
	if err := a.StopTask(ctx(t), "shell-7"); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	if stops := requests(received(t, e, 1), "stop_task"); len(stops) != 1 || stops[0]["task_id"] != "shell-7" {
		t.Errorf("stop_task = %v, want task_id shell-7", stops)
	}
}

// TestRestartAfterExit: a process ends and the next StartTurn starts a new
// one at once, many times over. The old process's end must not fail the
// new one's calls.
func TestRestartAfterExit(t *testing.T) {
	const n = 12
	e := newEnv(t)
	for i := range n {
		var tr traffic
		id := fmt.Sprint("m", i)
		tr.sendUser(id)
		tr.init()
		tr.echo(id)
		tr.result("success", id)
		e.process(tr, fakeharness.Invocation{})
	}
	a := e.open(adapter.Launch{})
	e.writeTranscript(a.conversation(), `{"type":"user","uuid":"u0","message":{"role":"user","content":"hi"}}`)
	for i := range n {
		if err := a.StartTurn(text(fmt.Sprint("m", i), "hi")); err != nil {
			t.Fatalf("StartTurn %d: %v", i, err)
		}
		deadline := time.Now().Add(time.Minute)
		for a.state() != adaptercore.Idle && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		a.kill()
	}
	ends := 0
	for _, ev := range a.All() {
		if mainTurnEnded(ev) {
			ends++
			if !completed(ev) {
				t.Errorf("turn end = %+v, want completed", ev)
			}
		}
	}
	if ends != n {
		t.Errorf("%d turns ended, want %d", ends, n)
	}
}

func TestATurnAfterAnExitInTheMiddleOfOne(t *testing.T) {
	e := newEnv(t)
	var dies, runs traffic
	dies.sendUser("m1")
	dies.init()
	dies.echo("m1")
	dies.recv(`{"type":"system","subtype":"task_started","task_id":"shell-1","description":"sleep","is_backgrounded":true,"task_type":"local_bash"}`)
	dies.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","description":"look","is_backgrounded":true,"task_type":"local_agent"}`)
	e.process(dies, fakeharness.Invocation{ExitAtEnd: true})
	runs.sendUser("m2")
	runs.init()
	runs.echo("m2")
	runs.result("success", "m2")
	e.process(runs, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	e.writeTranscript(a.conversation(), `{}`)
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the failed turn's end", isFailed)
	if err := a.StartTurn(text("m2", "more")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the second turn's end", completed)
	want := []string{"shell-1 stopped", "agent-1 turn stopped", "agent-1 stopped", "main turn failed", "main turn completed"}
	if ends := endsIn(a.All()); !slices.Equal(ends, want) {
		t.Errorf("ends %q, want %q", ends, want)
	}
}

func endsIn(evs []adapter.Event) (ends []string) {
	for _, ev := range evs {
		switch x := ev.Data.(type) {
		case taskEnded:
			ends = append(ends, x.TaskId+" "+x.Outcome)
		case threadEnded:
			ends = append(ends, ev.ThreadID+" "+x.Outcome)
		case turnEnded:
			ends = append(ends, ev.ThreadID+" turn "+string(endOf(ev)))
		}
	}
	return ends
}

func TestAWorkflowOutlivesTheTurnThatStartedIt(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"wf1","task_type":"local_workflow"}]}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"wf1","run_id":"r1","tool_use_id":"toolu_W","description":"spec","task_type":"local_workflow","workflow_name":"spec"}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","run_id":"r1","description":"x","workflow_progress":[{"type":"workflow_agent","label":"a","agentId":"wa1","state":"progress"}]}`)
	tr.result("success", "m1")
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"wf1","run_id":"r1","patch":{"status":"completed"}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"wf1","run_id":"r1","tool_use_id":"toolu_W","status":"completed","summary":"done","workflow_progress":[{"type":"workflow_agent","label":"a","agentId":"wa1","state":"done","resultPreview":"ok"}]}`)
	tr.recv(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`)
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the workflow's end", on[threadEnded]("wf1"))
	want := []string{"main turn completed", "wa1 turn completed", "wa1 completed", "wf1 turn completed", "wf1 completed"}
	if ends := endsIn(a.All()); !slices.Equal(ends, want) {
		t.Errorf("ends %q, want %q", ends, want)
	}
}

func TestAStoppedSubagentThatGoesOnBeginsANewLife(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","run_id":"r1","tool_use_id":"toolu_A","description":"d","is_backgrounded":true,"task_type":"local_agent"}`)
	tr.recv(`{"type":"assistant","uuid":"s1","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s1","content":[{"type":"text","text":"first"}]}}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"agent-1","run_id":"r1","patch":{"status":"killed"}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","run_id":"r1","tool_use_id":"toolu_A","status":"stopped","summary":"stopped"}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","run_id":"r2","tool_use_id":"toolu_S","description":"d","is_backgrounded":true,"task_type":"local_agent"}`)
	tr.recv(`{"type":"assistant","uuid":"s2","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s2","content":[{"type":"text","text":"second"}]}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","run_id":"r2","tool_use_id":"toolu_S","status":"completed","summary":"ok"}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	var got []string
	for _, ev := range a.All() {
		if ev.ThreadID != "agent-1" {
			continue
		}
		switch x := ev.Data.(type) {
		case threadStarted:
			got = append(got, "started by "+x.GetSpawnedBy().GetMessageId())
		case turnStarted:
			got = append(got, "turn")
		case created:
			got = append(got, msgText(x.Message))
		case turnEnded:
			got = append(got, "turn "+x.Outcome)
		case threadEnded:
			got = append(got, "ended "+x.Outcome)
		}
	}
	want := []string{"started by toolu_A", "turn", "first", "turn stopped", "ended stopped", "started by toolu_S", "turn", "second", "turn completed"}
	if !slices.Equal(got, want) {
		t.Errorf("the subagent's events %q, want %q", got, want)
	}
}
