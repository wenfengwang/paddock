// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestARecordThatCannotBeReadStopsOnlyItsAgent(t *testing.T) {
	e := newEnv(t, e2bKit(t))
	r := e.wake(ids.New("evt"))
	broken, deleted, newer := ids.New("agt"), ids.New("agt"), ids.New("agt")
	for agent, record := range map[string]string{
		broken:  `{"state":"awake","awake":true,"ready":true,"provider":"main","kind":"e2b","wakeNumber":"three"}`,
		deleted: `{"deleted":true,"provider":"sbp_1","kind":"e2b","failures":"many"}`,
		newer:   `{"state":"sleeping","provider":"main","kind":"e2b","addedLater":1,"tell":[{"event":{"eventId":"evt_1","type":"agent.sandbox.slept","addedLater":1}}]}`,
	} {
		if _, err := e.pool.Exec(e.ctx, `INSERT INTO runtime_sandboxes (agent_id, record, due_at) VALUES ($1, $2, $3)`, agent, record, e.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.svc.CheckInstances(e.ctx); err != nil {
		t.Errorf("the start: %v", err)
	}
	e.advance(r.KeepaliveAt.Sub(e.clock.Now()) + time.Second)
	if after := e.record(); !after.KeepaliveAt.After(e.clock.Now()) {
		t.Errorf("the sandbox was to be kept alive at %v, and is still at %v", r.KeepaliveAt, e.clock.Now())
	}
	if told, err := e.svc.View(e.ctx, newer); err != nil || told.Owed != 0 {
		t.Errorf("the record with fields of another release: %+v, %v", told, err)
	}
	awake, err := e.rt.ListAwakeSandboxes(e.ctx, &svcv1.ListAwakeSandboxesRequest{})
	if list := awake.GetSandboxes(); err != nil || len(list) != 1 || list[0].GetAgentId() != e.agent {
		t.Errorf("awake: %v, %v", list, err)
	}
	if n := strings.Count(e.logs.String(), broken); n < 3 {
		t.Errorf("the log names the agent %d times: %s", n, e.logs)
	}
	if states, err := e.svc.SandboxStates(e.ctx, []string{e.agent, broken}); err != nil || states[e.agent] != "awake" || states[broken] != "awake" {
		t.Errorf("the states of both: %v, %v", states, err)
	}
	if err := e.svc.ProviderChanged(e.ctx, "sbp_1"); err != nil {
		t.Errorf("a change of the provider: %v", err)
	}
	if n, err := e.svc.SleepAll(e.ctx); n != 1 || err == nil || !strings.Contains(err.Error(), broken) {
		t.Errorf("%d sandboxes sleep: %v", n, err)
	}
}
