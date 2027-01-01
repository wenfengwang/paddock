// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"errors"
	"slices"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/types"
)

// TestSteerDroppedOnInterrupt: Codex drops a steered input that no step has
// taken yet when the turn is interrupted, so Deliver refuses it.
func TestSteerDroppedOnInterrupt(t *testing.T) {
	s := newScript().started().
		send("turn/steer").reply(`{'turnId':'t1'}`).
		send("turn/interrupt").reply(`{}`).
		turnCompleted(mainThread, "t1", "interrupted")
	state := s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	if err := a.codex().Deliver(text("m2", "follow-up")); err != nil {
		t.Fatal(err)
	}
	waitMethod(t, state, "turn/steer")
	if slices.ContainsFunc(a.after(50*time.Millisecond), answerTo("m2")) {
		t.Fatal("the message was answered before Codex took it")
	}
	a.StopTurn()
	if ended := a.end(); endOf(ended) != types.OutcomeStopped {
		t.Fatalf("turn ended %s", endOf(ended))
	}
	var refused *types.RefusedError
	if err := a.Wait("answer to m2", answerTo("m2")).Err; !errors.As(err, &refused) {
		t.Fatalf("the message was answered %v, want a refusal: Codex dropped the steered input", err)
	}
}

// TestSteerTakenBeforeInterrupt: a steered input Codex recorded as a
// userMessage item with our message id is taken, even when the turn is then
// interrupted.
func TestSteerTakenBeforeInterrupt(t *testing.T) {
	s := newScript().started().
		spawn(mainThread, "t1", childA, "call-a").
		turnStarted(childA, "ta1").
		send("turn/steer").reply(`{'turnId':'t1'}`).
		item("item/started", childA, "ta1", `{'type':'userMessage','id':'u-other','clientId':'m2','content':[]}`).
		steered("m2").
		send("turn/interrupt").reply(`{}`).
		turnCompleted(mainThread, "t1", "interrupted")
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	if err := a.Deliver(text("m2", "follow-up")); err != nil {
		t.Fatalf("Deliver = %v, want nil once Codex recorded the message", err)
	}
	a.StopTurn()
	a.end()
}

// TestSteerNotTakenByAChild: a userMessage item with our id on a child
// thread does not take the message.
func TestSteerNotTakenByAChild(t *testing.T) {
	s := newScript().started().
		spawn(mainThread, "t1", childA, "call-a").
		turnStarted(childA, "ta1").
		send("turn/steer").reply(`{'turnId':'t1'}`).
		item("item/started", childA, "ta1", `{'type':'userMessage','id':'u-other','clientId':'m2','content':[]}`).
		turnCompleted(mainThread, "t1", "completed")
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	err := a.Deliver(text("m2", "follow-up"))
	var refused *types.RefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("Deliver = %v, want a refusal: only a child thread reported the id", err)
	}
}
