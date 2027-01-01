// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

var author = map[string]any{"id": "usr_1", "name": "Ada"}

func TestTokens(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	other := e.createAgent(nil)["id"].(string)
	session := e.session(agentID)

	r := e.do(e.mint("", map[string]any{"ttlSeconds": 600, "session": session, "author": author, "grants": []string{"sessions:send", "usage:read"}}))
	e.want(r, 200, "")
	tok := r.json(t)
	if tok["session"] != session || tok["projectId"] != e.project || fmt.Sprint(tok["agents"]) != "["+agentID+"]" || !ids.Valid("tok", tok["id"].(string)) ||
		fmt.Sprint(tok["grants"]) != "[sessions:send usage:read]" || tok["author"].(map[string]any)["id"] != "usr_1" || tok["author"].(map[string]any)["kind"] != "user" {
		t.Fatalf("token %v", tok)
	}
	narrowed := tok["token"].(string)
	auth, err := e.api.Authorize(e.ctx, &svcv1.AuthorizeRequest{Route: "paddock.public.v1.Messages.Send", Authorization: "Bearer " + narrowed, SessionId: session})
	if err != nil || auth.GetToken().GetSessionId() != session || auth.GetProjectId() != e.project {
		t.Fatalf("Authorize = %v, %v", auth, err)
	}

	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = ids.New("agt")
	}
	for name, tc := range map[string]struct {
		body  map[string]any
		field string
	}{
		"neither agents nor a session":   {map[string]any{"ttlSeconds": 600, "author": author}, "agents"},
		"no agents":                      {map[string]any{"agents": []string{}, "author": author}, "agents"},
		"a ttl under a minute":           {map[string]any{"agents": []string{agentID}, "ttlSeconds": 10, "author": author}, "ttlSeconds"},
		"no author":                      {map[string]any{"agents": []string{agentID}, "ttlSeconds": 600}, "author"},
		"an author without an id":        {map[string]any{"agents": []string{agentID}, "ttlSeconds": 600, "author": map[string]any{"name": "x"}}, "author.id"},
		"terminal on a session token":    {map[string]any{"session": session, "author": author, "grants": []string{"terminal"}}, "grants"},
		"a grant that does not exist":    {map[string]any{"agents": []string{agentID}, "author": author, "grants": []string{"sandbox"}}, "grants"},
		"a session id in another format": {map[string]any{"session": "thread-1", "author": author}, "session"},
		"a session that does not exist":  {map[string]any{"session": ids.New("ses"), "author": author}, "session"},
		"agents and a session":           {map[string]any{"agents": []string{agentID}, "session": session, "author": author}, "agents"},
		"over 100 agents":                {map[string]any{"agents": tooMany, "author": author}, "agents"},
		"an agent of no project":         {map[string]any{"agents": []string{ids.New("agt")}, "author": author}, "agents"},
		"an agent id in another format":  {map[string]any{"agents": []string{"agent-1"}, "author": author}, "agents"},
	} {
		t.Run(name, func(t *testing.T) {
			wantField(t, e, e.do(e.mint("", tc.body)), tc.field)
		})
	}

	withAuthor := e.mint(agentID, map[string]any{"ttlSeconds": 600, "author": author})
	withAuthor.headers = map[string]string{"Paddock-Author": `{"id":"usr_2"}`}
	wantField(t, e, e.do(withAuthor), "Paddock-Author")

	watcher := e.token(agentID, map[string]any{"ttlSeconds": 60, "author": author})
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, cred: watcher}), 200, "")
	if !strings.HasPrefix(watcher, "pdk_at_") {
		t.Fatalf("token %q is not pdk_at_", watcher)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, cred: "pdk_st_" + strings.TrimPrefix(watcher, "pdk_at_")}), 401, "unauthenticated")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + other, cred: watcher}), 404, "not_found")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", cred: watcher}), 403, "forbidden")
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, cred: watcher, body: map[string]any{"metadata": map[string]any{"a": 1}}}), 403, "forbidden")
	byToken := e.mint(agentID, map[string]any{"ttlSeconds": 60, "author": author})
	byToken.cred = watcher
	e.want(e.do(byToken), 403, "forbidden")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/files", path: "/v1/agents/" + agentID + "/files", cred: watcher}), 403, "forbidden")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/templates", path: "/v1/projects/" + e.project + "/templates", cred: watcher}), 403, "forbidden")

	e.clock.advance(61 * time.Second)
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, cred: watcher}), 401, "unauthenticated")
	if _, err := e.api.Authorize(e.ctx, &svcv1.AuthorizeRequest{Route: "paddock.public.v1.Sessions.ListAgentSessions", Authorization: "Bearer " + watcher, AgentId: agentID}); err == nil {
		t.Fatal("Authorize accepts an expired token")
	}
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID}), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID, cred: narrowed}), 404, "not_found")
	e.want(e.do(e.mint(agentID, map[string]any{"ttlSeconds": 60, "author": author})), 400, "invalid_request")
}

func TestAgentSetToken(t *testing.T) {
	e := newEnv(t)
	a, b, c := e.createAgent(nil)["id"].(string), e.createAgent(nil)["id"].(string), e.createAgent(nil)["id"].(string)
	r := e.do(e.mint("", map[string]any{"agents": []string{a, b, a}, "author": author, "grants": []string{"sessions:manage"}}))
	e.want(r, 200, "")
	if got := r.json(t)["agents"]; fmt.Sprint(got) != fmt.Sprint([]any{a, b}) {
		t.Fatalf("agents %v", got)
	}
	tok := r.json(t)["token"].(string)
	for _, id := range []string{a, b} {
		e.want(e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + id + "/sessions", cred: tok,
			body: map[string]any{"harness": "claude-code"}}), 200, "")
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + c, cred: tok}), 404, "not_found")
	e.want(e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + c + "/sessions", cred: tok,
		body: map[string]any{"harness": "claude-code"}}), 404, "not_found")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/files", path: "/v1/agents/" + a + "/files", cred: tok}), 403, "forbidden")
	list := func(query string) []string {
		var out []string
		for _, id := range []string{a, b} {
			r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + id + "/sessions" + query, cred: tok})
			if r.status == 404 {
				continue
			}
			e.want(r, 200, "")
			for _, s := range r.json(t)["data"].([]any) {
				out = append(out, s.(map[string]any)["agentId"].(string))
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	want := []string{a, b}
	slices.Sort(want)
	e.session(c)
	if got := list(""); !slices.Equal(got, want) {
		t.Fatalf("the token's list %v, want %v", got, want)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + c + "/sessions", cred: tok}), 404, "not_found")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/sessions", path: "/v1/projects/" + e.project + "/sessions?agent=" + a, cred: tok}), 403, "forbidden")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + b}), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + b, cred: tok}), 404, "not_found")
	if got := list(""); !slices.Equal(got, []string{a}) {
		t.Fatalf("after its agent's delete, the token's list %v", got)
	}
	e.want(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + a, cred: tok}), 200, "")
}

func TestMintingRevealsNothingOutsideTheCredentialsProject(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	session := e.session(agent)
	outsider := e.newCredential(e.newProject())
	for name, body := range map[string]map[string]any{
		"an agent of the project":       {"agents": []string{agent}},
		"an agent of no project":        {"agents": []string{ids.New("agt")}},
		"a session of the project":      {"session": session},
		"a session that does not exist": {"session": ids.New("ses")},
	} {
		t.Run(name, func(t *testing.T) {
			body["author"] = author
			c := e.mint("", body)
			c.cred = outsider
			r := e.do(c)
			e.want(r, 404, "not_found")
			if msg := r.json(t)["error"].(map[string]any)["message"]; msg != "not found in the credential's scope" {
				t.Fatalf("message %v", msg)
			}
		})
	}
}
