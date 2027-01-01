// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"errors"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/authz"
)

func TestSandboxPrimitivesAreServed(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	const pattern = "/v1/agents/{agentId}/exec"
	path := "/v1/agents/" + agentID + "/exec"
	body := map[string]any{"command": []string{"echo", "hi"}}

	r := e.do(call{method: "POST", pattern: pattern, path: path, body: body})
	e.want(r, 200, "")
	if got := string(r.body); !strings.Contains(got, "event: stdout\ndata: {\"data\":\"hi\\n\"}\n\nevent: exit\ndata: {\"exitCode\":0,") {
		t.Fatalf("exec %q", got)
	}
	if r.header.Get("Request-Id") == "" {
		t.Fatal("no Request-Id")
	}

	e.want(e.do(call{method: "POST", pattern: pattern, path: path, body: body, cred: "-"}), 401, "unauthenticated")
	e.want(e.do(call{method: "POST", pattern: pattern, path: "/v1/agents/agt_01JEXAMPLEEXAMPLEEXAMPLEEXA/exec", body: body}), 404, "not_found")

	reader := e.token(agentID, map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"files:read"}})
	e.want(e.do(call{method: "POST", pattern: pattern, path: path, body: body, cred: reader}), 403, "forbidden")
	runner := e.token(agentID, map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"terminal"}})
	e.want(e.do(call{method: "POST", pattern: pattern, path: path, body: body, cred: runner}), 200, "")

	other := e.createAgent(nil)["id"].(string)
	e.want(e.do(call{method: "POST", pattern: pattern, path: "/v1/agents/" + other + "/exec", body: body, cred: runner}), 404, "not_found")
}

func TestSandboxesRunRefusalReachesTheCaller(t *testing.T) {
	e := newEnv(t)
	const pattern = "/v1/agents/{agentId}/exec"
	body := map[string]any{"command": []string{"echo", "hi"}}

	running := e.createAgent(nil)["id"].(string)
	e.want(e.do(call{method: "POST", pattern: pattern, path: "/v1/agents/" + running + "/exec", body: body}), 200, "")
	uses := e.plugin.takeUses()
	if len(uses) != 1 || uses[0].Action != authz.SandboxesRun || uses[0].Agent != running || uses[0].Identity != (authz.Identity{}) {
		t.Fatalf("the start asked %+v", uses)
	}
	if d := uses[0].Details; len(d) != 4 || d["provider"] != "e2b" || d["scope"] != "deployment" {
		t.Fatalf("the start's details %v", d)
	}

	e.plugin.setRefuseUse("sandboxes are paused for this project")
	refused := e.createAgent(nil)["id"].(string)
	r := e.do(call{method: "POST", pattern: pattern, path: "/v1/agents/" + refused + "/exec", body: body})
	e.want(r, 403, "forbidden")
	if got, _ := r.json(t)["error"].(map[string]any); got["reason"] != "sandbox_refused" || got["message"] != "sandboxes are paused for this project" {
		t.Fatalf("a refused start answered %s", r.body)
	}

	e.want(e.do(call{method: "POST", pattern: pattern, path: "/v1/agents/" + running + "/exec", body: body}), 200, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/files", path: "/v1/agents/" + running + "/files?path=/home/user"}), 200, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + refused}), 200, "")
	for _, u := range e.plugin.takeUses() {
		if u.Agent == running {
			t.Fatalf("the running sandbox was asked about: %+v", u)
		}
	}
}

func TestSandboxesRunPluginErrorAllows(t *testing.T) {
	e := newEnv(t)
	e.plugin.failUse(errors.New("the plugin's store is down"))
	agent := e.createAgent(nil)["id"].(string)
	e.want(e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/exec", path: "/v1/agents/" + agent + "/exec",
		body: map[string]any{"command": []string{"echo", "hi"}}}), 200, "")
	if uses := e.plugin.takeUses(); len(uses) != 1 || uses[0].Action != authz.SandboxesRun {
		t.Fatalf("the start asked %+v", uses)
	}
}
