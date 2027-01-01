// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"strings"
	"testing"
)

func TestCreateAgentTemplateAndConfig(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withMCP("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	e.want(e.createVersion("reviewer", bundle(t, withMCP("claude-opus-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")

	a := e.createAgent(map[string]any{"template": "reviewer", "config": map[string]any{"model": "claude-haiku-5-5", "mcpServers": map[string]any{"gh": map[string]any{"enabled": false}}}})
	if a["template"].(map[string]any)["version"] != float64(2) {
		t.Fatalf("a bare name took %v, want the latest version 2", a["template"])
	}
	id := a["id"].(string)
	cfg := e.config(id)["agent"].(map[string]any)
	if got := entry(t, cfg, "gh"); cfg["model"] != "claude-haiku-5-5" || got["enabled"] != false || got["url"] != "https://mcp.example.com/mcp" {
		t.Fatalf("the config of the template and of the create: %v", cfg)
	}

	create := func(body map[string]any) result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body})
	}
	e.want(create(map[string]any{"template": "reviewer@1", "config": map[string]any{"mcpServers": map[string]any{"other": map[string]any{"enabled": false}}}}), 404, "not_found")
	e.want(create(map[string]any{"config": map[string]any{"plugins": map[string]any{"gh": map[string]any{"enabled": false}}}}), 404, "not_found")
}

func TestCreateAgentIdempotencyWithABareTemplate(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	create := func() result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
			body: map[string]any{"template": "reviewer"}, headers: map[string]string{"Idempotency-Key": "bare-1"}})
	}
	first := create()
	e.want(first, 200, "")
	e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-opus-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	again := create()
	e.want(again, 200, "")
	if again.json(t)["id"] != first.json(t)["id"] || again.json(t)["template"].(map[string]any)["version"] != float64(1) {
		t.Fatalf("the retry after a new upload: %s", again.body)
	}
}

func TestTemplateModelsAreInTheCatalog(t *testing.T) {
	e := newEnv(t)
	for doc, field := range map[string]string{
		reviewer("claude-unknown-1"): "config.model",
		reviewer("acme/m1"):          "config.model",
		strings.Replace(reviewer("claude-sonnet-5-5"), "  permission_mode: bypass\n", "  small_model: nope/m\n  permission_mode: bypass\n", 1): "config.small_model",
	} {
		wantField(t, e, e.createVersion("reviewer", bundle(t, doc, map[string]string{"AGENTS.md": "Review."})), field)
	}
	e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	e.want(e.createVersion("reviewer", bundle(t, reviewer("gpt-5.5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
}

func TestNullIsNotAValueOfAnUpdate(t *testing.T) {
	e := newEnv(t)
	id := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_1", "image": "base"}})["id"].(string)
	for _, f := range []string{"image", "domain", "apiKey"} {
		wantField(t, e, e.sandboxProvider("PATCH", "", e.project, id, map[string]any{"kind": "e2b", "config": map[string]any{f: nil}}), "config."+f)
	}
	agent := e.createAgent(nil)["id"].(string)
	set := func(body map[string]any) result {
		return e.do(call{method: "PUT", pattern: "/v1/agents/{agentId}/secrets/{secret}", path: "/v1/agents/" + agent + "/secrets/TOKEN", body: body})
	}
	wantField(t, e, set(map[string]any{"value": "v", "hosts": nil}), "hosts")
	wantField(t, e, e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
		body: map[string]any{"secrets": map[string]any{"TOKEN": map[string]any{"value": "v", "hosts": nil}}}}), "secrets.TOKEN.hosts")
	e.want(set(map[string]any{"value": "v"}), 200, "")

	ib := e.createSandboxProvider("", e.project, map[string]any{"kind": "instabox", "config": map[string]any{"apiKey": "ib_secret_1", "endpoint": "https://ib.example.com/", "image": "snap-base"}})["id"].(string)
	for _, f := range []string{"apiKey", "endpoint", "image"} {
		wantField(t, e, e.sandboxProvider("PATCH", "", e.project, ib, map[string]any{"kind": "instabox", "config": map[string]any{f: nil}}), "config."+f)
	}
	ssh := e.createSSH()
	for _, f := range []string{"host", "user", "privateKey", "hostKey"} {
		wantField(t, e, e.sandboxProvider("PATCH", "", e.project, ssh, map[string]any{"kind": "ssh", "config": map[string]any{f: nil}}), "config."+f)
	}

	providers := "/v1/projects/" + e.project + "/model-providers"
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: providers,
		body: map[string]any{"name": "byok", "kind": "anthropic", "baseUrl": e.provider.srv.URL, "apiKey": goodKey, "models": []string{"m1"}}}), 200, "")
	for _, f := range []string{"baseUrl", "apiKey", "models", "testModel"} {
		wantField(t, e, e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: providers + "/byok",
			body: map[string]any{f: nil}}), f)
	}
}

func TestATokenNamesNoAuthor(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	tok := e.token(agent, map[string]any{"author": author, "grants": []string{"sessions:manage"}})
	r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agent + "/sessions", cred: tok,
		headers: map[string]string{"Paddock-Author": `{"id":"usr_2"}`}, body: map[string]any{"harness": "claude-code"}})
	wantField(t, e, r, "Paddock-Author")
	r = e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}/files/{path}", path: "/v1/agents/" + agent + "/files/a.txt", cred: tok,
		headers: map[string]string{"Paddock-Author": `{"id":"usr_2"}`}})
	wantField(t, e, r, "Paddock-Author")
}
