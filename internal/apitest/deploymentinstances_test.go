// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func (e *env) providerNames() []string {
	e.t.Helper()
	r := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers", path: "/v1/projects/" + e.project + "/sandbox-providers"})
	e.want(r, 200, "")
	return names(e.t, r, "id")
}

func TestDeploymentInstancesComeFromTheRuntime(t *testing.T) {
	e := newEnv(t)
	before := e.rtc.instancesAsked()
	if got := e.providerNames(); len(got) != 1 || got[0] != "e2b" {
		t.Fatalf("instances %v", got)
	}
	d := e.sandboxProvider("GET", "", e.project, "e2b", nil)
	e.want(d, 200, "")
	if c := config(d.json(t)); c["domain"] != "e2b.app" || c["image"] != "paddock-claude-code" || c["idleSleepSeconds"] != float64(900) {
		t.Fatalf("e2b %s", d.body)
	}
	a := e.createAgent(nil)
	if a["sandboxProvider"] != "e2b" || a["sandbox"].(map[string]any)["scope"] != "deployment" {
		t.Fatalf("agent %v", a)
	}
	if n := e.rtc.instancesAsked() - before; n != 1 {
		t.Fatalf("%d calls within 30 s, want 1", n)
	}

	e.rtc.answerInstances(func() (*svcv1.GetDeploymentInstancesResponse, error) {
		return &svcv1.GetDeploymentInstancesResponse{Instances: []*svcv1.DeploymentInstance{
			{Name: "e2b", Kind: "e2b", Default: true, IdleSleepSeconds: 900, Domain: "e2b.app", Image: "paddock-claude-code"},
			{Name: "second", Kind: "e2b", IdleSleepSeconds: 300, Domain: "e2b.app", Image: "other"},
		}}, nil
	})
	e.clock.advance(29 * time.Second)
	if got := e.providerNames(); len(got) != 1 {
		t.Fatalf("instances within 30 s %v", got)
	}
	e.clock.advance(time.Second)
	if got := e.providerNames(); len(got) != 2 || got[0] != "e2b" || got[1] != "second" {
		t.Fatalf("instances after 30 s %v", got)
	}
	if n := e.rtc.instancesAsked() - before; n != 2 {
		t.Fatalf("%d calls, want 2", n)
	}

	e.rtc.answerInstances(func() (*svcv1.GetDeploymentInstancesResponse, error) {
		return &svcv1.GetDeploymentInstancesResponse{Instances: []*svcv1.DeploymentInstance{{Name: "e2b", Kind: "e2b"}}}, nil
	})
	e.clock.advance(30 * time.Second)
	wantField(t, e, e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{}}), "sandboxProvider")
}

func TestARuntimeWithoutInstancesRefusesAndWritesNothing(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.Unimplemented} {
		t.Run(code.String(), func(t *testing.T) {
			e := newEnv(t)
			e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
			agentID := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
			own := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_1", "image": "base"}})["id"].(string)
			agent := "/v1/agents/" + agentID

			e.rtc.answerInstances(func() (*svcv1.GetDeploymentInstancesResponse, error) {
				return nil, grpcstatus.Error(code, "the runtime does not answer")
			})
			e.clock.advance(31 * time.Second)
			agents := e.count(`SELECT count(*) FROM api_agent_registry WHERE project_id = $1`, e.project)
			providers := e.count(`SELECT count(*) FROM api_things WHERE project_id = $1`, e.project)

			for _, c := range []call{
				{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers", path: "/v1/projects/" + e.project + "/sandbox-providers"},
				{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers/{id}", path: "/v1/projects/" + e.project + "/sandbox-providers/" + own},
				{method: "PATCH", pattern: "/v1/projects/{projectId}/sandbox-providers/{id}", path: "/v1/projects/" + e.project + "/sandbox-providers/" + own,
					body: map[string]any{"name": "renamed"}},
				{method: "DELETE", pattern: "/v1/projects/{projectId}/sandbox-providers/{id}", path: "/v1/projects/" + e.project + "/sandbox-providers/" + own},
				{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{}},
				{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"sandboxProvider": "e2b"}},
				{method: "PATCH", pattern: "/v1/agents/{agentId}", path: agent, body: map[string]any{"sandboxProvider": own}},
				{method: "POST", pattern: "/v1/agents/{agentId}/fork", path: agent + "/fork", body: map[string]any{}},
				{method: "GET", pattern: "/v1/agents/{agentId}", path: agent},
				{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents"},
			} {
				r := e.do(c)
				if r.status != 503 || !r.is(t, "unavailable(disconnected)") {
					t.Fatalf("%s %s: %d %s, want 503 unavailable(disconnected)", c.method, c.path, r.status, r.body)
				}
			}
			if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE project_id = $1`, e.project); n != agents {
				t.Fatalf("%d agents, want %d", n, agents)
			}
			if n := e.count(`SELECT count(*) FROM api_things WHERE project_id = $1 AND doc->>'name' <> 'renamed'`, e.project); n != providers {
				t.Fatalf("%d sandbox providers as they were, want %d", n, providers)
			}
			if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE id = $1 AND sandbox_provider = 'e2b'`, agentID); n != 1 {
				t.Fatal("the agent changed")
			}
		})
	}
}
