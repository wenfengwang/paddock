// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
)

func TestAgentSandboxFields(t *testing.T) {
	e := newEnv(t)
	created := e.createAgent(map[string]any{"idleSleepSeconds": 400})
	id := created["id"].(string)
	path := "/v1/agents/" + id
	get := func() map[string]any {
		r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: path})
		e.want(r, 200, "")
		return r.json(t)
	}
	patch := func(body map[string]any) result {
		return e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: body})
	}
	a := get()
	sandbox := a["sandbox"].(map[string]any)
	if a["idleSleepSeconds"] != float64(400) || sandbox["idleSleepSeconds"] != float64(400) {
		t.Fatalf("agent %v", a)
	}
	if facts, err := projection.ReadAgent(e.ctx, e.pool, id); err != nil || facts.IdleSleep != 400 {
		t.Fatalf("the gateway sleeps the agent after %+v, %v", facts, err)
	}
	e.want(patch(map[string]any{"idleSleepSeconds": nil}), 200, "")
	if a := get(); a["idleSleepSeconds"] != nil || a["sandbox"].(map[string]any)["idleSleepSeconds"] != float64(900) {
		t.Fatalf("after removing the agent's idle sleep %v", a)
	}
	wantField(t, e, patch(map[string]any{"idleSleepSeconds": 100}), "idleSleepSeconds")
	wantField(t, e, e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
		body: map[string]any{"idleSleepSeconds": 90000}}), "idleSleepSeconds")
	e.want(patch(map[string]any{"idleSleepSeconds": 0}), 200, "")
	if a := get(); a["idleSleepSeconds"] != float64(0) || a["sandbox"].(map[string]any)["idleSleepSeconds"] != float64(0) {
		t.Fatalf("an idle sleep of never %v", a)
	}
	e.want(patch(map[string]any{"sandbox": map[string]any{}}), 400, "invalid_request")

	e.want(e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/exec", path: path + "/exec", body: map[string]any{"command": []string{"true"}}}), 200, "")
	sbp := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_k", "image": "t"}})["id"].(string)
	moved := patch(map[string]any{"sandboxProvider": sbp})
	e.want(moved, 200, "")
	if a := moved.json(t); a["sandboxProvider"] != sbp || a["sandbox"].(map[string]any)["provider"] != "e2b" {
		t.Fatalf("a changed sandbox provider moved the current sandbox: %v", a)
	}

	list := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents"})
	e.want(list, 200, "")
	for _, item := range list.json(t)["data"].([]any) {
		if h := item.(map[string]any)["sandbox"].(map[string]any)["holds"]; h != nil {
			t.Fatalf("holds %v in a list", h)
		}
	}
	r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sandbox/recreate", path: path + "/sandbox/recreate"})
	e.want(r, 409, "conflict")
	if reason := r.json(t)["error"].(map[string]any)["reason"]; reason != "not_lost" {
		t.Fatalf("reason %v", reason)
	}
}

func TestAgentSelfEdit(t *testing.T) {
	e := newEnv(t)
	agents := call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents"}
	const pattern = "/v1/agents/{agentId}"
	get := func(id string) any {
		t.Helper()
		r := e.do(call{method: "GET", pattern: pattern, path: "/v1/agents/" + id})
		e.want(r, 200, "")
		return r.json(t)["selfEdit"]
	}
	patch := func(id string, body map[string]any) result {
		return e.do(call{method: "PATCH", pattern: pattern, path: "/v1/agents/" + id, body: body})
	}
	if a := e.createAgent(nil); a["selfEdit"] != true || get(a["id"].(string)) != true {
		t.Fatalf("a new agent may not change itself: %v", a)
	}
	a := e.createAgent(map[string]any{"selfEdit": false})
	id := a["id"].(string)
	if a["selfEdit"] != false || get(id) != false {
		t.Fatalf("created with selfEdit false: %v", a)
	}
	e.want(patch(id, map[string]any{"metadata": map[string]any{"k": "v"}}), 200, "")
	if get(id) != false {
		t.Fatal("a change of the metadata turned selfEdit on")
	}
	on := patch(id, map[string]any{"selfEdit": true})
	e.want(on, 200, "")
	if on.json(t)["selfEdit"] != true || get(id) != true {
		t.Fatalf("turned on: %s", on.body)
	}
	wantField(t, e, patch(id, map[string]any{"selfEdit": nil}), "selfEdit")
	agents.body = map[string]any{"selfEdit": "no"}
	wantField(t, e, e.do(agents), "selfEdit")
}

func TestTokenTTLDefaultsToAnHour(t *testing.T) {
	e := newEnv(t)
	id := e.createAgent(nil)["id"].(string)
	before := e.clock.Now()
	r := e.do(e.mint(id, map[string]any{"author": author}))
	e.want(r, 200, "")
	expires, err := time.Parse(time.RFC3339, r.json(t)["expiresAt"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if ttl := expires.Sub(before); ttl < time.Hour-time.Minute || ttl > time.Hour+time.Minute {
		t.Fatalf("a token without ttlSeconds expires in %v", ttl)
	}
}

func TestAgentIdleSleepOfItsInstance(t *testing.T) {
	e := newEnv(t)
	sandboxIdle := func(a map[string]any) any { return a["sandbox"].(map[string]any)["idleSleepSeconds"] }
	get := func(id string) map[string]any {
		r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + id})
		e.want(r, 200, "")
		return r.json(t)
	}
	sbp := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_k", "image": "t", "idleSleepSeconds": 300}})["id"].(string)

	created := e.createAgent(map[string]any{"sandboxProvider": sbp})
	id := created["id"].(string)
	if sandboxIdle(created) != float64(300) || sandboxIdle(get(id)) != float64(300) {
		t.Fatalf("an agent on an instance of 300 s reads %v at create, %v at GET", sandboxIdle(created), sandboxIdle(get(id)))
	}
	own := e.createAgent(map[string]any{"sandboxProvider": sbp, "idleSleepSeconds": 400})
	if sandboxIdle(own) != float64(400) || sandboxIdle(get(own["id"].(string))) != float64(400) {
		t.Fatalf("an agent's own idle sleep over its instance's: %v", own)
	}
	builtin := e.createAgent(nil)
	if sandboxIdle(builtin) != float64(900) || sandboxIdle(get(builtin["id"].(string))) != float64(900) {
		t.Fatalf("an agent on builtin reads %v, want the runtime's 900", sandboxIdle(builtin))
	}

	e.want(e.sandboxProvider("PATCH", "", e.project, sbp, map[string]any{"kind": "e2b", "config": map[string]any{"idleSleepSeconds": 1200}}), 200, "")
	if a := get(id); sandboxIdle(a) != float64(1200) {
		t.Fatalf("after the instance's idle sleep changed to 1200: %v", sandboxIdle(a))
	}
	if a := get(own["id"].(string)); sandboxIdle(a) != float64(400) {
		t.Fatalf("an agent's own idle sleep after its instance's changed: %v", sandboxIdle(a))
	}
	e.want(e.sandboxProvider("PATCH", "", e.project, sbp, map[string]any{"kind": "e2b", "config": map[string]any{"idleSleepSeconds": nil}}), 200, "")
	if a := get(id); sandboxIdle(a) != float64(600) {
		t.Fatalf("after the instance's idle sleep was removed: %v, want the kind's 600", sandboxIdle(a))
	}

	priv, host := e.sshKeys()
	ssh := e.createSandboxProvider("", e.project, map[string]any{"kind": "ssh",
		"config": map[string]any{"host": "10.0.0.7", "user": "paddock", "privateKey": priv, "hostKey": host}})["id"].(string)
	onSSH := e.createAgent(map[string]any{"sandboxProvider": ssh})
	if sandboxIdle(onSSH) != float64(0) || sandboxIdle(get(onSSH["id"].(string))) != float64(0) {
		t.Fatalf("an agent on an SSH instance that sets none reads %v, want never", sandboxIdle(onSSH))
	}
}
