// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/corejson"
	gwlifecycle "github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

// fork makes a copy of the agent, as the runtime does.
func (e *env) fork() *env {
	e.t.Helper()
	copied := *e
	copied.agent = ids.New("agt")
	life := gwlifecycle.New(gwlifecycle.Options{Store: e.store, Pool: e.db.Pool, Forked: e.svc.Forked})
	if err := life.BeginFork(e.ctx, e.agent, copied.agent, "op_1", ""); err != nil {
		e.t.Fatal(err)
	}
	stop := &svcv1.SandboxEvent{EventId: ids.New("evt"), Type: "agent.sandbox.rebooted", OccurredAt: corejson.FormatTime(time.Now()),
		Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "cold_boot"}}}}
	if _, err := life.AppendSandboxEvent(e.ctx, e.agent, stop); err != nil {
		e.t.Fatal(err)
	}
	for range 2 {
		if _, err := life.CopyLog(e.ctx, e.agent, copied.agent, "op_1", stop.GetEventId()); err != nil {
			e.t.Fatal(err)
		}
	}
	for _, agent := range []string{e.agent, copied.agent} {
		if err := life.EndFork(e.ctx, agent, "op_1"); err != nil {
			e.t.Fatal(err)
		}
	}
	return &copied
}

func TestAForkLeavesTheInboxToItsSource(t *testing.T) {
	e := newEnv(t)
	listed := "harness: claude-code\n\n# what it reacts to\ninbox:\n  github: inbox/github.ts   # the repository\n\ninstructions: AGENTS.md   # the prompt\n"
	e.ofTemplate(files{"paddock.yaml": listed, "AGENTS.md": "Be kind.\n", "inbox/github.ts": "export default () => {}\n"})
	live := e.live()
	e.runs(e.session(&corev1.LayerConfig{}), live)
	address := e.url("github")

	fork := e.fork()
	first := fork.live()
	subject, body, _ := strings.Cut(first.Message, "\n\n")
	if first.Author != "paddock" || first.Previous != live.CommitID || first.SessionID != "" || subject != "Leave the inbox to "+e.agent || !strings.Contains(body, "list it under inbox in paddock.yaml") {
		t.Errorf("the fork's first commit is %+v", first)
	}
	same(t, "files", first.Files, []string{"paddock.yaml"})
	if got, want := fork.read("paddock.yaml"), "harness: claude-code\n\ninstructions: AGENTS.md   # the prompt\n"; got != want {
		t.Errorf("the fork's paddock.yaml is\n%swant\n%s", got, want)
	}
	if fork.read("inbox/github.ts") != "export default () => {}\n" {
		t.Error("the function is gone")
	}
	fork.isGood("in the fork of an agent that runs", first)
	if got := fork.template(); got.GetVersion() != 3 || got.GetCommits()[3] != live.CommitID {
		t.Errorf("the fork's template is %v", got)
	}
	events := fork.log()
	if last := events[len(events)-1]; last.Type != "agent.commit.accepted" || last.Actor != "system" || last.Data["commit"] != first.CommitID || len(fork.versions()) != 2 {
		t.Errorf("the fork's log ends with %+v, with %d versions", last, len(fork.versions()))
	}
	if n := e.count(`SELECT count(*) FROM gw_inbox_entries WHERE agent_id = $1`, fork.agent); n != 0 {
		t.Errorf("the fork has %d entries", n)
	}
	if e.live().CommitID != live.CommitID || e.url("github") != address {
		t.Error("the source changed")
	}

	c := fork.clone()
	c.Write("paddock.yaml", listed)
	c.Commit("Handle the events here too")
	fork.pushed(c)
	if fork.url("github") == address {
		t.Error("the fork's entry has the source's address")
	}
}

func TestAForkWithoutEntriesHasNoCommitOfItsOwn(t *testing.T) {
	e := newEnv(t)
	live := e.create(nil)
	if fork := e.fork(); fork.live().CommitID != live.CommitID || len(fork.versions()) != 1 {
		t.Errorf("the fork has %d versions", len(fork.versions()))
	}
}
