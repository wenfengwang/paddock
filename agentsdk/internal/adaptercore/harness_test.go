// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// echo is a harness that says what it is told: do is its part, and a line without it is the reply.
type echo struct {
	Harness
	handled    int
	interrupts [][]string // the messages without an answer at each

	mu     sync.Mutex
	events []string
}

type echoLine struct {
	ID    string `json:"id"`
	Do    string `json:"do"`
	Error string `json:"error"`
}

func (l echoLine) as(id string) any { l.ID = id; return l }

func openEcho(t *testing.T, stopGrace time.Duration) *echo {
	t.Helper()
	e, reported := &echo{}, false
	err := e.Run(HarnessConfig{
		Command: Command{Name: "Echo", Path: "/bin/sh", Args: []string{"-c",
			`while read -r l; do case "$l" in *'"die"'*) echo broken >&2; exit 3;; esac; echo "$l"; done`}},
		Options:   adapter.Options{Report: e.report},
		StopGrace: stopGrace,
		Interrupt: func() { e.interrupts = append(e.interrupts, slices.Clone(e.Unanswered)) },
		Handle: func(raw []byte) {
			e.handled++
			var l echoLine
			if err := json.Unmarshal(raw, &l); err != nil {
				t.Errorf("line %q: %v", raw, err)
			}
			switch l.Do {
			case "begin":
				e.Begin(&corev1.SessionTurnStartedData{})
			case "end":
				e.End(nil, nil)
			case "":
				r := Reply{Data: raw}
				if l.Error != "" {
					r.Err = &Refusal{Message: l.Error}
				}
				e.Resolve(l.ID, r)
			}
		},
		Gone: func() {
			if !reported {
				reported = true
				e.Emit(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "k1"})
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func (e *echo) report(ev adapter.Event) {
	said, why := "", ""
	if ev.Err != nil {
		why = ": " + ev.Err.Error()
	}
	switch d := ev.Data.(type) {
	case *corev1.SessionThreadStartedData:
		said = "conversation " + d.GetHarnessSessionId()
	case *corev1.SessionTurnStartedData:
		said = "turn of " + d.GetOrigin()
	case *corev1.MessageAcceptedData:
		said = d.MessageId + why
	case *corev1.SessionTurnEndedData:
		if said = d.Outcome; d.Error != nil {
			said += ": " + d.Error.Message
		}
	case *corev1.SessionTaskEndedData:
		said = "task ended"
	case *corev1.SessionQuestionAskedData:
		said = "question " + ev.Request
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, said)
}

func (e *echo) heard() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

func (e *echo) want(t *testing.T, when string, want ...string) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); len(e.heard()) < len(want) && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if got := e.heard(); !slices.Equal(got, want) {
		t.Fatalf("%s the events are %q, want %q", when, got, want)
	}
}

func (e *echo) say(l echoLine) {
	e.Lock()
	defer e.Unlock()
	e.Process.Send(l)
}

// ask gives the harness l for the messages, which take its reply as their answer.
func (e *echo) ask(l echoLine, ids ...string) func() {
	return func() {
		e.Ask(l.as, func(r Reply) { e.Answer(r.Err, ids...) })
	}
}

func messages(kind types.Kind, ids ...string) (out []adapter.Message) {
	for _, id := range ids {
		out = append(out, adapter.Message{Message: &corev1.Message{Id: id, Kind: string(kind)}})
	}
	return out
}

func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestCallsEndWithTheProcess(t *testing.T) {
	e, ctx := openEcho(t, 0), within(t, time.Minute)
	var data json.RawMessage
	if err := e.Get(ctx, "echo", echoLine{}.as, &data); err != nil || string(data) != `{"id":"1","do":"","error":""}` {
		t.Fatalf("Get = %s, %v", data, err)
	}
	err := e.Get(ctx, "echo", echoLine{Error: "not now"}.as, nil)
	if refused := (*Refusal)(nil); !errors.As(err, &refused) || refused.Message != "not now" {
		t.Fatalf("a refused call = %v", err)
	}
	if err := e.Get(within(t, 20*time.Millisecond), "echo", echoLine{Do: "nothing"}.as, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a call without an answer = %v", err)
	}
	if err := e.Get(ctx, "echo", echoLine{Do: "die"}.as, nil); err == nil || err.Error() != "echo: Echo ended: exit status 3\nbroken" {
		t.Fatalf("a call that the process ends in = %v", err)
	}
	if err := e.Get(ctx, "echo", echoLine{}.as, nil); !errors.Is(err, adapter.ErrEnded) {
		t.Fatalf("a call after the end = %v", err)
	}
	if err := errors.Join(e.Start(messages(types.KindUserText, "m1"), nil), e.Give(messages(types.KindUserText, "m2")[0], nil)); !errors.Is(err, adapter.ErrEnded) {
		t.Fatalf("messages after the end = %v", err)
	}
	e.want(t, "in the end", "task ended")
}

func TestEachMessageGetsOneAnswer(t *testing.T) {
	e := openEcho(t, 0)
	start := func(l echoLine, ids ...string) {
		t.Helper()
		if err := e.Start(messages(types.KindUserText, ids...), e.ask(l, ids...)); err != nil {
			t.Fatal(err)
		}
	}
	start(echoLine{Error: "no model"}, "m1")
	e.want(t, "after a refused start", "m1: no model")
	e.Conversation = "c1"
	if err := e.Start(messages(types.KindSystem, "m2", "m3"), func() {
		e.ask(echoLine{}, "m2")()
		e.ask(echoLine{Error: "not this one"}, "m3")()
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"m1: no model", "conversation c1", "turn of system", "m2", "m3: not this one"}
	e.want(t, "after a start", want...)
	start(echoLine{}, "m4")
	give := func(l echoLine, id string) {
		t.Helper()
		if err := e.Give(messages(types.KindUserText, id)[0], e.ask(l, id)); err != nil {
			t.Fatal(err)
		}
	}
	give(echoLine{}, "m5")
	give(echoLine{Do: "nothing"}, "m6")
	want = append(want, "m4: "+adapter.ErrTurnRunning.Error(), "m5")
	e.want(t, "in the turn", want...)
	e.say(echoLine{Do: "end"})
	want = append(want, "m6: refused: the turn ended before the harness took the message", "completed")
	e.want(t, "after the end", want...)
	give(echoLine{}, "m7")
	e.say(echoLine{Do: "begin"})
	want = append(want, "m7: refused: the main thread has no running turn", "turn of harness")
	e.want(t, "after a turn of its own", want...)
	give(echoLine{Do: "die"}, "m8")
	const why = "Echo ended: exit status 3\nbroken"
	e.want(t, "after the process", append(want, "m8: "+why, "task ended", "failed: "+why)...)
	if !e.Idle() {
		t.Fatal("a turn runs without a process")
	}
}

func TestAStopThatTheHarnessIgnores(t *testing.T) {
	const late = ": refused: the turn was stopped before the harness took the message"
	for name, c := range map[string]struct {
		line echoLine
		want []string
	}{
		"while the start is on its way": {echoLine{Do: "nothing"}, []string{"task ended", "m1" + late, "m2" + late}},
		"in the turn":                   {echoLine{Do: "begin"}, []string{"turn of user", "task ended", "m1: refused: the turn ended before the harness took the message", "m2: refused: the turn ended before the harness took the message", "stopped"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := openEcho(t, 300*time.Millisecond)
			if err := e.Start(messages(types.KindUserText, "m1", "m2"), e.ask(c.line, "m1", "m2")); err != nil {
				t.Fatal(err)
			}
			if c.line.Do == "begin" {
				e.want(t, "after the start", "turn of user")
			}
			e.StopTurn()
			e.StopTurn()
			e.want(t, "who stopped the task is known only while the stop is open, so", c.want...)
			if len(e.interrupts) != 1 || !slices.Equal(e.interrupts[0], []string{"m1", "m2"}) {
				t.Fatalf("interrupted with %q open", e.interrupts)
			}
		})
	}
}

func TestATurnThatBeginsAfterTheStop(t *testing.T) {
	e := openEcho(t, 0)
	if err := e.Start(messages(types.KindUserText, "m1"), func() {}); err != nil {
		t.Fatal(err)
	}
	e.StopTurn()
	e.say(echoLine{Do: "begin"})
	e.want(t, "after the stop", "turn of user")
	e.say(echoLine{Do: "end"})
	e.want(t, "after the end", "turn of user", "m1: refused: the turn ended before the harness took the message", "stopped")
	if len(e.interrupts) != 2 {
		t.Fatalf("interrupted %d times, want at the stop and at the turn's start", len(e.interrupts))
	}
}

func TestAKilledHarnessIsNotHeard(t *testing.T) {
	e := openEcho(t, 0)
	e.Lock()
	e.Process.Send(echoLine{Do: "begin"})
	time.Sleep(50 * time.Millisecond)
	e.Process.Kill()
	e.Unlock()
	e.want(t, "after the kill", "task ended")
	if e.handled != 0 {
		t.Fatalf("%d lines heard", e.handled)
	}
}

func TestCloseReportsNoEnd(t *testing.T) {
	e := openEcho(t, 0)
	if err := e.Start(messages(types.KindUserText, "m1"), e.ask(echoLine{Do: "begin"}, "m1")); err != nil {
		t.Fatal(err)
	}
	e.want(t, "at first", "turn of user")
	e.Close()
	e.want(t, "after Close", "turn of user", "m1: "+adapter.ErrEnded.Error())
	if err := e.Discard(adapter.ErrEnded); err == nil || err.Error() != "Echo ended: exit status 0" {
		t.Fatalf("Discard = %v, not why the process ended", err)
	}
}

func TestDiscardEndsWhatTheHarnessBegan(t *testing.T) {
	e, why := openEcho(t, 0), errors.New("it has no settings")
	e.say(echoLine{Do: "begin"})
	e.want(t, "at first", "turn of harness")
	if err := e.Discard(why); err != why {
		t.Fatalf("Discard = %v, want %v", err, why)
	}
	e.want(t, "after Discard", "turn of harness", "task ended", "failed: Echo ended: signal: killed")
}

func TestAnEndBeforeCloseIsReported(t *testing.T) {
	for range 20 {
		e := openEcho(t, 0)
		e.say(echoLine{Do: "begin"})
		e.say(echoLine{Do: "die"})
		<-e.Process.Done()
		e.Close()
		if got := e.heard(); len(got) != 3 || got[1] != "task ended" {
			t.Fatalf("the events are %q, want the start and both ends", got)
		}
	}
}

// A probe asks a harness that never ran.
func TestAHarnessThatNeverRan(t *testing.T) {
	h := &Harness{}
	called := h.Get(t.Context(), "call", func(string) any { return nil }, nil)
	for what, err := range map[string]error{"Get": called, "Start": h.Start(nil, nil), "Give": h.Give(adapter.Message{}, nil)} {
		if !errors.Is(err, adapter.ErrEnded) {
			t.Errorf("%s = %v, want %v", what, err, adapter.ErrEnded)
		}
	}
	h.StopTurn()
	if !h.Idle() || !h.Over() {
		t.Error("something runs or can start")
	}
	if err := h.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

func TestQuestions(t *testing.T) {
	e := openEcho(t, 0)
	var got string
	ask := func(thread, id string, qs ...*corev1.Question) bool {
		e.Lock()
		defer e.Unlock()
		return e.Question(thread, id, &corev1.SessionQuestionAskedData{Questions: qs}, func(answers map[string]*corev1.QuestionAnswer) { got = id + answers["q"].GetText() })
	}
	answer := func(id string) error {
		text := " yes"
		return e.AnswerQuestion(context.Background(), id, map[string]*corev1.QuestionAnswer{"q": {Text: &text}})
	}
	q := &corev1.Question{Id: "q", Prompt: "Sure?", FreeText: true}
	if ask("main", "r0", q) {
		t.Fatal("a question of the main thread was asked without a turn")
	}
	e.say(echoLine{Do: "begin"})
	e.want(t, "at first", "turn of harness")
	if !ask("main", "r1", q) || ask("main", "r1", q) || ask("main", "r2") || !ask("child", "r3", q) || !ask("child", "r4", q) {
		t.Fatal("a question was not asked, or one that is asked already or that nobody can answer was")
	}
	if err := answer("r1"); err != nil || got != "r1 yes" {
		t.Fatalf("answered %q, %v", got, err)
	}
	e.DropQuestion("r3")
	if err := errors.Join(answer("r1"), answer("r3")); err == nil || err.Error() != "no pending question \"r1\"\nno pending question \"r3\"" {
		t.Fatalf("a second answer and one that nobody waits for = %v", err)
	}
	e.DropQuestions("child")
	if err := answer("r4"); err == nil {
		t.Fatal("a question outlived the turn of its thread")
	}
	e.want(t, "in the end", "turn of harness", "question r1", "question r3", "question r4")
}
