// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/sandboxproviders"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func (e *env) sandboxProviders(cred, project string) call {
	return call{method: "POST", pattern: "/v1/projects/{projectId}/sandbox-providers", path: "/v1/projects/" + project + "/sandbox-providers", cred: cred}
}

func (e *env) sandboxProvider(method, cred, project, id string, body any) result {
	e.t.Helper()
	return e.do(call{method: method, pattern: "/v1/projects/{projectId}/sandbox-providers/{id}", path: "/v1/projects/" + project + "/sandbox-providers/" + id, cred: cred, body: body})
}

func named(body map[string]any) map[string]any {
	if _, ok := body["name"]; !ok {
		body["name"] = ids.New("name")
	}
	return body
}

func (e *env) createSandboxProvider(cred, project string, body map[string]any) map[string]any {
	e.t.Helper()
	c := e.sandboxProviders(cred, project)
	c.body = named(body)
	r := e.do(c)
	e.want(r, 200, "")
	noSecret(e.t, r)
	return r.json(e.t)
}

func noSecret(t *testing.T, r result) {
	t.Helper()
	for _, s := range []string{"apiKey", "privateKey", "e2b_secret", "ib_secret"} {
		if strings.Contains(string(r.body), s) {
			t.Fatalf("the answer holds %s: %s", s, r.body)
		}
	}
}

func wantField(t *testing.T, e *env, r result, field string) {
	t.Helper()
	e.want(r, 400, "invalid_request")
	details, _ := r.json(t)["error"].(map[string]any)["details"].(map[string]any)
	if details["field"] != field {
		t.Fatalf("field %v, want %s: %s", details["field"], field, r.body)
	}
}

func config(v map[string]any) map[string]any { return v["config"].(map[string]any) }

func TestSandboxProviders(t *testing.T) {
	e := newEnv(t)
	e2b := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_1", "image": "base"}})
	if e2b["kind"] != "e2b" || !ids.Valid("sbp", e2b["id"].(string)) || e2b["createdAt"] == nil {
		t.Fatalf("created %v", e2b)
	}
	if c := config(e2b); c["domain"] != "e2b.app" || c["image"] != "base" || c["idleSleepSeconds"] != float64(600) || len(c) != 3 {
		t.Fatalf("config %v", c)
	}
	if got := e.stored(e2b["id"].(string))["idleSleepSeconds"]; got != nil {
		t.Fatalf("the kind's idle sleep was stored: %v", got)
	}
	time.Sleep(10 * time.Millisecond)
	ib := e.createSandboxProvider("", e.project, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_1", "endpoint": "https://ib.example.com/", "image": "snap-base", "idleSleepSeconds": 0}})
	if c := config(ib); c["endpoint"] != "https://ib.example.com" || c["image"] != "snap-base" || c["idleSleepSeconds"] != float64(0) || len(c) != 3 {
		t.Fatalf("config %v", c)
	}
	e2bID, ibID := e2b["id"].(string), ib["id"].(string)

	for _, tc := range []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"kind": "local", "config": map[string]any{}}, "kind"},
		{map[string]any{"kind": "builtin", "config": map[string]any{}}, "kind"},
		{map[string]any{"kind": "nope", "config": map[string]any{}}, "kind"},
		{map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "k"}}, "config.image"},
		{map[string]any{"kind": "e2b", "config": map[string]any{"image": "t"}}, "config.apiKey"},
		{map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "k", "image": "t", "x": 1}}, "config.x"},
		{map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "k", "image": "t", "idleSleepSeconds": 100}}, "config.idleSleepSeconds"},
		{map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "k", "image": "t", "domain": "Not A Host"}}, "config.domain"},
		{map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "k", "endpoint": "ftp://x"}}, "config.endpoint"},
		{map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "k", "endpoint": "http://ib.example.com"}}, "config.endpoint"},
		{map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "k", "image": "s", "domain": "e2b.app"}}, "config.domain"},
		{map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "k"}}, "config.image"},
		{map[string]any{"kind": "instabox", "config": map[string]any{"image": "s"}}, "config.apiKey"},
		{map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "k", "image": "s", "idleSleepSeconds": 86401}}, "config.idleSleepSeconds"},
		{map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "k", "image": "not a snapshot"}}, "config.image"},
	} {
		c := e.sandboxProviders("", e.project)
		c.body = named(tc.body)
		wantField(t, e, e.do(c), tc.field)
	}

	list := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers", path: "/v1/projects/" + e.project + "/sandbox-providers"})
	e.want(list, 200, "")
	noSecret(t, list)
	if got := names(t, list, "id"); len(got) != 3 || got[0] != "e2b" || got[1] != ibID || got[2] != e2bID {
		t.Fatalf("list %v", got)
	}
	if items := list.json(t)["data"].([]any); items[0].(map[string]any)["scope"] != "deployment" || items[1].(map[string]any)["scope"] != "project" ||
		items[1].(map[string]any)["default"] != false || items[1].(map[string]any)["createdAt"] == nil {
		t.Fatalf("list %s", list.body)
	}
	if next, given := list.json(t)["nextCursor"]; !given || next != nil {
		t.Fatalf("the list is whole, and says that more comes: %s", list.body)
	}
	got := e.sandboxProvider("GET", "", e.project, e2bID, nil)
	e.want(got, 200, "")
	noSecret(t, got)
	deployment := e.sandboxProvider("GET", "", e.project, "e2b", nil)
	e.want(deployment, 200, "")
	noSecret(t, deployment)
	if d := deployment.json(t); d["id"] != "e2b" || d["name"] != "e2b" || d["kind"] != "e2b" || d["scope"] != "deployment" || d["default"] != true ||
		d["createdAt"] != nil || config(d)["image"] != "paddock-claude-code" || config(d)["domain"] != "e2b.app" || config(d)["idleSleepSeconds"] != float64(900) {
		t.Fatalf("deployment instance %s", deployment.body)
	}
	e.want(e.sandboxProvider("PATCH", "", e.project, "e2b", map[string]any{"kind": "e2b", "config": map[string]any{"image": "x"}}), 403, "forbidden")
	e.want(e.sandboxProvider("PATCH", "", e.project, "e2b", map[string]any{"kind": "local"}), 403, "forbidden")
	e.want(e.sandboxProvider("DELETE", "", e.project, "e2b", nil), 403, "forbidden")
	e.want(e.sandboxProvider("GET", "", e.project, "builtin", nil), 404, "not_found")
	e.want(e.sandboxProvider("PATCH", "", e.project, "builtin", map[string]any{"kind": "e2b", "config": map[string]any{"image": "x"}}), 404, "not_found")
	e.want(e.sandboxProvider("DELETE", "", e.project, "builtin", nil), 404, "not_found")
	e.want(e.sandboxProvider("GET", "", e.project, ids.New("sbp"), nil), 404, "not_found")

	other := e.newProject()
	otherKey := e.newCredential(other)
	foreign := e.createSandboxProvider(otherKey, other, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_2", "image": "t"}})["id"].(string)
	e.want(e.sandboxProvider("GET", otherKey, other, e2bID, nil), 404, "not_found")
	e.want(e.sandboxProvider("PATCH", otherKey, other, e2bID, map[string]any{"kind": "e2b", "config": map[string]any{"image": "x"}}), 404, "not_found")
	e.want(e.sandboxProvider("DELETE", otherKey, other, e2bID, nil), 404, "not_found")
	e.want(e.sandboxProvider("GET", "", other, foreign, nil), 403, "forbidden")
	e.want(e.sandboxProvider("GET", "", e.project, foreign, nil), 404, "not_found")

	r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"sandboxProvider": foreign}})
	wantField(t, e, r, "sandboxProvider")
	r = e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"sandboxProvider": ids.New("sbp")}})
	wantField(t, e, r, "sandboxProvider")
	plain := e.createAgent(nil)
	if plain["sandboxProvider"] != "e2b" || plain["sandbox"].(map[string]any)["provider"] != "e2b" || plain["sandbox"].(map[string]any)["scope"] != "deployment" {
		t.Fatalf("agent %v", plain)
	}
	agentID := plain["id"].(string)
	patch := func(provider string) result {
		return e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, body: map[string]any{"sandboxProvider": provider}})
	}
	wantField(t, e, patch(foreign), "sandboxProvider")
	wantField(t, e, patch("nope"), "sandboxProvider")
	r = patch(e2bID)
	e.want(r, 200, "")
	if a := r.json(t); a["sandboxProvider"] != e2bID || a["sandbox"].(map[string]any)["provider"] != e2bID || a["sandbox"].(map[string]any)["scope"] != "project" {
		t.Fatalf("agent %s", r.body)
	}
	r = e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID,
		body: map[string]any{"sandboxProvider": ibID, "metadata": map[string]any{strings.Repeat("k", 129): 1}}})
	e.want(r, 400, "invalid_request")
	r = e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID})
	e.want(r, 200, "")
	if r.json(t)["sandboxProvider"] != e2bID {
		t.Fatalf("a refused update changed the sandbox provider: %s", r.body)
	}
	inUse := func(r result, agent string) {
		t.Helper()
		e.want(r, 409, "conflict")
		if e := r.json(t)["error"].(map[string]any); e["reason"] != "sandbox_provider_in_use" || e["details"].(map[string]any)["agentId"] != agent {
			t.Fatalf("error %v", e)
		}
	}
	inUse(e.sandboxProvider("DELETE", "", e.project, e2bID, nil), agentID)

	e.setSandbox(agentID, map[string]any{"sandboxId": "sbx-1", "provider": e2bID, "kind": "e2b"})
	r = e.sandboxProvider("PATCH", "", e.project, e2bID, map[string]any{"kind": "instabox"})
	wantField(t, e, r, "kind")
	r = e.sandboxProvider("PATCH", "", e.project, e2bID, map[string]any{"config": map[string]any{"image": "next"}})
	wantField(t, e, r, "kind")
	r = e.sandboxProvider("PATCH", "", e.project, e2bID, map[string]any{"kind": "e2b", "config": map[string]any{"idleSleepSeconds": 5}})
	wantField(t, e, r, "config.idleSleepSeconds")
	r = e.sandboxProvider("PATCH", "", e.project, e2bID, map[string]any{"kind": "e2b", "config": map[string]any{"image": "next"}})
	e.want(r, 200, "")
	noSecret(t, r)
	if c := config(r.json(t)); c["image"] != "next" || c["domain"] != "e2b.app" || c["idleSleepSeconds"] != float64(600) {
		t.Fatalf("config %v", c)
	}
	if n := e.rtc.toldOf(e2bID, false); n != 1 {
		t.Fatalf("the runtime was told of %d changes, want 1", n)
	}
	r = e.sandboxProvider("PATCH", "", e.project, e2bID, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_3", "domain": "e2b.example.com", "image": "t2", "idleSleepSeconds": 300}})
	e.want(r, 200, "")
	noSecret(t, r)
	if c := config(r.json(t)); c["image"] != "t2" || c["domain"] != "e2b.example.com" || c["idleSleepSeconds"] != float64(300) {
		t.Fatalf("config %v", c)
	}
	r = e.sandboxProvider("PATCH", "", e.project, e2bID, map[string]any{"kind": "e2b", "config": map[string]any{"idleSleepSeconds": nil}})
	e.want(r, 200, "")
	if c := config(r.json(t)); c["image"] != "t2" || c["idleSleepSeconds"] != float64(600) {
		t.Fatalf("config after null %v", c)
	}
	if n := e.rtc.toldOf(e2bID, false); n != 3 {
		t.Fatalf("the runtime was told of %d changes, want 3", n)
	}
	if r, err := e.runtime.Record(e.ctx, agentID); err != nil || r.SandboxID != "sbx-1" || r.Provider != e2bID {
		t.Fatalf("a change moved the sandbox: %+v %v", r, err)
	}

	r = patch(ibID)
	e.want(r, 200, "")
	inUse(e.sandboxProvider("DELETE", "", e.project, e2bID, nil), agentID)
	e.setSandbox(agentID, map[string]any{"lost": true, "state": "lost"})
	inUse(e.sandboxProvider("DELETE", "", e.project, e2bID, nil), agentID)
	inUse(e.sandboxProvider("DELETE", "", e.project, ibID, nil), agentID)
	e.exec(`DELETE FROM runtime_sandboxes WHERE agent_id = $1`, agentID)
	e.want(e.sandboxProvider("DELETE", "", e.project, e2bID, nil), 204, "")
	e.want(e.sandboxProvider("GET", "", e.project, e2bID, nil), 404, "not_found")
	wantField(t, e, patch(e2bID), "sandboxProvider")

	e.exec(`UPDATE api_agent_registry SET state = 'deleted' WHERE id = $1`, agentID)
	e.want(e.sandboxProvider("DELETE", "", e.project, ibID, nil), 204, "")
}

func TestSandboxProviderSecretUnchanged(t *testing.T) {
	e := newEnv(t)
	id := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_9", "image": "base"}})["id"].(string)
	e.want(e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "e2b", "config": map[string]any{"image": "t"}}), 200, "")
	if n := e.count(`SELECT count(*) FROM api_things WHERE id = $1 AND (position('e2b_secret_9'::bytea in sealed) > 0 OR doc::text LIKE '%e2b_secret_9%')`, id); n != 0 {
		t.Fatal("the store holds the key in the clear")
	}
}

func (e *env) instaboxDown(down *atomic.Bool) {
	e.vendors.InstaBox.Fail = func(*http.Request) *sandbox.Answer {
		if down.Load() {
			return &sandbox.Answer{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "the InstaBox API does not answer"}
		}
		return nil
	}
}

func TestSandboxProviderInUse(t *testing.T) {
	e := newEnv(t)
	id := e.createSandboxProvider(e.cred, e.project, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_1", "image": "snap-base"}})["id"].(string)
	agentID := e.createAgent(map[string]any{"sandboxProvider": id})["id"].(string)
	del := call{method: "DELETE", pattern: "/v1/projects/{projectId}/sandbox-providers/{id}", path: "/v1/projects/" + e.project + "/sandbox-providers/" + id}
	r := e.do(del)
	e.want(r, 409, "conflict(sandbox_provider_in_use)")
	if er := r.json(t)["error"].(map[string]any); er["details"].(map[string]any)["agentId"] != agentID || er["retryable"] != false {
		t.Fatalf("in use: %s", r.body)
	}
	e.setSandbox(agentID, map[string]any{"sandboxId": "m_gone", "provider": id, "kind": "instabox"})
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, body: map[string]any{"sandboxProvider": "e2b"}}), 200, "")
	wantInUse(t, e, e.do(del), agentID)

	var down atomic.Bool
	down.Store(true)
	e.instaboxDown(&down)
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID}), 204, "")
	admin := e.adminCredential()
	r = e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + e.project, cred: admin})
	e.want(r, 409, "conflict")
	if er := r.json(t)["error"].(map[string]any); er["reason"] != "project_not_empty" {
		t.Fatalf("the project's delete: %s", r.body)
	}
	e.want(e.do(del), 204, "")
	e.want(e.sandboxProvider("GET", "", e.project, id, nil), 404, "not_found")
	e.runtime.Wait()
	e.runtime.Tick(e.ctx)
	e.runtime.Wait()
	if r, err := e.runtime.Record(e.ctx, agentID); err != nil || r != nil {
		t.Fatalf("the orphan on the deleted instance is kept: %+v %v", r, err)
	}
}

func TestAgentDeleteWithTheProviderDown(t *testing.T) {
	e := newEnv(t)
	id := e.createSandboxProvider(e.cred, e.project, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_1", "image": "snap-base"}})["id"].(string)
	agentID := e.createAgent(map[string]any{"sandboxProvider": id})["id"].(string)
	e.setSandbox(agentID, map[string]any{"sandboxId": "m_gone", "provider": id, "kind": "instabox"})
	var down atomic.Bool
	down.Store(true)
	e.instaboxDown(&down)

	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID}), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID}), 404, "not_found")
	e.runtime.Wait()
	orphans := func(r result) []any {
		t.Helper()
		e.want(r, 200, "")
		return r.json(t)["orphans"].([]any)
	}
	got := orphans(e.sandboxProvider("GET", "", e.project, id, nil))
	if len(got) != 1 || got[0].(map[string]any)["agentId"] != agentID || !strings.Contains(got[0].(map[string]any)["lastError"].(string), "does not answer") {
		t.Fatalf("orphans %v", got)
	}
	list := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers", path: "/v1/projects/" + e.project + "/sandbox-providers"}).json(t)
	for _, p := range list["data"].([]any) {
		p := p.(map[string]any)
		if n := len(p["orphans"].([]any)); (p["id"] == id) != (n == 1) {
			t.Fatalf("listed %v", p)
		}
	}

	down.Store(false)
	got = orphans(e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "instabox", "config": map[string]any{"image": "snap-next"}}))
	if len(got) != 1 || got[0].(map[string]any)["lastError"] != nil {
		t.Fatalf("orphans after a change %v", got)
	}
	e.runtime.Tick(e.ctx)
	e.runtime.Wait()
	if got := orphans(e.sandboxProvider("GET", "", e.project, id, nil)); len(got) != 0 {
		t.Fatalf("orphans once the provider answers %v", got)
	}
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/sandbox-providers/{id}", path: "/v1/projects/" + e.project + "/sandbox-providers/" + id}), 204, "")
}

func (e *env) stored(id string) map[string]any {
	e.t.Helper()
	_, sealed, err := sandboxproviders.Providers.Get(e.ctx, e.db, e.project, id, registry.Plain)
	if err != nil {
		e.t.Fatalf("instance %s: %v", id, err)
	}
	config, err := sandboxproviders.Open(secretKey, e.project, id, sealed)
	if err != nil {
		e.t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal([]byte(config), &c); err != nil {
		e.t.Fatal(err)
	}
	return c
}

func TestSandboxProviderInstaboxChange(t *testing.T) {
	e := newEnv(t)
	id := e.createSandboxProvider("", e.project, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_1", "image": "snap-base"}})["id"].(string)
	e.setSandbox(ids.New("agt"), map[string]any{"sandboxId": "sbx-3", "provider": id, "kind": "instabox"})
	r := e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_2", "endpoint": "https://ib2.example.com", "idleSleepSeconds": 900}})
	e.want(r, 200, "")
	noSecret(t, r)
	if c := config(r.json(t)); c["endpoint"] != "https://ib2.example.com" || c["image"] != "snap-base" || c["idleSleepSeconds"] != float64(900) || len(c) != 3 {
		t.Fatalf("config %v", c)
	}
	if c := e.stored(id); c["apiKey"] != "ib_secret_2" || c["endpoint"] != "https://ib2.example.com" {
		t.Fatal("the stored configuration is not the one given")
	}
	r = e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "instabox", "config": map[string]any{"image": "snap-next"}})
	e.want(r, 200, "")
	if c := config(r.json(t)); c["image"] != "snap-next" || c["endpoint"] != "https://ib2.example.com" {
		t.Fatalf("config %v", c)
	}
	var second result
	var asked atomic.Bool
	e.vendors.InstaBox.Fail = func(*http.Request) *sandbox.Answer {
		if !asked.Swap(true) {
			second = e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "instabox", "config": map[string]any{"image": "snap-second"}})
		}
		return nil
	}
	e.want(e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_3"}}), 409, "conflict")
	e.want(second, 200, "")
	if c := e.stored(id); c["image"] != "snap-second" || c["apiKey"] != "ib_secret_2" {
		t.Fatal("a change was stored that was checked without the one before it")
	}
	wantField(t, e, e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "instabox", "config": map[string]any{"image": ""}}), "config.image")
	wantField(t, e, e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "instabox", "config": map[string]any{"endpoint": "http://ib2.example.com"}}), "config.endpoint")
}

func TestSandboxProviderChangeFails(t *testing.T) {
	e := newEnv(t)
	id := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_1", "image": "base"}})["id"].(string)
	e.rtc.toldOf(id, true)
	r := e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_2", "image": "next"}})
	if r.status < 500 {
		t.Fatalf("status %d %s", r.status, r.body)
	}
	noSecret(t, r)
	if c := e.stored(id); c["apiKey"] != "e2b_secret_1" || c["image"] != "base" {
		t.Fatal("a failed change changed the stored configuration")
	}
	e.rtc.toldOf(id, false)
	r = e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "e2b", "config": map[string]any{"image": "next"}})
	e.want(r, 200, "")
	if c := e.stored(id); c["apiKey"] != "e2b_secret_1" || c["image"] != "next" {
		t.Fatal("the change after the failed one")
	}
}

func TestSandboxProviderNames(t *testing.T) {
	e := newEnv(t)
	body := func(name any) map[string]any {
		return map[string]any{"name": name, "kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_1", "image": "base"}}
	}
	nameExists := func(r result) {
		t.Helper()
		e.want(r, 409, "conflict")
		if reason := r.json(t)["error"].(map[string]any)["reason"]; reason != "name_exists" {
			t.Fatalf("reason %v: %s", reason, r.body)
		}
	}
	create := func(b map[string]any) result {
		c := e.sandboxProviders("", e.project)
		c.body = b
		return e.do(c)
	}

	alpha := e.createSandboxProvider("", e.project, body("alpha"))
	if alpha["name"] != "alpha" {
		t.Fatalf("created %v", alpha)
	}
	alphaID := alpha["id"].(string)
	nameExists(create(body("alpha")))
	noName := body(nil)
	delete(noName, "name")
	wantField(t, e, create(noName), "name")
	wantField(t, e, create(body("")), "name")
	wantField(t, e, create(body(strings.Repeat("n", 201))), "name")
	wantField(t, e, create(body(nil)), "name")
	e.createSandboxProvider("", e.project, body("Alpha"))

	other := e.newProject()
	if r := e.createSandboxProvider(e.newCredential(other), other, body("alpha")); r["name"] != "alpha" {
		t.Fatalf("created in another project %v", r)
	}

	beta := e.createSandboxProvider("", e.project, body("beta"))["id"].(string)
	nameExists(e.sandboxProvider("PATCH", "", e.project, beta, map[string]any{"kind": "e2b", "name": "alpha"}))
	wantField(t, e, e.sandboxProvider("PATCH", "", e.project, beta, map[string]any{"kind": "e2b", "name": ""}), "name")
	wantField(t, e, e.sandboxProvider("PATCH", "", e.project, beta, map[string]any{"kind": "e2b", "name": nil}), "name")

	r := e.sandboxProvider("PATCH", "", e.project, beta, map[string]any{"kind": "e2b", "name": "gamma"})
	e.want(r, 200, "")
	if v := r.json(t); v["name"] != "gamma" || config(v)["image"] != "base" {
		t.Fatalf("renamed %s", r.body)
	}
	if n := e.rtc.toldOf(beta, false); n != 0 {
		t.Fatalf("the runtime was told of a rename: %d", n)
	}
	r = e.sandboxProvider("PATCH", "", e.project, beta, map[string]any{"kind": "e2b", "name": "gamma", "config": map[string]any{"image": "next"}})
	e.want(r, 200, "")
	if v := r.json(t); v["name"] != "gamma" || config(v)["image"] != "next" {
		t.Fatalf("updated %s", r.body)
	}
	r = e.sandboxProvider("PATCH", "", e.project, beta, map[string]any{"kind": "e2b", "config": map[string]any{"domain": "e2b.example.com"}})
	e.want(r, 200, "")
	if r.json(t)["name"] != "gamma" {
		t.Fatalf("an update without a name changed it: %s", r.body)
	}

	got := e.sandboxProvider("GET", "", e.project, beta, nil)
	e.want(got, 200, "")
	if got.json(t)["name"] != "gamma" {
		t.Fatalf("get %s", got.body)
	}
	list := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers", path: "/v1/projects/" + e.project + "/sandbox-providers"})
	e.want(list, 200, "")
	if got := names(t, list, "name"); len(got) != 4 || got[0] != "e2b" || got[1] != "gamma" || got[2] != "Alpha" || got[3] != "alpha" {
		t.Fatalf("list %v", got)
	}

	e.want(e.sandboxProvider("DELETE", "", e.project, alphaID, nil), 204, "")
	if r := e.createSandboxProvider("", e.project, body("alpha")); r["id"] == alphaID {
		t.Fatalf("created %v", r)
	}
}

func TestSandboxProviderCheck(t *testing.T) {
	e := newEnv(t)
	e.vendors.E2B.APIKey = "e2b_good"
	count := func() int {
		var n int
		if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM api_things WHERE project_id = $1`, e.project).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	create := func(body map[string]any) result {
		c := e.sandboxProviders("", e.project)
		c.body = named(body)
		return e.do(c)
	}
	r := create(map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_bad", "image": "base"}})
	wantField(t, e, r, "config.apiKey")
	if strings.Contains(string(r.body), "e2b_bad") {
		t.Fatalf("the answer holds the key: %s", r.body)
	}
	if n := count(); n != 0 {
		t.Fatalf("a refused instance was stored: %d", n)
	}
	id := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_good", "image": "base"}})["id"].(string)
	wantField(t, e, e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_bad"}}), "config.apiKey")
	if c := e.stored(id); c["apiKey"] != "e2b_good" {
		t.Fatalf("a refused update was stored: %v", c)
	}

	ib := e.createSandboxProvider("", e.project, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_1", "image": "snap-base"}})["id"].(string)
	e.vendors.InstaBox.Fail = func(*http.Request) *sandbox.Answer {
		return &sandbox.Answer{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "down"}
	}
	unreachable := func(r result) {
		t.Helper()
		e.want(r, 503, "unavailable")
		if e := r.json(t)["error"].(map[string]any); e["reason"] != "provider_unreachable" || e["retryable"] != true {
			t.Fatalf("error %v", e)
		}
	}
	unreachable(create(map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret", "image": "snap-base"}}))
	unreachable(e.sandboxProvider("PATCH", "", e.project, ib, map[string]any{"kind": "instabox", "config": map[string]any{"image": "snap-next"}}))
	if c := e.stored(ib); c["image"] != "snap-base" {
		t.Fatalf("an unchecked update was stored: %v", c)
	}
	e.vendors.InstaBox.Fail = nil
	e.rtc.mu.Lock()
	e.rtc.down = true
	e.rtc.mu.Unlock()
	r = create(map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret", "image": "snap-base"}})
	e.want(r, 503, "unavailable")
	if er := r.json(t)["error"].(map[string]any); er["reason"] == "provider_unreachable" {
		t.Fatalf("a runtime outage blamed the backend: %v", er)
	}
	e.rtc.mu.Lock()
	e.rtc.down = false
	e.rtc.mu.Unlock()

	e.vendors.E2B.APIKey = "e2b_rotated"
	renamed := e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"name": "renamed", "kind": "e2b", "config": map[string]any{}})
	e.want(renamed, 200, "")
	if renamed.json(t)["name"] != "renamed" {
		t.Fatalf("rename %s", renamed.body)
	}

	priv, host := e.sshKeys()
	e.vendors.SSH.SetEnv("PADDOCK_ROOT=" + t.TempDir())
	wantField(t, e, create(map[string]any{"kind": "ssh", "config": map[string]any{"host": "machine.example.com", "user": "paddock", "privateKey": priv, "hostKey": host}}), "config.host")
	stale := e.newHostKey()
	e.newHostKey()
	wantField(t, e, create(map[string]any{"kind": "ssh", "config": map[string]any{"host": "machine.example.com", "user": "paddock", "privateKey": priv, "hostKey": stale}}), "config.hostKey")
}
