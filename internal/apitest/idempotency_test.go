// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIdempotentWrites(t *testing.T) {
	e := newEnv(t)
	key := map[string]string{"Idempotency-Key": "create-1"}
	body := map[string]any{"metadata": map[string]any{"thread": "t1"}}
	first := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body, headers: key})
	e.want(first, 200, "")
	again := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"metadata": map[string]any{"thread": "t1"}}, headers: key})
	if again.status != 200 || !bytes.Equal(again.body, first.body) || again.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("retry %d %s %v", again.status, again.body, again.header)
	}
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"metadata": map[string]any{"thread": "t2"}}, headers: key}), 409, "conflict(idempotency_key_reused)")
	if n := len(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents"}).json(t)["data"].([]any)); n != 1 {
		t.Fatalf("%d agents after a retried create", n)
	}

	refused := map[string]string{"Idempotency-Key": "refused"}
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"template": "@1"}, headers: refused}), 400, "invalid_request")
	if r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"template": "@1"}, headers: refused}); r.status != 400 || r.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a refused write is not replayed: %d %v", r.status, r.header)
	}
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body, headers: map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}}), 400, "invalid_request")

	agentID := first.json(t)["id"].(string)
	path := "/v1/agents/" + agentID
	patch := map[string]string{"Idempotency-Key": "patch-1"}
	p1 := e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"n": 1}}, headers: patch})
	e.want(p1, 200, "")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"n": 2}}}), 200, "")
	p2 := e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: map[string]any{"metadata": map[string]any{"n": 1}}, headers: patch})
	if !bytes.Equal(p1.body, p2.body) || p2.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a replayed patch %s, want %s", p2.body, p1.body)
	}

	del := map[string]string{"Idempotency-Key": "delete-1"}
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: path, headers: del}), 204, "")
	if r := e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: path, headers: del}); r.status != 204 || r.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a retried delete %d %v", r.status, r.header)
	}
	var n int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM api_receipts WHERE scope = $1`, e.project+"/"+agentID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d receipts of the deleted agent, want its delete's: %v", n, err)
	}
	mint := e.mint(agentID, map[string]any{"ttlSeconds": 60, "author": author})
	mint.headers = map[string]string{"Idempotency-Key": "tok"}
	if r := e.do(mint); r.status != 400 || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("a token create %d %v", r.status, r.header)
	}
}

func TestCreateInProgressAndResumed(t *testing.T) {
	e := newEnv(t)
	key := map[string]string{"Idempotency-Key": "slow"}
	body := map[string]any{"metadata": map[string]any{"thread": "t1"}}
	held, release := e.gateway.hold()
	defer release()
	var wg sync.WaitGroup
	var firstResult result
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstResult = e.do(call{method: "POST", path: "/v1/projects/" + e.project + "/agents", body: body, headers: key})
	}()
	<-held
	busy := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body, headers: key})
	e.want(busy, 409, "conflict(request_in_progress)")
	if busy.header.Get("Retry-After") != "1" {
		t.Fatalf("Retry-After %q", busy.header.Get("Retry-After"))
	}
	e.clock.advance(61 * time.Second)
	resumed := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body, headers: key})
	e.want(resumed, 200, "")
	release()
	wg.Wait()
	if firstResult.status != 503 {
		t.Fatalf("the attempt whose lease was taken over: %d %s", firstResult.status, firstResult.body)
	}
	replay := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body, headers: key})
	if !bytes.Equal(replay.body, resumed.body) || replay.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay %s, want %s", replay.body, resumed.body)
	}
	list := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents"}).json(t)["data"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != resumed.json(t)["id"] {
		t.Fatalf("agents %v", list)
	}
}

func TestADeleteIsAnsweredToItsRetry(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCredential()
	project := "/v1/projects/" + e.createProject(admin, "short-lived")
	const one = "/v1/projects/{projectId}/templates/{name}"
	for _, name := range []string{"a", "b"} {
		raw, ctype := upload(t, bundle(t, strings.Replace(reviewer("claude-sonnet-5-5"), "name: reviewer", "name: "+name, 1), map[string]string{"AGENTS.md": "Review."}))
		e.want(e.do(call{method: "POST", pattern: one + "/versions", path: project + "/templates/" + name + "/versions", cred: admin, raw: raw, ctype: ctype}), 200, "")
	}
	for _, del := range []call{
		{method: "DELETE", pattern: one + "/versions/{version}", path: project + "/templates/a/versions/1"},
		{method: "DELETE", pattern: one, path: project + "/templates/b"},
		{method: "DELETE", pattern: "/v1/projects/{projectId}", path: project},
	} {
		del.cred, del.headers = admin, map[string]string{"Idempotency-Key": del.path}
		e.want(e.do(del), 204, "")
		if again := e.do(del); again.status != 204 || again.header.Get("Idempotent-Replayed") != "true" {
			t.Errorf("the retry of %s %d %s %v", del.path, again.status, again.body, again.header)
		}
		del.headers = nil
		e.want(e.do(del), 404, "not_found")
	}
}

func TestAWriteThatWasCutBeforeItsAnswerWasKept(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(map[string]any{"secrets": map[string]any{"TOKEN": map[string]any{"value": "t0"}}})["id"].(string)
	agent := "/v1/agents/" + agentID
	e.loseSandbox(agentID)
	for _, tc := range []struct {
		name string
		call call
	}{
		{"create", call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"metadata": map[string]any{"a": 1}, "config": map[string]any{"model": "claude-opus-5-5"}}}},
		{"update", call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: agent, body: map[string]any{"metadata": map[string]any{"a": 1}, "idleSleepSeconds": 900, "selfEdit": false}}},
		{"config", call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: agent + "/config", body: map[string]any{"model": "claude-opus-5-5"}}},
		{"secret set", call{method: "PUT", pattern: "/v1/agents/{agentId}/secrets/{secret}", path: agent + "/secrets/OTHER", body: map[string]any{"value": "o0"}}},
		{"secret delete", call{method: "DELETE", pattern: "/v1/agents/{agentId}/secrets/{secret}", path: agent + "/secrets/TOKEN"}},
		{"recreate", call{method: "POST", pattern: "/v1/agents/{agentId}/sandbox/recreate", path: agent + "/sandbox/recreate"}},
		{"delete", call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: agent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.call.headers = map[string]string{"Idempotency-Key": tc.name}
			first := e.do(tc.call)
			if first.status >= 300 {
				t.Fatalf("%d %s", first.status, first.body)
			}
			events, agents := e.count(`SELECT count(*) FROM gw_events`), e.count(`SELECT count(*) FROM api_agent_registry`)
			e.exec(`UPDATE api_receipts SET status = NULL, body = NULL WHERE idem_key = $1`, tc.name)
			again := e.do(tc.call)
			if again.status != first.status || !bytes.Equal(again.body, first.body) || again.header.Get("Idempotent-Replayed") != "" {
				t.Fatalf("the retry %d %s %v, want %d %s", again.status, again.body, again.header, first.status, first.body)
			}
			if e.count(`SELECT count(*) FROM gw_events`) > events || e.count(`SELECT count(*) FROM api_agent_registry`) > agents {
				t.Fatal("the retry did it a second time")
			}
			if kept := e.do(tc.call); kept.status != first.status || !bytes.Equal(kept.body, first.body) || kept.header.Get("Idempotent-Replayed") != "true" {
				t.Fatalf("after the retry %d %s %v", kept.status, kept.body, kept.header)
			}
		})
	}
}
