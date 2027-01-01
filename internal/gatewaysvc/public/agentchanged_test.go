// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestAgentChangedReachesWatchesOnEveryInstance(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(public.SetTimings(200*time.Millisecond, time.Hour))
	e.createAgent(false)
	other := newEnvOn(t, e)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, res := other.stream(ctx, "/v1/agents/"+e.agent+"/watch")
	if res.StatusCode != 200 {
		t.Fatalf("watch: %d", res.StatusCode)
	}
	for next(t, ch).event != "synced" {
	}

	tell := func() {
		t.Helper()
		if err := e.ctl.UpdateAgent(e.ctx, &svcv1.UpdateAgentRequest{AgentId: e.agent, EventId: evt(), Requester: &svcv1.Requester{Actor: user.Actor}}); err != nil {
			t.Fatal(err)
		}
	}
	tell()
	e.api.mu.Lock()
	e.api.provider = "sbp_moved"
	e.api.mu.Unlock()
	tell()
	f := next(t, ch)
	if f.event != "agent" || f.data["agent"].(map[string]any)["sandboxProvider"] != "sbp_moved" {
		t.Fatalf("after the change %s %v, want the agent with its new sandbox provider", f.event, f.data)
	}
}
