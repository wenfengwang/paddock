// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"strings"
	"testing"
)

func withMCP(model string) string {
	return strings.Replace(reviewer(model), "  mcp_servers: []\n", "  mcp_servers:\n    - name: gh\n      kind: http\n      url: https://mcp.example.com/mcp\n", 1)
}

func entry(t *testing.T, layer any, name string) map[string]any {
	t.Helper()
	l, _ := layer.(map[string]any)
	list, _ := l["mcpServers"].([]any)
	for _, e := range list {
		if m := e.(map[string]any); m["name"] == name {
			return m
		}
	}
	return nil
}

const agentConfig, sessionConfig = "/v1/agents/{agentId}/config", "/v1/sessions/{sessionId}/config"

// server is the body of a patch that gives one MCP server.
func server(name string, value any) map[string]any {
	return map[string]any{"mcpServers": map[string]any{name: value}}
}

func (e *env) patch(pattern, path string, body any) result {
	return e.do(call{method: "PATCH", pattern: pattern, path: path, body: body})
}

func TestConfigRoutes(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withMCP("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	agentID := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	base := "/v1/agents/" + agentID + "/config"
	commits := func() int {
		return e.count(`SELECT count(*) FROM gw_events WHERE agent_id = $1 AND type = 'agent.commit.accepted'`, agentID)
	}

	before := commits()
	r := e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: base, body: map[string]any{"model": "claude-opus-5-5", "env": map[string]any{"A": "1"}}})
	e.want(r, 200, "")
	if n := commits() - before; n != 1 {
		t.Fatalf("one PATCH made %d commits", n)
	}
	wantField(t, e, e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: base, body: map[string]any{"systemPrompt": "x"}}), "systemPrompt")
	wantField(t, e, e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: base, body: map[string]any{"harness": "codex"}}), "harness")
	for name, value := range map[string]string{"A": "${secrets.TOKEN}", "HOME": "/srv", "MY-VAR": "x", "BIG": strings.Repeat("x", 16<<10+1)} {
		wantField(t, e, e.patch(agentConfig, base, map[string]any{"env": map[string]any{name: value}}), "env."+name)
	}

	before = commits()
	for _, url := range []string{"${secrets.DOCS_URL}", "${secrets.DOCS_URL}", "paddock-placeholder-DOCS_URL"} {
		r = e.patch(agentConfig, base, server("docs", map[string]any{"kind": "http", "url": url}))
		e.want(r, 200, "")
		if got := entry(t, r.json(t)["agent"], "docs"); got["url"] != "paddock-placeholder-DOCS_URL" {
			t.Fatalf("a server whose address is a secret: %v", got)
		}
	}
	if n := commits() - before; n != 1 {
		t.Fatalf("one server, given again as it was sent and as it was read, made %d commits", n)
	}

	off, on := map[string]any{"enabled": false}, map[string]any{"enabled": true}
	r = e.patch(agentConfig, base, server("gh", off))
	e.want(r, 200, "")
	layers := r.json(t)
	for _, layer := range []string{"agent", "merged"} {
		if got := entry(t, layers[layer], "gh"); got["enabled"] != false || got["url"] != "https://mcp.example.com/mcp" {
			t.Fatalf("the entry in %s: %v", layer, got)
		}
	}
	e.want(e.patch(agentConfig, base, server("nope", off)), 404, "not_found")
	wantField(t, e, e.patch(agentConfig, base, map[string]any{"marketplaces": map[string]any{"m": map[string]any{"source": "acme/m", "enabled": false}}}), "marketplaces.m.enabled")
	wantField(t, e, e.patch(agentConfig, base, server("gh", map[string]any{})), "mcpServers.gh.enabled")
	e.want(e.do(call{method: "PUT", path: base + "/mcp-servers/gh", body: on}), 404, "not_found")

	r = e.patch(agentConfig, base, server("gh", nil))
	e.want(r, 200, "")
	for _, layer := range []string{"agent", "merged"} {
		if got := entry(t, r.json(t)[layer], "gh"); got != nil {
			t.Fatalf("the template's entry stayed in %s after its delete: %v", layer, got)
		}
	}
	e.want(e.patch(agentConfig, base, server("gh", off)), 404, "not_found")
	e.want(e.patch(agentConfig, base, server("gh", map[string]any{"kind": "http", "url": "https://mcp.example.com/mcp"})), 200, "")

	s := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agentID + "/sessions",
		body: map[string]any{"harness": "claude-code", "config": map[string]any{"model": "claude-haiku-5-5"}}})
	e.want(s, 200, "")
	sessionID := s.json(t)["session"].(map[string]any)["id"].(string)
	sessionModel := func() any {
		r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/config", path: "/v1/sessions/" + sessionID + "/config"})
		e.want(r, 200, "")
		return r.json(t)["session"].(map[string]any)["model"]
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: base, body: map[string]any{"model": "claude-sonnet-5-5"}}), 200, "")
	if m := sessionModel(); m != "claude-haiku-5-5" {
		t.Fatalf("an agent write without resetSessions cleared the session's model: %v", m)
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: base + "?resetSessions=true", body: map[string]any{"model": "claude-opus-5-5"}}), 200, "")
	if m := sessionModel(); m != nil {
		t.Fatalf("resetSessions kept the session's model: %v", m)
	}

	sbase := "/v1/sessions/" + sessionID + "/config"
	r = e.patch(sessionConfig, sbase, map[string]any{"env": map[string]any{"A": ""}})
	e.want(r, 200, "")
	if got := r.json(t)["merged"].(map[string]any)["env"].(map[string]any)["A"]; got != "" {
		t.Fatalf("a session that clears the agent's variable has %v", got)
	}
	r = e.patch(sessionConfig, sbase, server("gh", off))
	e.want(r, 200, "")
	if got := entry(t, r.json(t)["session"], "gh"); len(got) != 2 || got["enabled"] != false {
		t.Fatalf("session layer entry %v", got)
	}
	e.want(e.patch(agentConfig, base, server("gh", on)), 200, "")
	r = e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/config", path: sbase})
	if got := entry(t, r.json(t)["session"], "gh"); got["enabled"] != false {
		t.Fatalf("an agent write without resetSessions cleared the session's enabled-only entry: %v", got)
	}
	e.want(e.patch(agentConfig, base+"?resetSessions=true", server("gh", on)), 200, "")
	r = e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/config", path: sbase})
	if got := entry(t, r.json(t)["session"], "gh"); got != nil {
		t.Fatalf("resetSessions kept the session's enabled-only entry %v", got)
	}
	wantField(t, e, e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: base + "?resetSessions=maybe", body: map[string]any{"model": "m"}}), "resetSessions")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/sessions/{sessionId}/config", path: sbase, body: map[string]any{"systemPrompt": "x"}}), 400, "invalid_request")
}

func TestOnePatchIsOneChange(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agentID + "/sessions", body: map[string]any{"harness": "claude-code"}})
	e.want(r, 200, "")
	session := "/v1/sessions/" + r.json(t)["session"].(map[string]any)["id"].(string) + "/config"
	written := func(kind string) int {
		return e.count(`SELECT count(*) FROM gw_events WHERE agent_id = $1 AND type = $2`, agentID, kind)
	}
	gh := map[string]any{"kind": "http", "url": "https://mcp.example.com/mcp"}
	skill := map[string]any{"files": map[string]any{"SKILL.md": "IyBSZXZpZXc="}}
	for _, at := range []struct{ pattern, path, layer, event string }{
		{agentConfig, "/v1/agents/" + agentID + "/config", "agent", "agent.commit.accepted"}, {sessionConfig, session, "session", "session.config.updated"},
	} {
		before := written(at.event)
		e.want(e.patch(at.pattern, at.path, map[string]any{"mcpServers": map[string]any{"gh": gh, "old": gh}}), 200, "")
		r := e.patch(at.pattern, at.path, map[string]any{"model": "claude-opus-5-5", "mcpServers": map[string]any{"gh": map[string]any{"enabled": false}, "old": nil, "never": nil},
			"skills": map[string]any{"review": skill}, "plugins": map[string]any{"fmt": map[string]any{"source": nil}}, "marketplaces": map[string]any{"acme": map[string]any{"source": "acme/plugins"}}})
		e.want(r, 200, "")
		layer := r.json(t)[at.layer].(map[string]any)
		if got := entry(t, layer, "gh"); got["enabled"] != false || got["url"] != "https://mcp.example.com/mcp" || layer["model"] != "claude-opus-5-5" {
			t.Errorf("%s has %v", at.path, layer)
		}
		for list, n := range map[string]int{"mcpServers": 1, "skills": 1, "plugins": 1, "marketplaces": 1} {
			if got := layer[list].([]any); len(got) != n {
				t.Errorf("%s has the %s %v", at.path, list, got)
			}
		}
		if n := written(at.event) - before; n != 2 {
			t.Errorf("two patches of %s made %d events", at.path, n)
		}
		e.want(e.patch(at.pattern, at.path, map[string]any{"model": "claude-opus-5-5", "skills": map[string]any{"review": skill}}), 200, "")
		wantField(t, e, e.patch(at.pattern, at.path, map[string]any{}), "body")
		e.want(e.patch(at.pattern, at.path, map[string]any{"model": nil, "mcpServers": map[string]any{"gh": nil, "nope": map[string]any{"enabled": true}}}), 404, "not_found")
		if n := written(at.event) - before; n != 2 {
			t.Errorf("a patch of %s that changes nothing, or is refused, made an event", at.path)
		}
	}
}

func TestSessionSwitchOutlivesTheDefinition(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	agent := "/v1/agents/" + agentID + "/config"
	define := func(url string) {
		e.want(e.patch(agentConfig, agent, server("gh", map[string]any{"kind": "http", "url": url})), 200, "")
	}
	define("https://mcp.example.com/mcp")
	r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agentID + "/sessions", body: map[string]any{"harness": "claude-code"}})
	e.want(r, 200, "")
	base := "/v1/sessions/" + r.json(t)["session"].(map[string]any)["id"].(string) + "/config"
	e.want(e.patch(sessionConfig, base, server("gh", map[string]any{"enabled": false})), 200, "")
	read := func() map[string]any {
		r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/config", path: base})
		e.want(r, 200, "")
		return r.json(t)
	}

	e.want(e.patch(agentConfig, agent, server("gh", nil)), 200, "")
	layers := read()
	if got := entry(t, layers["session"], "gh"); len(got) != 2 || got["enabled"] != false {
		t.Fatalf("the switch left the session with the definition: %v", layers["session"])
	}
	if got := entry(t, layers["merged"], "gh"); got != nil {
		t.Fatalf("a switch without a definition is in merged: %v", got)
	}

	define("https://mcp2.example.com/mcp")
	if got := entry(t, read()["merged"], "gh"); got["enabled"] != false || got["url"] != "https://mcp2.example.com/mcp" {
		t.Fatalf("the entry defined again %v", got)
	}
}

func TestConfigIsTheLiveVersions(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withMCP("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	agentID := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	e.want(e.commit(agentID, "Use Opus and no servers", map[string]any{"paddock.yaml": reviewer("claude-opus-5-5")}), 200, "")
	layers := e.config(agentID)
	for _, l := range []string{"agent", "merged"} {
		if got := layers[l].(map[string]any)["model"]; got != "claude-opus-5-5" {
			t.Fatalf("%s model %v after a commit of paddock.yaml", l, got)
		}
		if got := entry(t, layers[l], "gh"); got != nil {
			t.Fatalf("%s keeps the entry the commit dropped: %v", l, got)
		}
	}
	e.want(e.patch(agentConfig, "/v1/agents/"+agentID+"/config", server("gh", map[string]any{"enabled": false})), 404, "not_found")
}

func TestCreateTakesTheConfigByName(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withMCP("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	create := func(config any) result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
			body: map[string]any{"template": "reviewer@1", "config": config}})
	}
	r := create(map[string]any{
		"model":        "claude-opus-5-5",
		"mcpServers":   map[string]any{"gh": map[string]any{"enabled": false}, "local": map[string]any{"kind": "stdio", "command": "mcp-local"}},
		"plugins":      map[string]any{"fmt": map[string]any{"source": "fmt@acme"}},
		"skills":       map[string]any{"review": map[string]any{"files": map[string]any{"SKILL.md": "IyBSZXZpZXc="}, "enabled": false}},
		"marketplaces": map[string]any{"acme": map[string]any{"source": "acme/plugins"}},
	})
	e.want(r, 200, "")
	agentID := r.json(t)["id"].(string)
	agent := e.config(agentID)["agent"].(map[string]any)
	if got := entry(t, agent, "gh"); got["enabled"] != false || got["url"] != "https://mcp.example.com/mcp" {
		t.Fatalf("the template's entry turned off: %v", got)
	}
	if got := entry(t, agent, "local"); got["command"] != "mcp-local" || got["enabled"] != true {
		t.Fatalf("the full entry %v", got)
	}
	if p := agent["plugins"].([]any); len(p) != 1 || p[0].(map[string]any)["name"] != "fmt" || p[0].(map[string]any)["enabled"] != true {
		t.Fatalf("plugins %v", p)
	}
	if sk := agent["skills"].([]any); len(sk) != 1 || sk[0].(map[string]any)["enabled"] != false {
		t.Fatalf("skills %v", sk)
	}
	if m := agent["marketplaces"].([]any); len(m) != 1 || m[0].(map[string]any)["name"] != "acme" {
		t.Fatalf("marketplaces %v", m)
	}

	e.want(create(map[string]any{"mcpServers": []any{map[string]any{"name": "gh", "enabled": false}}}), 400, "invalid_request")
	e.want(create(map[string]any{"mcpServers": map[string]any{"nope": map[string]any{"enabled": false}}}), 404, "not_found")
	wantField(t, e, create(map[string]any{"plugins": map[string]any{"fmt": map[string]any{"source": "x", "author": map[string]any{"kind": "user", "id": "u"}}}}), "config.plugins.fmt.author")
	wantField(t, e, create(map[string]any{"env": map[string]any{"A": "${{ secrets.TOKEN }}"}}), "config.env.A")
	wantField(t, e, create(map[string]any{"env": map[string]any{"HOME": "/srv"}}), "config.env.HOME")

	session := func(config any) result {
		return e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agentID + "/sessions",
			body: map[string]any{"harness": "claude-code", "config": config}})
	}
	r = session(map[string]any{"model": "claude-haiku-5-5", "mcpServers": map[string]any{"local": map[string]any{"enabled": false}}})
	e.want(r, 200, "")
	sessionID := r.json(t)["session"].(map[string]any)["id"].(string)
	r = e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/config", path: "/v1/sessions/" + sessionID + "/config"})
	e.want(r, 200, "")
	if got := entry(t, r.json(t)["session"], "local"); len(got) != 2 || got["enabled"] != false {
		t.Fatalf("the session's enabled-only entry %v", got)
	}
	e.want(session(map[string]any{"skills": []any{}}), 400, "invalid_request")
}
