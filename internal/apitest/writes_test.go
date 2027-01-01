// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func withSecrets(model string, names ...string) string {
	decl := "secrets:\n"
	for _, n := range names {
		decl += "  - name: " + n + "\n"
	}
	return strings.Replace(reviewer(model), "secrets: []\n", decl, 1)
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) loseSandbox(agentID string) {
	e.t.Helper()
	e.want(e.do(call{method: "PUT", pattern: "/v1/agents/{agentId}/files/{path}", path: "/v1/agents/" + agentID + "/files/a.txt", raw: []byte("a"), ctype: "text/plain"}), 200, "")
	e.setSandbox(agentID, map[string]any{"lost": true, "state": "lost", "awake": false, "ready": false, "runs": false})
}

// setSandbox puts facts into the runtime's record of an agent's sandbox.
func (e *env) setSandbox(agentID string, facts map[string]any) {
	e.t.Helper()
	e.exec(`INSERT INTO runtime_sandboxes AS s (agent_id, record) VALUES ($1, $2)
ON CONFLICT (agent_id) DO UPDATE SET record = s.record || excluded.record`, agentID, facts)
}

func TestEveryWriteIsIdempotent(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withSecrets("claude-sonnet-5-5", "WEBHOOK_SECRET", "NOTES_KEY"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	agentID := e.createAgent(map[string]any{"template": "reviewer@1", "secrets": map[string]any{"NOTES_KEY": map[string]any{"value": "n0"}, "WEBHOOK_SECRET": map[string]any{"value": "s1"}}})["id"].(string)
	agent := "/v1/agents/" + agentID
	v2, v2ctype := upload(t, bundle(t, withSecrets("claude-opus-5-5", "WEBHOOK_SECRET", "NOTES_KEY"), map[string]string{"AGENTS.md": "Review."}))
	v3, v3ctype := upload(t, bundle(t, withSecrets("claude-haiku-5-5", "WEBHOOK_SECRET", "NOTES_KEY"), map[string]string{"AGENTS.md": "Review."}))

	type req struct {
		path  string
		body  any
		raw   []byte
		ctype string
	}
	for _, tc := range []struct {
		name, method, pattern string
		status                int
		first, other          req
		setup                 func()
	}{
		{name: "config", method: "PATCH", pattern: "/v1/agents/{agentId}/config", status: 200,
			first: req{path: agent + "/config", body: map[string]any{"smallModel": "claude-haiku-5-5"}},
			other: req{path: agent + "/config", body: map[string]any{"smallModel": "claude-sonnet-5-5"}}},
		{name: "template version", method: "POST", pattern: "/v1/projects/{projectId}/templates/{name}/versions", status: 200,
			first: req{path: "/v1/projects/" + e.project + "/templates/reviewer/versions", raw: v2, ctype: v2ctype},
			other: req{path: "/v1/projects/" + e.project + "/templates/reviewer/versions", raw: v3, ctype: v3ctype}},
		{name: "commit", method: "POST", pattern: "/v1/agents/{agentId}/commits", status: 200,
			first: req{path: agent + "/commits", body: map[string]any{"message": "Review in Spanish", "files": map[string]any{"AGENTS.md": "Revisa."}}},
			other: req{path: agent + "/commits", body: map[string]any{"message": "Review in French", "files": map[string]any{"AGENTS.md": "Relis."}}}},
		{name: "agent secret set", method: "PUT", pattern: "/v1/agents/{agentId}/secrets/{secret}", status: 200,
			first: req{path: agent + "/secrets/WEBHOOK_SECRET", body: map[string]any{"value": "w1"}},
			other: req{path: agent + "/secrets/WEBHOOK_SECRET", body: map[string]any{"value": "w2"}}},
		{name: "agent secret delete", method: "DELETE", pattern: "/v1/agents/{agentId}/secrets/{secret}", status: 204,
			first: req{path: agent + "/secrets/WEBHOOK_SECRET"},
			other: req{path: agent + "/secrets/OTHER"}},
		{name: "sandbox recreate", method: "POST", pattern: "/v1/agents/{agentId}/sandbox/recreate", status: 202,
			first: req{path: agent + "/sandbox/recreate"}, other: req{path: "/v1/agents/" + ids.New("agt") + "/sandbox/recreate"},
			setup: func() { e.loseSandbox(agentID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup()
			}
			key := map[string]string{"Idempotency-Key": "k-" + tc.name}
			send := func(r req) result {
				return e.do(call{method: tc.method, pattern: tc.pattern, path: r.path, body: r.body, raw: r.raw, ctype: r.ctype, headers: key})
			}
			first := send(tc.first)
			e.want(first, tc.status, "")
			again := send(tc.first)
			if again.status != first.status || !bytes.Equal(again.body, first.body) || again.header.Get("Idempotent-Replayed") != "true" {
				t.Fatalf("retry %d %s %v, want %d %s", again.status, again.body, again.header, first.status, first.body)
			}
			if tc.name == "sandbox recreate" {
				if n := e.count(`SELECT count(*) FROM gw_events WHERE agent_id = $1 AND type = 'agent.sandbox.recreated'`, agentID); n != 1 {
					t.Fatalf("%d agent.sandbox.recreated", n)
				}
				return
			}
			e.want(send(tc.other), 409, "conflict(idempotency_key_reused)")
		})
	}
}

func (e *env) effective(agentID, name string) string {
	e.t.Helper()
	r, err := e.api.GetSandboxSecrets(e.ctx, &svcv1.GetSandboxSecretsRequest{AgentId: agentID})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, s := range r.GetSecrets() {
		if s.GetName() == name {
			return s.GetValue()
		}
	}
	return "<none>"
}

func missing(t *testing.T, r result) []any {
	t.Helper()
	d := r.json(t)["error"].(map[string]any)["details"].(map[string]any)
	if d["field"] != "secrets" {
		t.Fatalf("details %v", d)
	}
	return d["missing"].([]any)
}

func TestAgentSecrets(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withSecrets("claude-sonnet-5-5", "WEBHOOK_SECRET", "NOTES_KEY"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	create := func(body map[string]any) result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body})
	}
	r := create(map[string]any{"template": "reviewer@1"})
	e.want(r, 400, "invalid_request")
	if m := missing(t, r); len(m) != 2 || m[0] != "WEBHOOK_SECRET" || m[1] != "NOTES_KEY" {
		t.Fatalf("missing %v", m)
	}
	r = create(map[string]any{"template": "reviewer@1", "secrets": map[string]any{"NOTES_KEY": map[string]any{"value": "n0"}, "EXTRA": map[string]any{"value": "x"}}})
	e.want(r, 400, "invalid_request")
	if m := missing(t, r); len(m) != 1 || m[0] != "WEBHOOK_SECRET" {
		t.Fatalf("missing %v", m)
	}
	wantField(t, e, create(map[string]any{"secrets": map[string]any{"EXTRA": map[string]any{"value": "x", "hosts": []any{}}}}), "secrets.EXTRA.hosts")
	wantField(t, e, create(map[string]any{"secrets": map[string]any{"EXTRA": map[string]any{"value": "x", "hosts": []any{map[string]any{"host": "git.example.com", "auth": "basic"}}}}}),
		"secrets.EXTRA.hosts[0].username")
	if n := e.count(`SELECT count(*) FROM api_agent_registry`); n != 0 {
		t.Fatalf("%d agents after refused creates", n)
	}
	created := create(map[string]any{"template": "reviewer@1", "secrets": map[string]any{"NOTES_KEY": map[string]any{"value": "n0"}, "WEBHOOK_SECRET": map[string]any{"value": "s1"},
		"EXTRA": map[string]any{"value": "x0", "hosts": []any{map[string]any{"host": "api.example.com", "header": ""}}}}})
	e.want(created, 200, "")
	agentID := created.json(t)["id"].(string)
	if got := e.effective(agentID, "NOTES_KEY") + " " + e.effective(agentID, "WEBHOOK_SECRET"); got != "n0 s1" {
		t.Fatalf("effective values %q", got)
	}
	base := "/v1/agents/" + agentID + "/secrets"
	const one = "/v1/agents/{agentId}/secrets/{secret}"

	set := e.do(call{method: "PUT", pattern: one, path: base + "/NOTES_KEY", body: map[string]any{"value": "n1"}})
	e.want(set, 200, "")
	if got := set.json(t); got["name"] != "NOTES_KEY" || got["setAt"] == nil || got["hosts"] != nil || len(got) != 3 {
		t.Fatalf("set %s", set.body)
	}
	e.want(e.do(call{method: "PUT", pattern: one, path: base + "/WEBHOOK_SECRET", body: map[string]any{"value": "mine"}}), 200, "")
	if got := e.effective(agentID, "NOTES_KEY") + " " + e.effective(agentID, "WEBHOOK_SECRET"); got != "n1 mine" {
		t.Fatalf("effective values %q", got)
	}
	list := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/secrets", path: base})
	e.want(list, 200, "")
	data := list.json(t)["data"].([]any)
	if len(data) != 3 || data[0].(map[string]any)["name"] != "EXTRA" || fmt.Sprint(data[0].(map[string]any)["hosts"]) != "[map[host:api.example.com]]" ||
		data[1].(map[string]any)["name"] != "NOTES_KEY" || data[1].(map[string]any)["hosts"] != nil {
		t.Fatalf("list %s", list.body)
	}
	plain := e.do(call{method: "PUT", pattern: one, path: base + "/EXTRA", body: map[string]any{"value": "x1"}})
	e.want(plain, 200, "")
	if got := plain.json(t); got["hosts"] != nil {
		t.Fatalf("a set without hosts %s", plain.body)
	}
	wantField(t, e, e.do(call{method: "PUT", pattern: one, path: base + "/EXTRA", body: map[string]any{"value": "x", "hosts": []any{}}}), "hosts")
	wantField(t, e, e.do(call{method: "PUT", pattern: one, path: base + "/1ST", body: map[string]any{"value": "x"}}), "secret")
	bind := func(name string, from int) result {
		var hosts []any
		for i := range 6 {
			hosts = append(hosts, map[string]any{"host": fmt.Sprintf("h%d.example.com", from+i)})
		}
		return e.do(call{method: "PUT", pattern: one, path: base + "/" + name, body: map[string]any{"value": "x", "hosts": hosts}})
	}
	e.want(bind("EXTRA", 0), 200, "")
	wantField(t, e, bind("NOTES_KEY", 6), "hosts")
	e.want(bind("EXTRA", 6), 200, "")
	bare := e.createAgent(map[string]any{"secrets": map[string]any{"OWN": map[string]any{"value": "o0"}}})["id"].(string)
	e.want(e.do(call{method: "PUT", pattern: one, path: "/v1/agents/" + bare + "/secrets/OTHER", body: map[string]any{"value": "o1"}}), 200, "")
	for _, b := range [][]byte{list.body, set.body, plain.body} {
		for _, v := range []string{"n0", "n1", "s1", "x0", "x1", "o0", "o1", "mine"} {
			if strings.Contains(string(b), `"`+v+`"`) {
				t.Fatalf("a response holds the value %s: %s", v, b)
			}
		}
	}
	other := e.newCredential(e.newProject())
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/secrets", path: base, cred: other}), 404, "not_found")
	for _, name := range []string{"/NOTES_KEY", "/EXTRA"} {
		e.want(e.do(call{method: "DELETE", pattern: one, path: base + name}), 204, "")
		e.want(e.do(call{method: "DELETE", pattern: one, path: base + name}), 404, "not_found")
	}
	if got := e.effective(agentID, "NOTES_KEY"); got != "<none>" {
		t.Fatalf("a listed secret is %q after its delete", got)
	}
	e.want(e.do(call{method: "PUT", pattern: one, path: base + "/NOTES_KEY", body: map[string]any{"value": "n1"}}), 200, "")
	for _, b := range [][]byte{created.body, e.do(call{method: "GET", path: "/v1/agents/" + agentID}).body} {
		for _, v := range []string{"n0", "s1", "x0", "n1", "mine"} {
			if strings.Contains(string(b), `"`+v+`"`) {
				t.Fatalf("a response holds the value %s: %s", v, b)
			}
		}
	}

	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID}), 204, "")
	if n := e.count(`SELECT count(*) FROM api_things WHERE agent_id = $1`, agentID); n != 0 {
		t.Fatalf("%d secrets of the deleted agent", n)
	}
}

func TestCreateRefusedByTheGateway(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withSecrets("claude-sonnet-5-5", "TOKEN"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	templated := map[string]any{"template": "reviewer@1", "secrets": map[string]any{"TOKEN": map[string]any{"value": "t0"}}}
	create := func(id string, body map[string]any) result {
		b := maps.Clone(body)
		b["id"] = id
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: b})
	}
	chosen := ids.New("agt")
	e.gateway.refuse(true, false)
	wantField(t, e, create(chosen, templated), "template")
	if n := e.count(`SELECT count(*) FROM api_things WHERE kind = 'secret'`); n != 0 {
		t.Fatalf("the refused create left %d secrets", n)
	}
	e.gateway.refuse(false, false)
	r := create(chosen, templated)
	e.want(r, 200, "")
	if a := r.json(t); a["id"] != chosen {
		t.Fatalf("the refused create held the id: %v", a)
	}

	refused := ids.New("agt")
	e.gateway.refuse(false, true)
	wantField(t, e, create(refused, map[string]any{"config": map[string]any{"model": "claude-opus-5-5"}}), "config")
	r = e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + chosen + "/config", body: map[string]any{"model": "claude-opus-5-5"}})
	if r.status != 400 || r.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"] != "body" {
		t.Fatalf("a refused config change %d %s", r.status, r.body)
	}
	e.gateway.refuse(false, false)
	if a, err := registry.Get(e.ctx, e.db, refused, registry.Plain); err != nil || a != nil {
		t.Fatalf("the refused create held the id: %+v %v", a, err)
	}
	if n := e.count(`SELECT count(*) FROM gw_agent_state WHERE agent_id = $1 AND NOT deleted`, refused); n != 0 {
		t.Fatalf("the gateway keeps the refused agent")
	}
	if data := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents"}).json(t)["data"].([]any); len(data) != 1 {
		t.Fatalf("agents %v", data)
	}

	stuck := ids.New("agt")
	e.exec(`INSERT INTO api_agent_registry (id, project_id, sandbox_provider, created_event, state, created_at) VALUES ($1, $2, 'e2b', $3, 'creating', now())`, stuck, e.project, ids.New("evt"))
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + stuck}), 204, "")
	if a, err := registry.Get(e.ctx, e.db, stuck, registry.Plain); err != nil || a.State != registry.Deleted {
		t.Fatalf("a deleted creating agent: %+v %v", a, err)
	}
}

func TestAgentWritesAreScopedToTheProject(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	path := "/v1/agents/" + agentID
	key := map[string]string{"Idempotency-Key": "shared"}
	body := map[string]any{"metadata": map[string]any{"a": 1}}
	other := e.newCredential(e.newProject())
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: body, headers: key, cred: other}), 404, "not_found")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: path, body: body, headers: key}), 200, "")
}

func TestModelCursor(t *testing.T) {
	e := newEnv(t)
	cursor := base64.RawURLEncoding.EncodeToString([]byte(`{"i":-1}`))
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models?cursor=" + cursor}), 400, "invalid_request")
}

func TestRemoteMCPURLs(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	mcp := func(url string) result {
		return e.patch(agentConfig, "/v1/agents/"+agentID+"/config", server("s", map[string]any{"kind": "http", "url": url}))
	}
	r := mcp("http://evil.example/mcp")
	if r.status != 400 || r.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"] != "mcpServers.s.url" {
		t.Fatalf("a remote http URL %d %s", r.status, r.body)
	}
	e.want(mcp("http://127.0.0.1:8080/mcp"), 200, "")
	e.want(mcp("https://mcp.example/mcp"), 200, "")
	createWith := func(name string, entry map[string]any) result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
			body: map[string]any{"config": map[string]any{"mcpServers": map[string]any{name: entry}}}})
	}
	wantField(t, e, createWith("s", map[string]any{"kind": "http", "url": "http://evil.example/mcp", "enabled": true}), "config.mcpServers.s.url")
	r = createWith("s", map[string]any{"kind": "http", "url": "https://mcp.example/mcp", "enabled": true})
	e.want(r, 200, "")
	created := r.json(t)["id"].(string)
	r = e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + created + "/config"})
	e.want(r, 200, "")
	servers := r.json(t)["agent"].(map[string]any)["mcpServers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["url"] != "https://mcp.example/mcp" {
		t.Fatalf("an http entry without command: %s", r.body)
	}
	e.want(createWith("g", map[string]any{"kind": "stdio", "command": "npx"}), 200, "")
}

func TestTemplateSkills(t *testing.T) {
	e := newEnv(t)
	doc := strings.Replace(reviewer("claude-sonnet-5-5"), "  skills: []", "  skills:\n    - name: review\n      path: skills/review", 1)
	e.want(e.createVersion("reviewer", bundle(t, doc, map[string]string{"AGENTS.md": "Review.", "skills/review/SKILL.md": "# Review\n"})), 200, "")
	agentID := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	cfg := e.config(agentID)
	skills, _ := cfg["agent"].(map[string]any)["skills"].([]any)
	if len(skills) != 1 {
		t.Fatalf("the agent's config %v", cfg["agent"])
	}
	sk := skills[0].(map[string]any)
	want := base64.StdEncoding.EncodeToString([]byte("# Review\n"))
	if sk["name"] != "review" || sk["enabled"] != true || sk["files"].(map[string]any)["SKILL.md"] != want {
		t.Fatalf("skill %v", sk)
	}
}
