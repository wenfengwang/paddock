// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"testing"

	"github.com/wenfengwang/paddock/internal/apisvc/sandboxproviders"
)

func TestRowsWithFieldsOfAnotherRelease(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, reviewer("claude-sonnet-5-5"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	e.modelProvider("acme", "openai", "m1")
	provider := e.createSandboxProvider("", e.project, map[string]any{"kind": "e2b", "config": map[string]any{"apiKey": "e2b_secret_1", "image": "base"}})["id"].(string)
	agent := e.createAgent(map[string]any{"template": "reviewer", "sandboxProvider": provider})["id"].(string)
	_, session := e.openSession(agent)
	p, a, s := "/v1/projects/"+e.project, "/v1/agents/"+agent, "/v1/sessions/"+session
	e.want(e.do(call{method: "PUT", path: a + "/secrets/KEY", body: map[string]any{"value": "v"}}), 200, "")
	e.want(e.do(call{method: "PATCH", path: s + "/config", body: map[string]any{"model": "claude-opus-5-5"}}), 200, "")

	waitFor(t, "the reports of the daemon", func() bool {
		return e.count(`SELECT (SELECT count(*) FROM gw_session_live WHERE work IS NOT NULL) * (SELECT count(*) FROM gw_agent_harness)`) > 0
	})
	config := e.stored(provider)
	config["addedLater"] = nil
	sealed, err := sandboxproviders.Seal(secretKey, e.project, provider, string(mustJSON(t, config)))
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE api_things SET sealed = $2 WHERE id = $1`, provider, sealed)
	for _, c := range []struct{ table, column string }{
		{"api_things", "doc"}, {"gw_agent_commits", "definition"}, {"gw_agent_commits", "answer"}, {"gw_agent_harness", "facts"},
		{"gw_session_live", "facts"}, {"gw_session_live", "work"}, {"gw_sessions", "settings"}, {"gw_sessions", "last_applied"},
	} {
		e.exec(`UPDATE ` + c.table + ` SET ` + c.column + ` = ` + c.column + ` || '{"addedLater": null, "outbox": []}'`)
	}

	for _, c := range []call{
		{method: "GET", path: p + "/model-providers"},
		{method: "GET", path: p + "/models"},
		{method: "GET", path: p + "/sandbox-providers"},
		{method: "GET", path: p + "/agents"},
		{method: "GET", path: a + "/config"},
		{method: "GET", path: a + "/commits"},
		{method: "GET", path: a + "/harnesses"},
		{method: "GET", path: a + "/secrets"},
		{method: "GET", path: a + "/sessions"},
		{method: "GET", path: s},
		{method: "GET", path: s + "/config"},
		{method: "PATCH", path: a + "/config", body: map[string]any{"model": "claude-sonnet-5-5"}},
		{method: "POST", path: s + "/messages", body: map[string]any{"message": map[string]any{"text": "hi"}}},
		{method: "POST", path: a + "/exec", body: map[string]any{"command": []string{"echo", "hi"}}},
	} {
		if r := e.do(c); r.status != 200 {
			t.Errorf("%s %s: %d %s", c.method, c.path, r.status, r.body)
		}
	}
}
