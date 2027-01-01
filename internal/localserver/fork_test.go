// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
)

func TestAForkLeavesNothingOfItsSourceRunning(t *testing.T) {
	t.Parallel()
	ch := startChain(t)
	ch.publish(t, "editions", "", edition(1, "", ""))
	a := ch.cutAgent(t)
	a.ask(nil, "hello")
	a.saw("its entry is loaded, and nothing wakes it any more", is("agent.inbox.opened"))
	fork := func() {
		t.Helper()
		forked, err := a.c.Agent(a.id).Fork(context.Background(), paddock.ForkRequest{})
		if err != nil {
			t.Fatal(err)
		}
		b := &flowAgent{t: t, c: a.c, id: forked.ID}
		b.wait("the fork has the files", is("agent.sandbox.woke", "fork"))
	}
	stopped := func(when string) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); len(a.processes()) > 0; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("%s, these still run: %v", when, a.processes())
				return
			}
		}
	}

	fork()
	stopped("after a fork of the agent")
	ch.stop()
	ch.start()
	res, err := a.c.Agent(a.id).Exec.Run(context.Background(), paddock.ExecRequest{Command: []string{"echo", "here"}})
	if err != nil || res.Stdout != "here\n" {
		t.Errorf("a command on the source, after a restart of the server: %+v %v", res, err)
	}

	fork()
	if err := a.c.Agent(a.id).Delete(context.Background()); err != nil {
		t.Fatal(err)
	}
	stopped("after a fork of the agent and its deletion")
}
