// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func reviewer(model string) string {
	return fmt.Sprintf(`name: reviewer
description: Reviews pull requests.
harness: claude-code
instructions: AGENTS.md
config:
  model: %s
  permission_mode: bypass
  rules:
    allow: ["Bash(git:*)"]
    deny: []
  env:
    LOG_LEVEL: debug
  mcp_servers: []
  marketplaces: []
  plugins: []
  skills: []
secrets: []
`, model)
}

func TestAgentsBareAndFromATemplate(t *testing.T) {
	e := newEnv(t)
	bare := e.createAgent(map[string]any{"metadata": map[string]any{"team": "infra"}, "config": map[string]any{"model": "claude-opus-5-5", "permissionMode": "auto"}})
	if bare["template"] != nil || bare["sandbox"].(map[string]any)["state"] != "sleeping" || bare["projectId"] != e.project || bare["metadata"].(map[string]any)["team"] != "infra" || !ids.Valid("agt", bare["id"].(string)) {
		t.Fatalf("bare agent %v", bare)
	}
	bareID := bare["id"].(string)
	got := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + bareID})
	e.want(got, 200, "")
	cfg := e.config(bareID)
	if cfg["agent"].(map[string]any)["model"] != "claude-opus-5-5" || cfg["agent"].(map[string]any)["permissionMode"] != "auto" {
		t.Fatalf("bare config %v", cfg)
	}

	e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	chosen := ids.New("agt")
	a := e.createAgent(map[string]any{"id": chosen, "template": "reviewer@1"})
	if a["id"] != chosen || !reflect.DeepEqual(a["template"], map[string]any{"name": "reviewer", "version": float64(1), "latest": float64(1)}) {
		t.Fatalf("templated agent %v", a)
	}
	own := e.config(chosen)["agent"].(map[string]any)
	if own["model"] != "claude-sonnet-5-5" || own["permissionMode"] != "bypass" || own["env"].(map[string]any)["LOG_LEVEL"] != "debug" ||
		own["rules"].(map[string]any)["allow"].([]any)[0] != "Bash(git:*)" {
		t.Fatalf("the config of a templated agent %v", own)
	}

	for name, tc := range map[string]struct {
		body   map[string]any
		status int
		code   string
	}{
		"a template name with no version": {map[string]any{"template": "nope"}, 404, "not_found"},
		"an empty template name":          {map[string]any{"template": "@1"}, 400, "invalid_request"},
		"an unknown version":              {map[string]any{"template": "reviewer@9"}, 404, "not_found"},
		"an id in another format":         {map[string]any{"id": "agent-1"}, 400, "invalid_request"},
		"an id used by a live agent":      {map[string]any{"id": chosen}, 409, "conflict"},
		"a metadata key over 128 bytes":   {map[string]any{"metadata": map[string]any{strings.Repeat("k", 129): 1}}, 400, "invalid_request"},
		"metadata over 16 KiB":            {map[string]any{"metadata": map[string]any{"k": strings.Repeat("v", 16<<10)}}, 413, "payload_too_large"},
		"a permission mode of 0.0":        {map[string]any{"config": map[string]any{"permissionMode": "full"}}, 400, "invalid_request"},
		"an unknown effort":               {map[string]any{"config": map[string]any{"effort": "ultra"}}, 400, "invalid_request"},
		"an unknown speed":                {map[string]any{"config": map[string]any{"speed": "ultrafast"}}, 400, "invalid_request"},
		"an unknown field":                {map[string]any{"name": "x"}, 400, "invalid_request"},
	} {
		r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: tc.body})
		if r.status != tc.status || r.code(t) != tc.code {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}

	e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-opus-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	if got := e.agent(chosen)["template"]; !reflect.DeepEqual(got, map[string]any{"name": "reviewer", "version": float64(1), "latest": float64(2)}) {
		t.Fatalf("the agent's template after a new version: %v", got)
	}

	patched := e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + chosen + "/config",
		body: map[string]any{"smallModel": "claude-haiku-5-5", "env": map[string]any{"A": "1"}}})
	e.want(patched, 200, "")
	if ag := patched.json(t)["agent"].(map[string]any); ag["smallModel"] != "claude-haiku-5-5" || ag["env"].(map[string]any)["A"] != "1" || ag["model"] != "claude-sonnet-5-5" {
		t.Fatalf("the patched config %s", patched.body)
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + chosen + "/config", body: map[string]any{}}), 400, "invalid_request")

	e.want(e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sandbox/recreate", path: "/v1/agents/" + chosen + "/sandbox/recreate"}), 409, "conflict")

	page := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents?limit=1"}).json(t)
	if len(page["data"].([]any)) != 1 || page["data"].([]any)[0].(map[string]any)["id"] != chosen || page["nextCursor"] == nil {
		t.Fatalf("first page %v", page)
	}
	page = e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents?limit=1&cursor=" + page["nextCursor"].(string)}).json(t)
	if len(page["data"].([]any)) != 1 || page["data"].([]any)[0].(map[string]any)["id"] != bareID || page["nextCursor"] != nil {
		t.Fatalf("second page %v", page)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents?limit=201"}), 400, "invalid_request")

	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + bareID}), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + bareID}), 404, "not_found")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + bareID}), 404, "not_found")
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"id": bareID}}), 409, "conflict")
	e.runtime.Wait()
	if r, err := e.runtime.Record(e.ctx, bareID); err != nil || r != nil {
		t.Fatalf("the deleted agent's sandbox record: %+v %v", r, err)
	}
	page = e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents"}).json(t)
	if len(page["data"].([]any)) != 1 {
		t.Fatalf("list after the delete %v", page)
	}

	other := e.newCredential(e.newProject())
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + chosen, cred: other}), 404, "not_found")
}

func TestAgentMetadata(t *testing.T) {
	e := newEnv(t)
	a := e.createAgent(map[string]any{"metadata": map[string]any{"team": "infra", "tier": 1}})
	path := "/v1/agents/" + a["id"].(string)
	r := e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"tier": nil, "owner": "wf"}}})
	e.want(r, 200, "")
	if m := r.json(t)["metadata"].(map[string]any); len(m) != 2 || m["team"] != "infra" || m["owner"] != "wf" {
		t.Fatalf("metadata %v", m)
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{}}}), 200, "")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{strings.Repeat("k", 129): 1}}}), 400, "invalid_request")
	half := strings.Repeat("v", 9<<10)
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"a": half}}}), 200, "")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"b": half}}}), 413, "payload_too_large")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"a": nil, "b": half}}}), 200, "")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"c": 1}},
		headers: map[string]string{"Paddock-Author": `{"id":"usr_1","name":"Ada"}`}}), 200, "")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"c": 1}, "author": map[string]any{"id": "usr_1"}}}), 400, "invalid_request")
	for _, bad := range []string{"usr_1", `{"kind":"user","id":"usr_1"}`, `{"id":""}`, `{"name":"x"}`, `{"id":"` + strings.Repeat("u", 201) + `"}`} {
		r := e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"c": 2}},
			headers: map[string]string{"Paddock-Author": bad}})
		wantField(t, e, r, "Paddock-Author")
	}
}

func TestRoutesNeedACredential(t *testing.T) {
	e := newEnv(t)
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", cred: "-"}), 401, "unauthenticated")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", cred: "pdk_sk_" + strings.Repeat("a", 40)}), 401, "unauthenticated")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", cred: "pdk_st_x.y.z"}), 401, "unauthenticated")
	r := e.do(call{method: "GET", path: "/v1/nothing"})
	e.want(r, 404, "not_found")
	if r.header.Get("Request-Id") == "" {
		t.Fatal("no Request-Id")
	}
}
