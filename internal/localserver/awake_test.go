// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
)

func TestHowLongAnEventKeepsTheSandboxAwake(t *testing.T) {
	t.Parallel()
	ch := startChain(t)
	ch.publish(t, "editions", "", edition(1, "", "if (n === 0) return Response.json({});"))
	a := ch.cutAgent(t)
	a.idleSleep(paddock.Null[int64]())
	ignored := func() { request(t, "POST", *a.entries()["work"].URL, "", `{"n":0}`) }
	awake := func() time.Duration {
		t.Helper()
		handled, slept := a.wait("the event is handled", is("agent.inbox.handled")), a.wait("the sandbox sleeps", is("agent.sandbox.slept"))
		times := make([]time.Time, 2)
		for i, e := range []paddock.Event{handled, slept} {
			var err error
			if times[i], err = time.Parse(time.RFC3339Nano, e.OccurredAt); err != nil {
				t.Fatal(err)
			}
		}
		return times[1].Sub(times[0])
	}

	a.ask(nil, "hello")
	ignored()
	if d := awake(); d >= 30*time.Second {
		t.Errorf("an event kept a sandbox awake that a message had woken: it slept %v later", d)
	}

	ignored()
	a.wait("the event wakes the sandbox", is("agent.sandbox.woke", `"trigger":"inbox"`))
	if d := awake(); d < 30*time.Second || d > 60*time.Second {
		t.Errorf("a sandbox that an event woke slept %v after it, want 30 s to 60 s", d)
	}
	if n := a.count(is("session.turn.started")); n != 1 {
		t.Errorf("%d turns, want only that of the message", n)
	}
}

func TestTheSandboxStaysAwakeUntilItIsSetUp(t *testing.T) {
	t.Parallel()
	ch := startChain(t)
	files := edition(1, "", "")
	files["paddock.yaml"] += "environment:\n  setup: setup.sh\n"
	files["setup.sh"] = "touch ~/here; while [ ! -e ~/on ]; do sleep 0.1; done\n"
	ch.publish(t, "editions", "", files)
	a := ch.cutAgent(t)
	a.until("the setup script runs", a.exists(a.home("here")))

	r := a.send(nil, "hello")
	if _, err := a.c.Session(r.SessionID).Stop(context.Background(), paddock.StopRequest{}); err != nil {
		t.Fatal(err)
	}
	a.wait("nothing is left to do", is("message.cancelled", r.MessageID))
	a.idleSleep(paddock.Null[int64]())
	time.Sleep(6 * time.Second) // twice that
	ag, err := a.c.Agent(a.id).Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ag.Sandbox.State != paddock.AgentSandboxStateAwake || !slices.Equal(ag.Sandbox.Holds, []paddock.SandboxHold{"setup"}) {
		t.Errorf("while its setup script runs, the sandbox is %s with the holds %q", ag.Sandbox.State, ag.Sandbox.Holds)
	}
	a.touch(a.home("on"))
	a.wait("the script ends", is("agent.setup.completed"))
	a.sleeps()
	if n := a.count(is("agent.sandbox.slept")); n != 1 {
		t.Errorf("the sandbox slept %d times, want once, after the script\n%s", n, a.log())
	}
}
