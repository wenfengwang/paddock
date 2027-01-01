// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

var agentGrants = []string{"files:read", "files:write", "terminal"}

type grantRow struct {
	name, method, path string
	body               any
	need               string
	agentOnly          bool
	stream             bool
}

func allows(grants []string, need string) bool {
	switch need {
	case "":
		return true
	case "sessions:send":
		return slices.Contains(grants, "sessions:send") || slices.Contains(grants, "sessions:manage")
	}
	return slices.Contains(grants, need)
}

func TestClientTokenGrantMatrix(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	mine, other := e.session(agent), e.session(agent)
	a, s := "/v1/agents/"+agent, "/v1/sessions/"+mine
	rows := []grantRow{
		{"agent get", "GET", a, nil, "", false, false},
		{"sessions list", "GET", a + "/sessions", nil, "", false, false},
		{"sessions watch", "GET", a + "/sessions/watch", nil, "", false, true},
		{"models", "GET", a + "/models", nil, "", false, false},
		{"harnesses", "GET", a + "/harnesses", nil, "", false, false},
		{"project sessions list", "GET", "/v1/projects/" + e.project + "/sessions?agent=" + agent, nil, "a deployment credential", false, false},
		{"project models", "GET", "/v1/projects/" + e.project + "/models", nil, "a deployment credential", false, false},
		{"sessions create", "POST", a + "/sessions", map[string]any{"harness": "claude-code"}, "sessions:manage", true, false},
		{"sessions create with a message", "POST", a + "/sessions", map[string]any{"harness": "claude-code", "message": map[string]any{"text": "hi"}}, "sessions:manage", true, false},
		{"files list", "GET", a + "/files", nil, "files:read", true, false},
		{"files read", "GET", a + "/files/a.txt", nil, "files:read", true, false},
		{"files watch", "GET", a + "/file-watch", nil, "files:read", true, true},
		{"files write", "PUT", a + "/files/a.txt", map[string]any{}, "files:write", true, false},
		{"files delete", "DELETE", a + "/files/a.txt", nil, "files:write", true, false},
		{"exec", "POST", a + "/exec", map[string]any{"command": []string{"true"}}, "terminal", true, false},
		{"terminals list", "GET", a + "/terminals", nil, "terminal", true, false},
		{"terminal open", "PUT", a + "/terminals/t1", map[string]any{}, "terminal", true, false},
		{"terminal get", "GET", a + "/terminals/main", nil, "terminal", true, false},
		{"terminal attach", "GET", a + "/terminals/main/attach", nil, "terminal", true, true},
		{"terminal close", "DELETE", a + "/terminals/t1", nil, "terminal", true, false},
		{"session get", "GET", s, nil, "", false, false},
		{"session view", "GET", s + "/view", nil, "", false, false},
		{"send", "POST", s + "/messages", map[string]any{"message": map[string]any{"text": "hi"}}, "sessions:send", false, false},
		{"attachment write", "PUT", s + "/messages/" + ids.New("msg") + "/attachments/a.png", map[string]any{}, "sessions:send", false, false},
		{"first attachment write", "PUT", a + "/messages/" + ids.New("msg") + "/attachments/a.png", map[string]any{}, "sessions:manage", true, false},
		{"stop", "POST", s + "/stop", map[string]any{}, "sessions:send", false, false},
		{"stop a task", "POST", s + "/stop", map[string]any{"target": map[string]any{"taskId": "bg1"}}, "sessions:send", false, false},
		{"compact", "POST", s + "/compact", map[string]any{}, "sessions:send", false, false},
		{"answer", "POST", s + "/questions/" + ids.New("evt") + "/answer", map[string]any{"dismiss": true}, "sessions:send", false, false},
		{"session update", "PATCH", s, map[string]any{"metadata": map[string]any{"k": "v"}}, "sessions:manage", false, false},
		{"session config update", "PATCH", s + "/config", map[string]any{"askUserTimeout": 600}, "sessions:manage", false, false},
		{"agent config update", "PATCH", a + "/config", map[string]any{"askUserTimeout": 600}, "agents:write", false, false},
		{"agent usage", "GET", a + "/usage", nil, "usage:read", true, false},
		{"session usage", "GET", s + "/usage", nil, "usage:read", false, false},
		{"project usage", "GET", "/v1/projects/" + e.project + "/usage", nil, "a deployment credential", false, false},
	}
	grantSets := [][]string{nil, {"sessions:send"}, {"sessions:manage"}, {"files:read"}, {"files:write"}, {"terminal"}, {"usage:read"}}
	for _, narrowed := range []bool{false, true} {
		for _, grants := range grantSets {
			body := map[string]any{"ttlSeconds": 600, "author": author, "grants": append([]string{}, grants...)}
			if narrowed {
				if len(grants) > 0 && slices.Contains(agentGrants, grants[0]) {
					continue
				}
				body["session"] = mine
			}
			tok := e.token(agent, body)
			if slices.Contains(grants, "sessions:manage") {
				if status := e.try("PATCH", s+"/config", map[string]any{"askUserTimeout": 600}, tok); status != 200 {
					t.Errorf("narrowed=%v: a sessions:manage token's session config write = %d, want 200", narrowed, status)
				}
			}
			for _, row := range rows {
				status := e.try(row.method, row.path, row.body, tok)
				want := allows(grants, row.need) && !(narrowed && row.agentOnly)
				label := fmt.Sprintf("narrowed=%v grants=%v %s (%s %s)", narrowed, grants, row.name, row.method, row.path)
				switch {
				case status == 401 || (status == 0 && !(want && row.stream)):
					t.Errorf("%s = %d", label, status)
				case want && status == 403:
					t.Errorf("%s = 403, want it allowed", label)
				case !want && status != 403:
					t.Errorf("%s = %d, want 403", label, status)
				}
			}
			if narrowed {
				for _, read := range []string{"/v1/sessions/" + other, "/v1/sessions/" + other + "/view"} {
					if status := e.try("GET", read, nil, tok); status != 404 {
						t.Errorf("narrowed=%v grants=%v: GET %s of another session = %d, want 404", narrowed, grants, read, status)
					}
				}
				if status := e.try("POST", "/v1/sessions/"+other+"/messages", map[string]any{"message": map[string]any{"text": "hi"}}, tok); status != 403 {
					t.Errorf("narrowed=%v grants=%v: a send to another session = %d, want 403", narrowed, grants, status)
				}
			}
			for _, raw := range []string{a + "/events", a + "/stream", s + "/events", s + "/stream"} {
				if status := e.try("GET", raw, nil, tok); status != 403 {
					t.Errorf("narrowed=%v grants=%v: GET %s = %d, want 403", narrowed, grants, raw, status)
				}
			}
		}
	}
}

func TestTheDocumentSaysWhichRoutesTakeAClientToken(t *testing.T) {
	e := newEnv(t)
	token := e.token(e.createAgent(nil)["id"].(string), map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{}})
	names := regexp.MustCompile(`\{[^}]*\}`)
	for path, ops := range loadContract(t).doc["paths"].(map[string]any) {
		for verb, op := range ops.(map[string]any) {
			r := e.do(call{method: strings.ToUpper(verb), pattern: path, path: names.ReplaceAllString(path, "1"), cred: token})
			refused, documented := strings.Contains(string(r.body), "deployment credential"), get(op, "security") != nil
			if refused != documented {
				t.Errorf("%s %s needs a deployment credential: %v in the document, %v at the server: %d %s", verb, path, documented, refused, r.status, r.body)
			}
		}
	}
}

func TestClientTokenMinting(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	session := e.session(agent)
	mint := func(body map[string]any) result {
		return e.do(e.mint(agent, body))
	}
	all := []string{"sessions:send", "sessions:manage", "files:read", "files:write", "terminal"}
	r := mint(map[string]any{"ttlSeconds": 600, "author": author, "grants": all})
	e.want(r, 200, "")
	if tok := r.json(t); fmt.Sprint(tok["grants"]) != fmt.Sprint(all) || fmt.Sprint(tok["agents"]) != "["+agent+"]" || tok["projectId"] != e.project {
		t.Fatalf("token %v", tok)
	}
	for _, grant := range agentGrants {
		r := mint(map[string]any{"ttlSeconds": 600, "session": session, "author": author, "grants": []string{"sessions:manage", grant}})
		wantField(t, e, r, "grants")
		want := grant + " is for a token for agents; a token for a session has no access to files or terminals. Leave the grant out, or ask with agents instead of session"
		if said := r.json(t)["error"].(map[string]any)["message"]; said != want {
			t.Errorf("%s on a session token: %v, want %s", grant, said, want)
		}
	}
	for _, old := range []string{"send", "exec", "sandbox"} {
		r := mint(map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{old}})
		e.want(r, 400, "invalid_request")
		if field := r.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"]; field != "grants" {
			t.Errorf("the grant %q: field %v", old, field)
		}
	}
	for _, ttl := range []int{59, 86401} {
		e.want(mint(map[string]any{"ttlSeconds": ttl, "author": author}), 400, "invalid_request")
	}
	for _, ttl := range []int{60, 86400} {
		e.want(mint(map[string]any{"ttlSeconds": ttl, "author": author}), 200, "")
	}

	for grant, action := range map[string]authz.Action{
		"sessions:send": authz.AgentsSend, "sessions:manage": authz.AgentsSend, "files:read": authz.AgentsFilesRead,
		"files:write": authz.AgentsFilesWrite, "terminal": authz.AgentsSandbox,
	} {
		e.plugin.set(func(r authz.Request) (bool, error) { return r.Action != action, nil })
		e.want(mint(map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{grant}}), 403, "forbidden")
		e.plugin.set(allowOnly(authz.AgentsRead, action))
		e.want(mint(map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{grant}}), 200, "")
	}
	e.plugin.set(allowOnly(authz.AgentsSend))
	e.want(mint(map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"sessions:send"}}), 404, "not_found")
}
