// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func (e *env) commits(agentID string) []map[string]any {
	e.t.Helper()
	r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/commits", path: "/v1/agents/" + agentID + "/commits"})
	e.want(r, 200, "")
	var out []map[string]any
	for _, c := range r.json(e.t)["data"].([]any) {
		out = append(out, c.(map[string]any))
	}
	return out
}

func (e *env) definition(agentID, path string) string {
	e.t.Helper()
	r := e.do(call{method: "GET", path: "/v1/agents/" + agentID + "/definition/" + path})
	e.want(r, 200, "")
	return string(r.body)
}

func TestAnAgentStartsWithACopyOfItsTemplate(t *testing.T) {
	e := newEnv(t)
	publish := func(instructions, message string) {
		t.Helper()
		e.want(e.createVersion("reviewer", bundle(t, withMCP("claude-sonnet-5-5"), map[string]string{"AGENTS.md": instructions}), message), 200, "")
	}
	publish("Review.", "The first one")
	type commit struct{ message, author, status string }
	history := func(agentID string) []commit {
		t.Helper()
		var out []commit
		for _, c := range e.commits(agentID) {
			out = append(out, commit{c["message"].(string), c["author"].(map[string]any)["kind"].(string), c["status"].(string)})
		}
		return out
	}

	plain := e.createAgent(map[string]any{"template": "reviewer"})
	id := plain["id"].(string)
	first := commit{"Template reviewer, version 1\n\nThe first one", "paddock", "live"}
	if got := history(id); !slices.Equal(got, []commit{first}) {
		t.Fatalf("the commits of a new agent %q", got)
	}
	if live := e.commits(id)[0]["id"]; plain["commit"] != live || e.agent(id)["commit"] != live {
		t.Fatalf("the agent shows the version %v, and %v is live", plain["commit"], live)
	}
	if got := e.definition(id, "AGENTS.md") + e.definition(id, "paddock.yaml"); got != "Review."+withMCP("claude-sonnet-5-5") {
		t.Fatalf("the agent's files\n%s", got)
	}

	configured := e.createAgent(map[string]any{"template": "reviewer@1", "config": map[string]any{"model": "claude-opus-5-5", "mcpServers": map[string]any{"gh": map[string]any{"enabled": false}}}})
	other := configured["id"].(string)
	first.status = "replaced"
	if got := history(other); len(got) != 2 || got[1] != first || got[0].author != "developer" || got[0].status != "live" {
		t.Fatalf("the commits of an agent with a config %q", got)
	}
	all := e.commits(other)
	if configured["commit"] != all[0]["id"] || all[1]["id"] != plain["commit"] || !reflect.DeepEqual(all[0]["files"], []any{"paddock.yaml"}) {
		t.Fatalf("the versions of an agent with a config: %v, live %v", all, configured["commit"])
	}
	if yaml := e.definition(other, "paddock.yaml"); !strings.Contains(yaml, "model: claude-opus-5-5") || !strings.Contains(yaml, "enabled: false") {
		t.Fatalf("the config is not in the file:\n%s", yaml)
	}

	publish("Review again.", "The second one")
	if got := e.definition(id, "AGENTS.md"); got != "Review." {
		t.Fatalf("a new version of the template changed the agent: %q", got)
	}

	bare := e.createAgent(nil)
	if got := history(bare["id"].(string)); len(got) != 1 || got[0].author != "paddock" || bare["template"] != nil || bare["commit"] != e.commits(bare["id"].(string))[0]["id"] {
		t.Fatalf("a bare agent %v with the commits %q", bare, got)
	}
}

func TestCreateFromATemplateDeletedMeanwhile(t *testing.T) {
	e := newEnv(t)
	e.want(e.createVersion("reviewer", bundle(t, withSecrets("claude-sonnet-5-5", "TOKEN"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	id := ids.New("agt")
	agents := call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents",
		body: map[string]any{"id": id, "template": "reviewer", "secrets": map[string]any{"TOKEN": map[string]any{"value": "t0"}}}}
	held, release := e.gateway.hold()
	defer release()
	answer := make(chan result, 1)
	go func() { answer <- e.do(agents) }()
	<-held
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}", path: "/v1/projects/" + e.project + "/templates/reviewer"}), 204, "")
	release()
	r := <-answer
	e.want(r, 404, "not_found")
	if said := r.json(t)["error"].(map[string]any)["message"]; said != "no template version reviewer@1" {
		t.Errorf("the refusal says %q", said)
	}
	if n := e.count(`SELECT count(*) FROM api_things WHERE kind = 'secret'`); n != 0 {
		t.Errorf("the refused create left %d secrets", n)
	}
	if a := e.createAgent(map[string]any{"id": id}); a["id"] != id || a["template"] != nil {
		t.Errorf("the refused create held the id: %v", a)
	}
}

func TestAnAgentDeletedWhileItIsMadeIsNotLeftBehind(t *testing.T) {
	e := newEnv(t)
	id := ids.New("agt")
	held, release := e.gateway.hold()
	defer release()
	create := call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{"id": id}}
	made := make(chan result, 1)
	go func() { made <- e.do(create) }()
	<-held
	del := call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + id, headers: map[string]string{"Idempotency-Key": "d"}}
	e.want(e.do(del), 204, "")
	release()
	e.want(<-made, 404, "not_found")
	if n := e.count(`SELECT count(*) FROM gw_agent_state WHERE agent_id = $1 AND NOT deleted`, id); n != 0 {
		t.Fatal("the gateway keeps an agent that nobody can delete")
	}
	e.want(e.do(del), 204, "")
	e.want(e.do(create), 409, "conflict(agent_id_exists)")
}
