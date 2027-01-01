// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func (e *env) adminCredential() string {
	e.t.Helper()
	cred := "test-admin-" + ids.New("crd")
	e.plugin.add(cred, authz.Identity{ID: ids.New("idn"), Name: "ops"}, "")
	return cred
}

func names(t *testing.T, r result, field string) []string {
	t.Helper()
	var out []string
	for _, d := range r.json(t)["data"].([]any) {
		out = append(out, d.(map[string]any)[field].(string))
	}
	return out
}

func (e *env) createProject(cred, name string) string {
	e.t.Helper()
	r := e.do(call{method: "POST", pattern: "/v1/projects", path: "/v1/projects", cred: cred, body: map[string]any{"name": name}})
	e.want(r, 200, "")
	return r.json(e.t)["id"].(string)
}

func TestAnIdentityCarriesNoProject(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCredential()
	first, second := e.createProject(admin, "first"), e.createProject(admin, "second")
	for _, project := range []string{first, second} {
		r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + project + "/agents", cred: admin, body: map[string]any{}})
		e.want(r, 200, "")
		agent := r.json(t)
		if agent["projectId"] != nil && agent["projectId"] != project {
			t.Fatalf("an agent of %s: %v", project, agent)
		}
		e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agent["id"].(string), cred: admin}), 200, "")
	}
	got := names(t, e.do(call{method: "GET", pattern: "/v1/projects", path: "/v1/projects", cred: admin}), "id")
	slices.Sort(got)
	want := []string{first, second, e.project}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("an identity the plugin lets reach every project lists %v", got)
	}

	project := e.createProject(admin, "doomed")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + project, cred: admin}), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects", path: "/v1/projects", cred: admin}), 200, "")
	e.plugin.revoke(admin)
	r := e.do(call{method: "GET", pattern: "/v1/projects", path: "/v1/projects", cred: admin})
	e.want(r, 401, "unauthenticated")
	if er := r.json(t)["error"].(map[string]any); er["reason"] != nil || er["retryable"] != false {
		t.Fatalf("a revoked credential: %s", r.body)
	}
}

func TestProjectGetRenameReceipts(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCredential()
	e.plugin.take()
	create := call{method: "POST", pattern: "/v1/projects", path: "/v1/projects", cred: admin, body: map[string]any{"name": "acme"},
		headers: map[string]string{"Idempotency-Key": "p1"}}
	r := e.do(create)
	e.want(r, 200, "")
	id := r.json(t)["id"].(string)
	if seen, _ := e.plugin.take(); len(seen) != 1 || seen[0].Action != authz.ProjectsCreate || seen[0].Project != id {
		t.Fatalf("the create asked %+v", seen)
	}
	again := e.do(create)
	e.want(again, 200, "")
	if again.json(t)["id"] != id || again.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a replayed create: %s %v", again.body, again.header)
	}
	if seen, _ := e.plugin.take(); len(seen) != 1 || seen[0].Action != authz.ProjectsCreate || seen[0].Project != id {
		t.Fatalf("the replayed create asked %+v", seen)
	}
	e.plugin.set(allowOnly())
	e.want(e.do(create), 403, "forbidden")
	e.plugin.set(nil)
	e.want(e.do(call{method: "POST", pattern: "/v1/projects", path: "/v1/projects", cred: admin, body: map[string]any{"name": "other"},
		headers: map[string]string{"Idempotency-Key": "p1"}}), 409, "conflict(idempotency_key_reused)")

	get := call{method: "GET", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + id, cred: admin}
	if p := e.do(get).json(t); p["name"] != "acme" || p["createdAt"] != p["updatedAt"] {
		t.Fatalf("get %v", p)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + ids.New("prj"), cred: admin}), 404, "not_found")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + id}), 403, "forbidden")

	e.clock.advance(time.Minute)
	rename := call{method: "PATCH", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + id, cred: admin, body: map[string]any{"name": "acme-2"},
		headers: map[string]string{"Idempotency-Key": "r1"}}
	r = e.do(rename)
	e.want(r, 200, "")
	if p := r.json(t); p["name"] != "acme-2" || p["updatedAt"] == p["createdAt"] {
		t.Fatalf("renamed %v", p)
	}
	if again := e.do(rename); again.header.Get("Idempotent-Replayed") != "true" || string(again.body) != string(r.body) {
		t.Fatalf("a replayed rename: %s", again.body)
	}
	for _, name := range []string{"", strings.Repeat("n", 201)} {
		r := e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + id, cred: admin, body: map[string]any{"name": name}})
		e.want(r, 400, "invalid_request")
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + ids.New("prj"), cred: admin, body: map[string]any{"name": "x"}}), 404, "not_found")
	e.plugin.set(allowOnly(authz.ProjectsCreate))
	e.want(e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + id, cred: admin, body: map[string]any{"name": "x"}}), 403, "forbidden")
	e.plugin.set(nil)
}

func TestProjectDeleteOnlyWhenEmpty(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCredential()
	project := e.createProject(admin, "full")
	e.plugin.scope(e.identityOf(e.cred).ID, project)
	del := call{method: "DELETE", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + project, cred: admin}
	notEmpty := func(want string) {
		t.Helper()
		r := e.do(del)
		e.want(r, 409, "conflict")
		er := r.json(t)["error"].(map[string]any)
		contents := er["details"].(map[string]any)["contents"].([]any)
		if er["reason"] != "project_not_empty" || len(contents) != 1 || contents[0] != want || er["retryable"] != false {
			t.Fatalf("delete with %s: %s", want, r.body)
		}
	}
	under := "/v1/projects/" + project

	r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: under + "/agents", body: map[string]any{}})
	e.want(r, 200, "")
	notEmpty("agents")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + r.json(t)["id"].(string)}), 204, "")

	raw, ctype := upload(t, bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."}))
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/templates/{name}/versions", path: under + "/templates/reviewer/versions", raw: raw, ctype: ctype}), 200, "")
	notEmpty("templates")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}", path: under + "/templates/reviewer"}), 204, "")

	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: under + "/model-providers",
		body: map[string]any{"name": "byok", "protocols": []string{"anthropic"}, "baseUrl": e.provider.srv.URL, "apiKey": goodKey, "models": []string{"m1"}}}), 200, "")
	notEmpty("modelProviders")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: under + "/model-providers/byok"}), 204, "")

	sbp := e.createSandboxProvider(e.cred, project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_k", "image": "paddock"}})["id"].(string)
	notEmpty("sandboxProviders")
	e.want(e.sandboxProvider("DELETE", e.cred, project, sbp, nil), 204, "")

	e.want(e.do(del), 204, "")
	for _, c := range []call{
		{method: "GET", pattern: "/v1/projects/{projectId}", path: under, cred: admin},
		{method: "PATCH", pattern: "/v1/projects/{projectId}", path: under, cred: admin, body: map[string]any{"name": "x"}},
		del,
		{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: under + "/agents", cred: admin},
		{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: under + "/agents", cred: admin, body: map[string]any{}},
		{method: "GET", pattern: "/v1/projects/{projectId}/templates", path: under + "/templates", cred: admin},
		{method: "GET", pattern: "/v1/projects/{projectId}/model-providers", path: under + "/model-providers", cred: admin},
		{method: "GET", pattern: "/v1/projects/{projectId}/sandbox-providers", path: under + "/sandbox-providers", cred: admin},
		{method: "GET", pattern: "/v1/projects/{projectId}/models", path: under + "/models", cred: admin},
	} {
		e.want(e.do(c), 404, "not_found")
	}
}

func TestProjectDeleteRacesCreate(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCredential()
	for i := 0; i < 8; i++ {
		project := e.createProject(admin, "race")
		var wg sync.WaitGroup
		var created, deleted result
		wg.Add(2)
		go func() {
			defer wg.Done()
			created = e.do(call{method: "POST", path: "/v1/projects/" + project + "/agents", cred: admin, body: map[string]any{}})
		}()
		go func() {
			defer wg.Done()
			deleted = e.do(call{method: "DELETE", path: "/v1/projects/" + project, cred: admin})
		}()
		wg.Wait()
		switch {
		case created.status == 200 && deleted.status == 409:
		case created.status == 404 && deleted.status == 204:
		default:
			t.Fatalf("create %d %s, delete %d %s", created.status, created.body, deleted.status, deleted.body)
		}
	}
}

func TestPluginAnswersOnProjects(t *testing.T) {
	e := newEnv(t)
	admin := e.adminCredential()
	agent := e.createAgent(nil)["id"].(string)
	e.plugin.set(func(authz.Request) (bool, error) { return false, nil })
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates", path: "/v1/projects/" + e.project + "/templates", cred: admin}), 403, "forbidden")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agent, cred: admin}), 404, "not_found")
	e.plugin.set(func(authz.Request) (bool, error) { return false, errors.New("down") })
	r := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates", path: "/v1/projects/" + e.project + "/templates", cred: admin})
	e.want(r, 503, "unavailable")
	if er := r.json(t)["error"].(map[string]any); er["reason"] != "authorization" || er["retryable"] != true {
		t.Fatalf("a plugin error: %s", r.body)
	}
	e.plugin.set(nil)
	e.plugin.setProjects(func(authz.Identity) (authz.Projects, error) { return authz.Projects{}, errors.New("down") })
	e.want(e.do(call{method: "GET", pattern: "/v1/projects", path: "/v1/projects", cred: admin}), 503, "unavailable")
	e.plugin.setProjects(func(authz.Identity) (authz.Projects, error) {
		return authz.Projects{IDs: []string{ids.New("prj")}}, nil
	})
	if got := names(t, e.do(call{method: "GET", pattern: "/v1/projects", path: "/v1/projects", cred: admin}), "id"); len(got) != 0 {
		t.Fatalf("an id with no project is listed: %v", got)
	}
	e.plugin.setProjects(nil)
}
