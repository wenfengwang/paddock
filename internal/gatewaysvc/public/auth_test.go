// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func noAuth(r *http.Request) { r.Header.Del("Authorization") }

func TestCredentials(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	other := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	sessions := "/v1/projects/" + testProject + "/sessions"

	for _, c := range []struct {
		r      resp
		reason any
	}{
		{e.do("GET", sessions, "", noAuth), "missing"},
		{e.do("GET", sessions, "", header("Authorization", "Basic abc")), "malformed"},
		{e.do("GET", sessions, "", bearer("pdk_sk_unknown")), nil},
		{e.do("GET", "/v1/sessions/"+s, "", bearer("nonsense")), nil},
	} {
		e.want(c.r, 401, "unauthenticated")
		if er := c.r.body["error"].(map[string]any); er["reason"] != c.reason || er["retryable"] != false {
			t.Errorf("want reason %v: %s", c.reason, c.r.raw)
		}
	}
	e.want(e.do("GET", "/v1/sessions/"+ids.New("ses"), "", noAuth), 401, "unauthenticated")
	e.api.mu.Lock()
	e.api.calls = nil
	e.api.mu.Unlock()
	known := e.token("", nil, e.clock.Now().Add(3600e9))
	for _, cred := range []string{"pdk_st_" + known, strings.TrimPrefix(known, "pdk_at_"), known, "secret with spaces inside"} {
		e.do("GET", sessions, "", bearer(cred))
	}
	e.api.mu.Lock()
	var passed []string
	for _, c := range e.api.calls {
		passed = append(passed, c.GetAuthorization())
	}
	e.api.calls = nil
	e.api.mu.Unlock()
	want := []string{"Bearer pdk_st_" + known, "Bearer " + strings.TrimPrefix(known, "pdk_at_"), "Bearer " + known, "Bearer secret with spaces inside"}
	if !slices.Equal(passed, want) {
		t.Fatalf("the gateway passed %q, want every bearer as it was sent", passed)
	}
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions?agent="+ids.New("agt"), ""), 404, "not_found")

	reader := e.token("", nil, e.clock.Now().Add(3600e9))
	for _, path := range []string{"/v1/agents/" + e.agent + "/sessions", "/v1/sessions/" + s} {
		e.want(e.do("GET", path, "", bearer(reader)), 200, "")
	}
	e.want(e.do("GET", sessions, "", bearer(reader)), 403, "forbidden")
	e.want(e.do("GET", sessions+"?agent="+e.agent, "", bearer(reader)), 403, "forbidden")
	e.want(e.do("GET", "/v1/projects/nope/sessions", "", bearer(reader)), 403, "forbidden")
	e.want(e.do("GET", "/v1/projects/nope/sessions?agent=nope", "", bearer(reader)), 403, "forbidden")
	e.want(e.do("GET", "/v1/projects/nope/sessions?agent=bad", "", bearer(reader)), 403, "forbidden")
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/events", "", bearer(reader)), 403, "forbidden")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`, bearer(reader)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{}`, bearer(reader)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{"threadId":"thr-a"}}`, bearer(reader)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{"taskId":"bg1"}}`, bearer(reader)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+s+"/compact", `{}`, bearer(reader)), 403, "forbidden")
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":1}}`, bearer(reader)), 403, "forbidden")

	sender := e.token("", []string{"sessions:send"}, e.clock.Now().Add(3600e9))
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":1}}`, bearer(sender)), 403, "forbidden")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`, bearer(sender)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"text":"hi"}}`, bearer(sender)), 200, "")
	manager := e.token("", []string{"sessions:manage"}, e.clock.Now().Add(3600e9))
	r := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":1}}`, bearer(manager))
	e.want(r, 200, "")
	last := e.events()[len(e.events())-1]
	if storetest.JSON(last.Actor) != `{"kind":"user","id":"usr_9","name":"browser"}` {
		t.Fatalf("a token's write is recorded as %s", last.Actor)
	}
	r = e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":2}}`, bearer(manager), header("Paddock-Author", `{"id":"usr_2","name":"x"}`))
	e.want(r, 400, "invalid_request")
	if f := r.body["error"].(map[string]any)["details"].(map[string]any)["field"]; f != "Paddock-Author" {
		t.Fatalf("a token's request with Paddock-Author: field %v", f)
	}
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":2},"author":{"id":"usr_2"}}`, bearer(manager)), 400, "invalid_request")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`, bearer(manager)), 200, "")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{}`, bearer(manager)), 200, "")

	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":3}}`, header("Paddock-Author", `{"id":"usr_2","name":"Ada"}`)), 200, "")
	if last := e.events()[len(e.events())-1]; storetest.JSON(last.Actor) != `{"kind":"user","id":"usr_2","name":"Ada"}` {
		t.Fatalf("a deployment credential's write for an author is recorded as %s", last.Actor)
	}
	for _, bad := range []string{"usr_2", `{"kind":"service","id":"x"}`, `{"id":""}`, `{"id":"x"} {}`} {
		e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":4}}`, header("Paddock-Author", bad)), 400, "invalid_request")
	}
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":4}}`, bearer("pdk_sk_unknown"), header("Paddock-Author", "usr_2")), 401, "unauthenticated")
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":4}}`, noAuth, header("Paddock-Author", "usr_2")), 401, "unauthenticated")
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":5}}`), 200, "")
	if last := e.events()[len(e.events())-1]; storetest.JSON(last.Actor) != `{"kind":"service","id":"idn_1","name":"backend"}` {
		t.Fatalf("a deployment credential's write is recorded as %s", last.Actor)
	}

	narrowed := e.token(s, []string{"sessions:manage"}, e.clock.Now().Add(3600e9))
	e.want(e.do("GET", "/v1/sessions/"+s, "", bearer(narrowed)), 200, "")
	e.want(e.do("GET", "/v1/sessions/"+other, "", bearer(narrowed)), 404, "not_found")
	e.want(e.do("POST", "/v1/sessions/"+other+"/stop", `{}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+other+"/stop", `{"target":{"threadId":"thr-a"}}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{"threadId":"thr-a"}}`, bearer(narrowed)), 200, "")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{"taskId":"bg1"}}`, bearer(narrowed)), 200, "")
	e.want(e.do("POST", "/v1/sessions/"+other+"/compact", `{}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("PATCH", "/v1/sessions/"+other, `{"metadata":{"a":1}}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":6}}`, bearer(narrowed)), 200, "")
	e.want(e.do("PATCH", "/v1/sessions/"+other+"/config", `{"model":"x"}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("PATCH", "/v1/sessions/"+other+"/config", `{"mcpServers":{"x":null}}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("PATCH", "/v1/sessions/"+other+"/config", `{"mcpServers":{"x":{"enabled":false}}}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("GET", "/v1/sessions/"+other+"/config", "", bearer(narrowed)), 404, "not_found")
	if r := e.do("GET", "/v1/agents/"+e.agent+"/sessions", "", bearer(narrowed)); len(r.list()) != 1 || r.list()[0].(map[string]any)["id"] != s {
		t.Fatalf("a narrowed token lists %s", r.raw)
	}
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"message":{"text":"hi"}}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"text":"hi"}}`, bearer(narrowed)), 200, "")
	e.want(e.do("POST", "/v1/sessions/"+other+"/messages", `{"message":{"text":"hi"}}`, bearer(narrowed)), 403, "forbidden")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/messages", `{"session":{"id":"`+s+`"},"message":{"text":"hi"}}`), 404, "not_found")
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/events?session="+s, "", bearer(narrowed)), 403, "forbidden")

	e.want(e.do("DELETE", "/v1/sessions/"+s, "", bearer(sender)), 403, "forbidden")
	e.want(e.do("DELETE", "/v1/sessions/"+other, "", bearer(narrowed)), 403, "forbidden")
	if r := e.do("GET", "/v1/sessions/"+s, ""); r.body["deleted"] != false {
		t.Fatalf("a token without sessions:manage deleted the session: %s", r.raw)
	}

	e.createAgentAs(ids.New("agt"))
	foreign := e.token("", []string{"sessions:send", "sessions:manage"}, e.clock.Now().Add(3600e9))
	e.want(e.do("GET", "/v1/sessions/"+s, "", bearer(foreign)), 404, "not_found")
	e.want(e.do("DELETE", "/v1/sessions/"+s, "", bearer(foreign)), 404, "not_found")
	e.want(e.do("DELETE", "/v1/sessions/"+s, "", bearer(narrowed)), 204, "")
	if r := e.do("GET", "/v1/sessions/"+s, ""); r.body["deleted"] != true {
		t.Fatalf("a narrowed sessions:manage token's delete left the session: %s", r.raw)
	}
}

func (e *env) createAgentAs(id string) {
	e.t.Helper()
	e.agent = id
	e.createAgent(true)
}

func TestPluginRequests(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	asked := func() (r *svcv1.AuthorizeRequest, action, author string) {
		e.api.mu.Lock()
		defer e.api.mu.Unlock()
		r = e.api.calls[len(e.api.calls)-1]
		c, err := route.Asked(r.GetRoute(), route.Target{})
		if err != nil {
			t.Fatal(err)
		}
		by, _ := authn.Author(http.Header{authn.AuthorHeader: r.GetAuthor()})
		return r, c.Options().GetAction(), by.GetId()
	}
	for _, c := range []struct {
		method, path, body, action, author string
	}{
		{"PATCH", "/v1/sessions/" + s, `{"metadata":{"a":1}}`, "agents.send", "usr_2"},
		{"PATCH", "/v1/sessions/" + s, `{"metadata":{"a":2}}`, "agents.send", ""},
		{"POST", "/v1/sessions/" + s + "/messages", `{"message":{"text":"hi"}}`, "agents.send", "usr_3"},
		{"POST", "/v1/agents/" + e.agent + "/sessions", `{}`, "agents.send", "usr_4"},
		{"POST", "/v1/sessions/" + s + "/stop", `{}`, "agents.send", "usr_5"},
		{"GET", "/v1/sessions/" + s, "", "agents.read", ""},
	} {
		var opts []opt
		if c.author != "" {
			opts = append(opts, header("Paddock-Author", `{"id":"`+c.author+`"}`))
		}
		e.want(e.do(c.method, c.path, c.body, opts...), 200, "")
		r, action, author := asked()
		if r.GetAuthorization() != "Bearer "+key || r.GetAgentId() != e.agent || action != c.action || author != c.author {
			t.Errorf("%s %s asked %+v, want action %s and author %q", c.method, c.path, r, c.action, c.author)
		}
	}
	e.want(e.do("DELETE", "/v1/sessions/"+s, "", header("Paddock-Author", `{"id":"usr_6","name":"Fay"}`)), 204, "")
	if r, action, author := asked(); action != "agents.send" || author != "usr_6" {
		t.Errorf("DELETE /sessions asked %+v, want agents.send and the author usr_6", r)
	}
	if last := e.events()[len(e.events())-1]; storetest.JSON(last.Actor) != `{"kind":"user","id":"usr_6","name":"Fay"}` {
		t.Errorf("a DELETE for an author is recorded as %s", last.Actor)
	}
	s = e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	for _, c := range []struct {
		answer error
		status int
		error  string
	}{
		{apierror.Forbidden("the credential may not perform agents.send here"), 403, "forbidden"},
		{apierror.AuthorizationUnavailable(), 503, "unavailable"},
		{status.Error(codes.Unavailable, "no connection to the api"), 503, "unavailable"},
		{apierror.Unauthenticated(""), 401, "unauthenticated"},
	} {
		e.api.mu.Lock()
		e.api.answer = c.answer
		e.api.mu.Unlock()
		head := e.head()
		r := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":3}}`)
		e.want(r, c.status, c.error)
		if c.status == 503 && r.body["error"].(map[string]any)["reason"] != "authorization" {
			t.Errorf("a plugin error: %s", r.raw)
		}
		if e.head() != head {
			t.Errorf("a refused write wrote %d events", e.head()-head)
		}
	}
}
