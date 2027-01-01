// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

type plugin struct {
	mu            sync.Mutex
	def           authz.Plugin
	creds         map[string]authz.Identity
	scoped        map[string]string
	authenticate  func(string) (authz.Identity, error)
	allow         func(authz.Request) (bool, error)
	projects      func(authz.Identity) (authz.Projects, error)
	authenticated []string
	seen          []authz.Request
	uses          []authz.Request
	refuseUse     string
	useErr        error
	listed        int
}

func newPlugin() *plugin {
	def, err := authz.DefaultPlugin(strings.Repeat("s", authz.MinSecretLen))
	if err != nil {
		panic(err)
	}
	return &plugin{def: def, creds: map[string]authz.Identity{}, scoped: map[string]string{}}
}

func (a *plugin) add(cred string, id authz.Identity, project string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.creds[cred] = id
	if project != "" {
		a.scoped[id.ID] = project
	}
}

func (a *plugin) revoke(cred string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.creds, cred)
}

func (a *plugin) scope(identity, project string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scoped[identity] = project
}

func (a *plugin) Authenticate(_ context.Context, cred string) (authz.Identity, error) {
	a.mu.Lock()
	a.authenticated = append(a.authenticated, cred)
	f := a.authenticate
	id, ok := a.creds[cred]
	a.mu.Unlock()
	switch {
	case f != nil:
		return f(cred)
	case !ok:
		return authz.Identity{}, authz.ErrUnauthenticated
	}
	return id, nil
}

func (a *plugin) Allow(ctx context.Context, r authz.Request) (bool, string, error) {
	if r.Action == authz.ModelsUse || r.Action == authz.SandboxesRun {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.uses = append(a.uses, r)
		if a.useErr != nil {
			return false, "", a.useErr
		}
		if a.refuseUse != "" {
			return false, a.refuseUse, nil
		}
		return true, "", nil
	}
	a.mu.Lock()
	a.seen = append(a.seen, r)
	f := a.allow
	project, scoped := a.scoped[r.Identity.ID]
	a.mu.Unlock()
	switch {
	case f != nil:
		ok, err := f(r)
		return ok, "", err
	case scoped:
		ok, _, err := a.def.Allow(ctx, r)
		return ok && r.Project == project && r.Action != authz.ProjectsCreate && r.Action != authz.ProjectsDelete, "", err
	}
	return a.def.Allow(ctx, r)
}

func (a *plugin) setRefuseUse(reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuseUse = reason
}

func (a *plugin) failUse(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.useErr = err
}

func (a *plugin) takeUses() []authz.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.uses
	a.uses = nil
	return out
}

func (a *plugin) Projects(ctx context.Context, id authz.Identity) (authz.Projects, error) {
	a.mu.Lock()
	a.listed++
	f := a.projects
	project, scoped := a.scoped[id.ID]
	a.mu.Unlock()
	switch {
	case f != nil:
		return f(id)
	case scoped:
		return authz.Projects{IDs: []string{project}}, nil
	}
	return a.def.Projects(ctx, id)
}

func (a *plugin) set(allow func(authz.Request) (bool, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.allow, a.seen, a.listed = allow, nil, 0
}

func (a *plugin) setProjects(projects func(authz.Identity) (authz.Projects, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.projects = projects
}

func (a *plugin) setAuthenticate(f func(string) (authz.Identity, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.authenticate = f
}

func (a *plugin) take() ([]authz.Request, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	seen, listed := a.seen, a.listed
	a.seen, a.listed = nil, 0
	return seen, listed
}

func (a *plugin) takeAuthenticated() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.authenticated
	a.authenticated = nil
	return out
}

func allowAll(authz.Request) (bool, error) { return true, nil }

func allowOnly(actions ...authz.Action) func(authz.Request) (bool, error) {
	return func(r authz.Request) (bool, error) { return slices.Contains(actions, r.Action), nil }
}

func (e *env) identityOf(cred string) authz.Identity {
	e.t.Helper()
	e.plugin.mu.Lock()
	defer e.plugin.mu.Unlock()
	id, ok := e.plugin.creds[cred]
	if !ok {
		e.t.Fatal("no identity for the credential")
	}
	return id
}

func (e *env) try(method, path string, body any, cred string) int {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+path, r)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+cred)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0
		}
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

type ask struct {
	action  authz.Action
	project string
	agent   string
}

type route struct {
	method, pattern, path string
	body                  any
	asks                  []ask
}

func (e *env) session(agent string) string {
	e.t.Helper()
	r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agent + "/sessions", body: map[string]any{"harness": "claude-code"}})
	e.want(r, 200, "")
	return r.json(e.t)["session"].(map[string]any)["id"].(string)
}

func TestEveryRouteAsksItsAction(t *testing.T) {
	e := newEnv(t)
	e.plugin.set(allowAll)
	e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	agent := e.createAgent(nil)["id"].(string)
	session := e.session(agent)
	doomed := e.newProject()
	identity := e.identityOf(e.cred)

	p, a, s := "/v1/projects/"+e.project, "/v1/agents/"+agent, "/v1/sessions/"+session
	in := func(actions ...authz.Action) []ask {
		var out []ask
		for _, x := range actions {
			out = append(out, ask{x, e.project, ""})
		}
		return out
	}
	on := func(actions ...authz.Action) []ask {
		var out []ask
		for _, x := range actions {
			out = append(out, ask{x, e.project, agent})
		}
		return out
	}
	routes := []route{
		{"GET", "/v1/projects/{projectId}/agents", p + "/agents", nil, in(authz.AgentsRead)},
		{"POST", "/v1/projects/{projectId}/agents", p + "/agents", map[string]any{}, in(authz.AgentsWrite)},
		{"POST", "/v1/projects/{projectId}/templates/{name}/versions", p + "/templates/reviewer/versions", map[string]any{}, in(authz.TemplatesWrite)},
		{"GET", "/v1/projects/{projectId}/templates", p + "/templates", nil, in(authz.TemplatesRead)},
		{"GET", "/v1/projects/{projectId}/templates/{name}", p + "/templates/reviewer", nil, in(authz.TemplatesRead)},
		{"GET", "/v1/projects/{projectId}/templates/{name}/versions", p + "/templates/reviewer/versions", nil, in(authz.TemplatesRead)},
		{"GET", "/v1/projects/{projectId}/templates/{name}/versions/{version}", p + "/templates/reviewer/versions/1", nil, in(authz.TemplatesRead)},
		{"GET", "/v1/projects/{projectId}/templates/{name}/versions/{version}/definition", p + "/templates/reviewer/versions/1/definition", nil, in(authz.TemplatesRead)},
		{"GET", "/v1/projects/{projectId}/templates/{name}/versions/{version}/definition/{path}", p + "/templates/reviewer/versions/1/definition/paddock.yaml", nil, in(authz.TemplatesRead)},
		{"GET", "/v1/projects/{projectId}/models", p + "/models", nil, in(authz.ProvidersRead)},
		{"GET", "/v1/projects/{projectId}/usage", p + "/usage", nil, in(authz.UsageRead)},
		{"GET", "/v1/agents/{agentId}/usage", a + "/usage", nil, on(authz.UsageRead)},
		{"GET", "/v1/agents/{agentId}/models", a + "/models", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/usage", s + "/usage", nil, on(authz.UsageRead)},
		{"GET", "/v1/projects/{projectId}/model-providers", p + "/model-providers", nil, in(authz.ProvidersRead)},
		{"POST", "/v1/projects/{projectId}/model-providers", p + "/model-providers", map[string]any{}, in(authz.ProvidersWrite)},
		{"GET", "/v1/projects/{projectId}/model-providers/{name}", p + "/model-providers/byok", nil, in(authz.ProvidersRead)},
		{"PATCH", "/v1/projects/{projectId}/model-providers/{name}", p + "/model-providers/byok", map[string]any{}, in(authz.ProvidersWrite)},
		{"POST", "/v1/projects/{projectId}/model-providers/{name}/test", p + "/model-providers/byok/test", map[string]any{}, in(authz.ProvidersWrite)},
		{"DELETE", "/v1/projects/{projectId}/model-providers/{name}", p + "/model-providers/byok", nil, in(authz.ProvidersWrite)},
		{"GET", "/v1/projects/{projectId}/sandbox-providers", p + "/sandbox-providers", nil, in(authz.SandboxesRead)},
		{"POST", "/v1/projects/{projectId}/sandbox-providers", p + "/sandbox-providers", map[string]any{}, in(authz.SandboxesWrite)},
		{"GET", "/v1/projects/{projectId}/sandbox-providers/{id}", p + "/sandbox-providers/" + ids.New("sbp"), nil, in(authz.SandboxesRead)},
		{"PATCH", "/v1/projects/{projectId}/sandbox-providers/{id}", p + "/sandbox-providers/" + ids.New("sbp"), map[string]any{}, in(authz.SandboxesWrite)},
		{"DELETE", "/v1/projects/{projectId}/sandbox-providers/{id}", p + "/sandbox-providers/" + ids.New("sbp"), nil, in(authz.SandboxesWrite)},

		{"GET", "/v1/agents/{agentId}", a, nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/watch", a + "/watch", nil, on(authz.AgentsRead)},
		{"PATCH", "/v1/agents/{agentId}", a, map[string]any{"metadata": map[string]any{"k": "v"}}, on(authz.AgentsWrite)},
		{"GET", "/v1/agents/{agentId}/config", a + "/config", nil, on(authz.AgentsRead)},
		{"PATCH", "/v1/agents/{agentId}/config", a + "/config", map[string]any{}, on(authz.AgentsWrite)},
		{"GET", "/v1/agents/{agentId}/secrets", a + "/secrets", nil, on(authz.AgentsRead)},
		{"PUT", "/v1/agents/{agentId}/secrets/{secret}", a + "/secrets/WEBHOOK_SECRET", map[string]any{"value": "v"}, on(authz.AgentsWrite)},
		{"DELETE", "/v1/agents/{agentId}/secrets/{secret}", a + "/secrets/WEBHOOK_SECRET", nil, on(authz.AgentsWrite)},
		{"POST", "/v1/projects/{projectId}/tokens", "/v1/projects/" + e.project + "/tokens", map[string]any{"ttlSeconds": 600, "author": author, "agents": []string{agent},
			"grants": []string{"sessions:send", "files:read", "files:write", "terminal"}},
			on(authz.AgentsRead, authz.AgentsSend, authz.AgentsFilesRead, authz.AgentsFilesWrite, authz.AgentsSandbox)},
		{"GET", "/v1/agents/{agentId}/files", a + "/files", nil, on(authz.AgentsFilesRead)},
		{"GET", "/v1/agents/{agentId}/files/{path}", a + "/files/a.txt", nil, on(authz.AgentsFilesRead)},
		{"PUT", "/v1/agents/{agentId}/files/{path}", a + "/files/a.txt", map[string]any{}, on(authz.AgentsFilesWrite)},
		{"DELETE", "/v1/agents/{agentId}/files/{path}", a + "/files/a.txt", nil, on(authz.AgentsFilesWrite)},
		{"GET", "/v1/agents/{agentId}/file-watch", a + "/file-watch", nil, on(authz.AgentsFilesRead)},
		{"POST", "/v1/agents/{agentId}/exec", a + "/exec", map[string]any{"command": []string{"true"}}, on(authz.AgentsSandbox)},
		{"PUT", "/v1/agents/{agentId}/terminals/{terminalId}", a + "/terminals/main", map[string]any{}, on(authz.AgentsSandbox)},
		{"GET", "/v1/agents/{agentId}/terminals/{terminalId}", a + "/terminals/main", nil, on(authz.AgentsSandbox)},
		{"GET", "/v1/agents/{agentId}/terminals", a + "/terminals", nil, on(authz.AgentsSandbox)},
		{"GET", "/v1/agents/{agentId}/terminals/{terminalId}/attach", a + "/terminals/main/attach", nil, on(authz.AgentsSandbox)},
		{"DELETE", "/v1/agents/{agentId}/terminals/{terminalId}", a + "/terminals/main", nil, on(authz.AgentsSandbox)},
		{"POST", "/v1/agents/{agentId}/sandbox/recreate", a + "/sandbox/recreate", map[string]any{}, on(authz.AgentsWrite)},
		{"POST", "/v1/agents/{agentId}/fork", a + "/fork", map[string]any{"sandboxProvider": "sbp_none"}, append(on(authz.AgentsWrite), in(authz.AgentsWrite)...)},

		{"POST", "/v1/agents/{agentId}/sessions", a + "/sessions", map[string]any{"harness": "claude-code"}, on(authz.AgentsSend)},
		{"GET", "/v1/projects/{projectId}/sessions", "/v1/projects/" + e.project + "/sessions?agent=" + agent, nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/sessions", a + "/sessions", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/sessions/watch", a + "/sessions/watch", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}", s, nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/view", s + "/view", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/history", s + "/history", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/turns/{turnId}", s + "/turns/trn_1", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/threads", s + "/threads", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/tasks", s + "/tasks", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/threads/{threadId}", s + "/threads/main", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/tasks/{taskId}", s + "/tasks/task_1", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/messages/{messageId}/attachments/{name}", s + "/messages/" + ids.New("msg") + "/attachments/a.png", nil, on(authz.AgentsRead)},
		{"PUT", "/v1/sessions/{sessionId}/messages/{messageId}/attachments/{name}", s + "/messages/" + ids.New("msg") + "/attachments/a.png", map[string]any{}, on(authz.AgentsSend)},
		{"PUT", "/v1/agents/{agentId}/messages/{messageId}/attachments/{name}", a + "/messages/" + ids.New("msg") + "/attachments/a.png", map[string]any{}, on(authz.AgentsSend)},
		{"GET", "/v1/sessions/{sessionId}/watch", s + "/watch", nil, on(authz.AgentsRead)},
		{"PATCH", "/v1/sessions/{sessionId}", s, map[string]any{"metadata": map[string]any{"k": "v"}}, on(authz.AgentsSend)},
		{"PATCH", "/v1/sessions/{sessionId}/config", s + "/config", map[string]any{}, on(authz.AgentsSend)},
		{"POST", "/v1/sessions/{sessionId}/messages", s + "/messages", map[string]any{"message": map[string]any{"text": "hi"}}, on(authz.AgentsSend)},
		{"GET", "/v1/sessions/{sessionId}/config", s + "/config", nil, on(authz.AgentsRead)},
		{"POST", "/v1/sessions/{sessionId}/stop", s + "/stop", map[string]any{}, on(authz.AgentsSend)},
		{"POST", "/v1/sessions/{sessionId}/compact", s + "/compact", map[string]any{}, on(authz.AgentsSend)},
		{"POST", "/v1/sessions/{sessionId}/questions/{questionId}/answer", s + "/questions/" + ids.New("qst") + "/answer", map[string]any{}, on(authz.AgentsSend)},
		{"GET", "/v1/agents/{agentId}/events", a + "/events", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/stream", a + "/stream", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/events", s + "/events", nil, on(authz.AgentsRead)},
		{"GET", "/v1/sessions/{sessionId}/stream", s + "/stream", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/harnesses", a + "/harnesses", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/commits", a + "/commits", nil, on(authz.AgentsRead)},
		{"POST", "/v1/agents/{agentId}/commits", a + "/commits", map[string]any{}, on(authz.AgentsWrite)},
		{"GET", "/v1/agents/{agentId}/commits/{commit}", a + "/commits/0123456", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/definition", a + "/definition", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/definition/{path}", a + "/definition/paddock.yaml", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/inbox", a + "/inbox", nil, on(authz.AgentsRead)},
		{"GET", "/v1/agents/{agentId}/inbox/{name}/events", a + "/inbox/github/events", nil, on(authz.AgentsRead)},
		{"POST", "/v1/agents/{agentId}/inbox/{name}/rerun", a + "/inbox/github/rerun", nil, on(authz.AgentsWrite)},
		{"DELETE", "/v1/sessions/{sessionId}", s, nil, on(authz.AgentsSend)},
		{"DELETE", "/v1/agents/{agentId}", a, nil, on(authz.AgentsDelete)},

		{"GET", "/v1/projects", "/v1/projects", nil, nil},
		{"GET", "/v1/projects/{projectId}", p, nil, nil},
		{"PATCH", "/v1/projects/{projectId}", p, map[string]any{"name": "renamed"}, in(authz.ProjectsUpdate)},
		{"DELETE", "/v1/projects/{projectId}", "/v1/projects/" + doomed, nil, []ask{{authz.ProjectsDelete, doomed, ""}}},
		{"DELETE", "/v1/projects/{projectId}/templates/{name}/versions/{version}", p + "/templates/none/versions/1", nil, in(authz.TemplatesWrite)},
		{"DELETE", "/v1/projects/{projectId}/templates/{name}", p + "/templates/none", nil, in(authz.TemplatesWrite)},
	}

	covered := map[string]bool{"POST /v1/projects": true}
	for _, rt := range routes {
		covered[rt.method+" "+rt.pattern] = true
	}
	for path, ops := range e.contract.doc["paths"].(map[string]any) {
		for method := range ops.(map[string]any) {
			if op := strings.ToUpper(method) + " " + path; !covered[op] {
				t.Errorf("%s has no action in this test", op)
			}
		}
	}

	e.plugin.take()
	e.plugin.takeAuthenticated()
	for _, rt := range routes {
		status := e.try(rt.method, rt.path, rt.body, e.cred)
		seen, listed := e.plugin.take()
		if creds := e.plugin.takeAuthenticated(); len(creds) == 0 || creds[0] != e.cred {
			t.Errorf("%s %s authenticated %d credentials", rt.method, rt.path, len(creds))
		}
		var got []ask
		for _, r := range seen {
			if r.Identity != identity || r.Author != "" {
				t.Errorf("%s %s: the plugin saw %+v", rt.method, rt.path, r)
			}
			got = append(got, ask{r.Action, r.Project, r.Agent})
		}
		if !slices.Equal(got, rt.asks) {
			t.Errorf("%s %s (%d) asked %+v, want %+v", rt.method, rt.path, status, got, rt.asks)
		}
		if wantListed := rt.pattern == "/v1/projects" || rt.method+" "+rt.pattern == "GET /v1/projects/{projectId}"; (listed == 1) != wantListed {
			t.Errorf("%s %s called Projects %d times", rt.method, rt.path, listed)
		}
	}

	agent = e.createAgent(nil)["id"].(string)
	e.session(agent)
	tok := e.token(agent, map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"sessions:send"}})
	e.plugin.take()
	e.plugin.takeAuthenticated()
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/agents/" + agent},
		{"GET", "/v1/agents/" + agent + "/sessions"},
	} {
		if status := e.try(c.method, c.path, nil, tok); status != 200 {
			t.Errorf("a client token: %s %s = %d", c.method, c.path, status)
		}
	}
	for _, path := range []string{"/sessions?agent=" + agent, "/models", "/usage"} {
		if status := e.try("GET", "/v1/projects/"+e.project+path, nil, tok); status != 403 {
			t.Errorf("a client token: GET project %s = %d, want 403", path, status)
		}
	}
	if seen, _ := e.plugin.take(); len(seen) != 0 {
		t.Errorf("a client token asked %+v", seen)
	}
	if creds := e.plugin.takeAuthenticated(); len(creds) != 0 {
		t.Errorf("a client token reached Authenticate %d times", len(creds))
	}

	e.plugin.set(func(r authz.Request) (bool, error) { return r.Action != authz.AgentsSandbox, nil })
	body := map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"sessions:send", "terminal"}}
	e.want(e.do(e.mint(agent, body)), 403, "forbidden")
	body["grants"] = []string{"sessions:send"}
	e.want(e.do(e.mint(agent, body)), 200, "")
}

func TestDenials(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	session := e.session(agent)
	a, s := "/v1/agents/"+agent, "/v1/sessions/"+session

	e.plugin.set(allowOnly())
	for _, project := range []string{e.project, ids.New("prj")} {
		e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates", path: "/v1/projects/" + project + "/templates"}), 403, "forbidden")
		e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + project + "/agents", body: map[string]any{}}), 403, "forbidden")
		e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + project}), 403, "forbidden")
		e.want(e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}", path: "/v1/projects/" + project, body: map[string]any{"name": "x"}}), 403, "forbidden")
	}
	e.want(e.do(call{method: "POST", pattern: "/v1/projects", path: "/v1/projects", body: map[string]any{"name": "x"}}), 403, "forbidden")

	underAgent := []struct {
		call
		action authz.Action
	}{
		{call{method: "GET", pattern: "/v1/agents/{agentId}", path: a}, authz.AgentsRead},
		{call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: a, body: map[string]any{"metadata": map[string]any{"k": "v"}}}, authz.AgentsWrite},
		{call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: a}, authz.AgentsDelete},
		{call{method: "GET", pattern: "/v1/agents/{agentId}/files", path: a + "/files"}, authz.AgentsFilesRead},
		{e.mint(agent, map[string]any{"ttlSeconds": 600, "author": author}), authz.AgentsRead},
		{call{method: "GET", pattern: "/v1/projects/{projectId}/sessions", path: "/v1/projects/" + e.project + "/sessions?agent=" + agent}, authz.AgentsRead},
		{call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: a + "/sessions", body: map[string]any{"harness": "claude-code"}}, authz.AgentsSend},
		{call{method: "GET", pattern: "/v1/sessions/{sessionId}", path: s}, authz.AgentsRead},
		{call{method: "PATCH", pattern: "/v1/sessions/{sessionId}", path: s, body: map[string]any{"metadata": map[string]any{"k": "v"}}}, authz.AgentsSend},
		{call{method: "DELETE", pattern: "/v1/sessions/{sessionId}", path: s}, authz.AgentsSend},
		{call{method: "POST", pattern: "/v1/sessions/{sessionId}/messages", path: s + "/messages", body: map[string]any{"message": map[string]any{"text": "hi"}}}, authz.AgentsSend},
	}
	for _, c := range underAgent {
		e.plugin.set(allowOnly())
		e.want(e.do(c.call), 404, "not_found")
		if c.action == authz.AgentsRead {
			continue
		}
		e.plugin.set(allowOnly(authz.AgentsRead))
		e.want(e.do(c.call), 403, "forbidden")
	}

	e.plugin.set(func(authz.Request) (bool, error) { return false, errors.New("the policy store is down") })
	unavailable := func(c call) {
		t.Helper()
		r := e.do(c)
		e.want(r, 503, "unavailable")
		if e, _ := r.json(t)["error"].(map[string]any); e["reason"] != "authorization" {
			t.Errorf("%s %s: error %v", c.method, c.path, e)
		}
	}
	agents, projects, sessions := e.count(`SELECT count(*) FROM api_agent_registry`), e.count(`SELECT count(*) FROM api_projects`), e.count(`SELECT count(*) FROM gw_sessions`)
	unavailable(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{}})
	unavailable(call{method: "POST", pattern: "/v1/projects", path: "/v1/projects", body: map[string]any{"name": "x"}})
	unavailable(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: a, body: map[string]any{"metadata": map[string]any{"k": "v"}}})
	unavailable(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: a + "/sessions", body: map[string]any{"harness": "claude-code"}})
	unavailable(call{method: "GET", pattern: "/v1/sessions/{sessionId}", path: s})
	if agents != e.count(`SELECT count(*) FROM api_agent_registry`) || projects != e.count(`SELECT count(*) FROM api_projects`) ||
		sessions != e.count(`SELECT count(*) FROM gw_sessions`) {
		t.Fatal("a request the plugin failed wrote")
	}
	e.plugin.set(nil)
	if md := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: a}).json(t)["metadata"]; md != nil && len(md.(map[string]any)) != 0 {
		t.Fatalf("the agent's metadata changed: %v", md)
	}
	e.plugin.setProjects(func(authz.Identity) (authz.Projects, error) { return authz.Projects{}, errors.New("down") })
	unavailable(call{method: "GET", pattern: "/v1/projects", path: "/v1/projects"})
}
