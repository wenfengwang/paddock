// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"net/url"
	"slices"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func (e *env) sessionWith(agent string, metadata map[string]any) string {
	e.t.Helper()
	r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agent + "/sessions",
		body: map[string]any{"harness": "claude-code", "metadata": metadata}})
	e.want(r, 200, "")
	return r.json(e.t)["session"].(map[string]any)["id"].(string)
}

func (e *env) listIDs(query url.Values) []string {
	e.t.Helper()
	var out []string
	for {
		r := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sessions", path: "/v1/projects/" + e.project + "/sessions?" + query.Encode()})
		e.want(r, 200, "")
		page := r.json(e.t)
		data := page["data"].([]any)
		next, _ := page["nextCursor"].(string)
		if len(data) == 0 && next != "" {
			e.t.Fatalf("an empty page with more to come for %s", query.Encode())
		}
		for _, s := range data {
			out = append(out, s.(map[string]any)["id"].(string))
		}
		if next == "" {
			slices.Sort(out)
			return out
		}
		query.Set("cursor", next)
	}
}

func TestSessionListPagesInEachOrder(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	var want []string
	for range 3 {
		want = append(want, e.sessionWith(agent, map[string]any{"archived": "false"}))
	}
	slices.Sort(want)
	for _, order := range []string{"createdAt", "lastActivityAt"} {
		q := url.Values{"agent": {agent}, "order": {order}, "limit": {"1"}}
		if got := e.listIDs(q); !slices.Equal(got, want) {
			t.Errorf("order %s: %v, want %v", order, got, want)
		}
	}
}

func TestProjectSessionListDistinguishesClientTokenScopeFromPermission(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	e.session(agent)
	tok := e.token(agent, map[string]any{"author": author, "grants": []string{}})
	agentList := "/v1/agents/" + agent + "/sessions"
	for _, path := range []string{agentList, agentList + "/watch"} {
		if got := e.try("GET", path, nil, tok); got != 200 {
			t.Fatalf("client GET %s = %d", path, got)
		}
	}

	list := func(path, cred string) result {
		return e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sessions", path: path, cred: cred})
	}
	project := "/v1/projects/" + e.project + "/sessions"
	filtered := project + "?agent=" + agent
	for _, path := range []string{project, filtered} {
		e.want(list(path, e.cred), 200, "")
	}
	for _, path := range []string{project, filtered, project + "?agent=" + ids.New("agt"), "/v1/projects/" + ids.New("prj") + "/sessions"} {
		r := list(path, tok)
		e.want(r, 403, "forbidden")
		er := r.json(t)["error"].(map[string]any)
		if er["message"] != "a client token does not reach a project; agents.read on this route requires a deployment credential" || er["reason"] != nil || er["retryable"] != false || len(er["details"].(map[string]any)) != 0 {
			t.Errorf("client GET %s: %s", path, r.body)
		}
	}
	e.want(list(project, "pdk_at_malformed"), 401, "unauthenticated")

	e.plugin.set(allowOnly())
	r := list(project, e.cred)
	e.want(r, 403, "forbidden")
	if er := r.json(t)["error"].(map[string]any); er["message"] != "the credential may not perform agents.read here" {
		t.Fatalf("deployment credential denied agents.read: %s", r.body)
	}
	e.want(list(filtered, e.cred), 404, "not_found")
}

func TestClientTokensDoNotReadTheProjectCatalog(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	session := e.session(agent)
	for name, body := range map[string]map[string]any{
		"agents":  {"author": author, "grants": []string{}, "agents": []string{agent}},
		"session": {"author": author, "grants": []string{"sessions:manage"}, "session": session},
	} {
		tok := e.token("", body)
		for _, c := range []call{
			{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models", cred: tok},
			{method: "GET", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers", cred: tok},
			{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers", cred: tok,
				body: map[string]any{"name": "byok", "protocols": []string{"anthropic"}, "apiKey": goodKey, "models": []string{"m1"}}},
			{method: "DELETE", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/byok", cred: tok},
			{method: "GET", pattern: "/v1/projects/{projectId}/templates", path: "/v1/projects/" + e.project + "/templates", cred: tok},
		} {
			if r := e.do(c); r.status != 403 {
				t.Errorf("%s token: %s %s = %d, want 403", name, c.method, c.path, r.status)
			}
		}
	}
}

func TestSessionsManageDeletesASession(t *testing.T) {
	e := newEnv(t)
	agent, elsewhere := e.createAgent(nil)["id"].(string), e.createAgent(nil)["id"].(string)
	del := func(session, tok string) result {
		return e.do(call{method: "DELETE", pattern: "/v1/sessions/{sessionId}", path: "/v1/sessions/" + session, cred: tok})
	}
	mint := func(grants []string, extra map[string]any) string {
		body := map[string]any{"author": author, "grants": grants}
		for k, v := range extra {
			body[k] = v
		}
		return e.token("", body)
	}
	target := e.session(agent)
	e.want(del(target, mint([]string{"sessions:send"}, map[string]any{"agents": []string{agent}})), 403, "forbidden")
	e.want(del(target, mint([]string{}, map[string]any{"agents": []string{agent}})), 403, "forbidden")
	e.want(del(e.session(elsewhere), mint([]string{"sessions:manage"}, map[string]any{"agents": []string{agent}})), 404, "not_found")
	e.want(del(target, mint([]string{"sessions:manage"}, map[string]any{"agents": []string{agent}})), 204, "")
	if r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}", path: "/v1/sessions/" + target}); r.json(t)["deleted"] != true {
		t.Fatalf("the session after its delete: %v", r.json(t))
	}

	own, neighbour := e.session(agent), e.session(agent)
	narrowed := mint([]string{"sessions:manage"}, map[string]any{"session": own})
	e.want(del(neighbour, narrowed), 403, "forbidden")
	e.want(del(own, narrowed), 204, "")
	e.want(del(e.session(agent), mint([]string{"sessions:manage"}, map[string]any{"agents": []string{agent}})), 204, "")
}

func TestSessionDeleteAsksWhatAManageTokenAsks(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	del := func(session, cred string) result {
		return e.do(call{method: "DELETE", pattern: "/v1/sessions/{sessionId}", path: "/v1/sessions/" + session, cred: cred})
	}
	manage := map[string]any{"author": author, "grants": []string{"sessions:manage"}, "agents": []string{agent}}
	withSessions := func(deny authz.Action) []string {
		e.plugin.set(allowAll)
		out := []string{e.session(agent), e.session(agent)}
		e.plugin.set(func(r authz.Request) (bool, error) { return r.Action != deny, nil })
		return out
	}

	s := withSessions(authz.AgentsWrite)
	e.want(del(s[0], ""), 204, "")
	e.want(del(s[1], e.token("", manage)), 204, "")

	s = withSessions(authz.AgentsSend)
	e.want(del(s[0], ""), 403, "forbidden")
	e.want(e.do(e.mint("", manage)), 403, "forbidden")
}

func TestAgentModelsIsTheProjectCatalog(t *testing.T) {
	e := newEnv(t)
	agent, other := e.createAgent(nil)["id"].(string), e.createAgent(nil)["id"].(string)
	session := e.session(agent)
	models := func(r result) []string {
		var out []string
		for _, m := range r.json(t)["data"].([]any) {
			m := m.(map[string]any)
			if _, ok := m["harness"]; ok {
				t.Fatalf("a model names a harness: %v", m)
			}
			out = append(out, m["name"].(string)+"|"+m["provider"].(string)+"|"+m["scope"].(string))
		}
		return out
	}
	project := models(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models"}))
	path := "/v1/agents/" + agent + "/models"
	if got := models(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/models", path: path})); len(got) == 0 || !slices.Equal(got, project) {
		t.Fatalf("the agent's catalog %v, want the project's %v", got, project)
	}
	walk := func(base, pattern string, first string) []string {
		var out []string
		cursor := first
		for {
			q := base + "?limit=1"
			if cursor != "" {
				q += "&cursor=" + url.QueryEscape(cursor)
			}
			r := e.do(call{method: "GET", pattern: pattern, path: q})
			e.want(r, 200, "")
			out = append(out, models(r)...)
			next, _ := r.json(t)["nextCursor"].(string)
			if next == "" {
				return out
			}
			cursor = next
		}
	}
	all := walk("/v1/projects/"+e.project+"/models", "/v1/projects/{projectId}/models", "")
	if got := walk("/v1/agents/"+agent+"/models", "/v1/agents/{agentId}/models", ""); len(got) < 2 || !slices.Equal(got, all) {
		t.Fatalf("paged agent catalog %v, want %v", got, all)
	}
	first := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models?limit=1"}).json(t)["nextCursor"].(string)
	if got := walk("/v1/agents/"+agent+"/models", "/v1/agents/{agentId}/models", first); !slices.Equal(got, all[1:]) {
		t.Fatalf("a project cursor on the agent route %v, want %v", got, all[1:])
	}
	for name, body := range map[string]map[string]any{
		"agents":  {"author": author, "grants": []string{}, "agents": []string{agent}},
		"session": {"author": author, "grants": []string{}, "session": session},
	} {
		tok := e.token("", body)
		r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/models", path: path, cred: tok})
		e.want(r, 200, "")
		if got := models(r); !slices.Equal(got, project) {
			t.Errorf("%s token: %v, want %v", name, got, project)
		}
		e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/models", path: "/v1/agents/" + other + "/models", cred: tok}), 404, "not_found")
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/models", path: "/v1/agents/" + ids.New("agt") + "/models"}), 404, "not_found")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + other}), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/models", path: "/v1/agents/" + other + "/models"}), 404, "not_found")
}
