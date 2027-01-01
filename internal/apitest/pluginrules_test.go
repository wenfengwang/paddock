// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func (e *env) lastActor(agent string) map[string]any {
	e.t.Helper()
	events, _, err := e.store.Log(agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	events = slices.DeleteFunc(events, func(ev *corev1.Event) bool { return strings.HasPrefix(ev.Type, "agent.commit.") })
	var a map[string]any
	if err := json.Unmarshal([]byte(storetest.JSON(events[len(events)-1].Actor)), &a); err != nil {
		e.t.Fatal(err)
	}
	return a
}

func TestCredentialRouting(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	tok := e.token(agent, map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"sessions:send"}})
	paths := []string{"/v1/projects/" + e.project + "/templates", "/v1/agents/" + agent, "/v1/projects/" + e.project + "/sessions?agent=" + agent}
	sent := []string{"pdk_sk_" + strings.Repeat("a", 40), "pdk_st_x.y.z", "eyJ.eyJ.sig", "a credential with spaces", tok[len("pdk_at_"):]}
	e.plugin.takeAuthenticated()
	for _, path := range paths {
		for _, cred := range sent {
			e.want(e.do(call{method: "GET", path: path, cred: cred}), 401, "unauthenticated")
		}
		if got := e.plugin.takeAuthenticated(); !slices.Equal(got, sent) {
			t.Errorf("GET %s: the plugin saw %q, want every credential as it was sent", path, got)
		}
		if r := e.do(call{method: "GET", path: path, cred: sent[0]}); r.json(t)["error"].(map[string]any)["reason"] != nil {
			t.Errorf("GET %s: a refused credential names a reason: %s", path, r.body)
		}
		e.plugin.takeAuthenticated()
		e.try("GET", path, nil, tok)
		e.want(e.do(call{method: "GET", path: path, cred: "-"}), 401, "unauthenticated")
		if got := e.plugin.takeAuthenticated(); len(got) != 0 {
			t.Errorf("GET %s: a client token and no credential reached the plugin: %q", path, got)
		}
	}
}

func TestNothingIsCached(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	cred := e.newCredential(e.project)
	paths := []string{"/v1/projects/" + e.project + "/templates", "/v1/agents/" + agent, "/v1/projects/" + e.project + "/sessions?agent=" + agent}
	e.plugin.takeAuthenticated()
	for range 3 {
		for _, path := range paths {
			e.want(e.do(call{method: "GET", path: path, cred: cred}), 200, "")
		}
	}
	if got := e.plugin.takeAuthenticated(); len(got) != 3*len(paths) {
		t.Fatalf("Authenticate was called %d times for %d requests", len(got), 3*len(paths))
	}

	e.plugin.set(func(r authz.Request) (bool, error) { return r.Action == authz.AgentsRead && r.Agent != "", nil })
	e.want(e.do(call{method: "GET", path: paths[1], cred: cred}), 200, "")
	e.want(e.do(call{method: "GET", path: paths[0], cred: cred}), 403, "forbidden")
	e.plugin.set(func(r authz.Request) (bool, error) { return r.Action != authz.AgentsRead, nil })
	e.want(e.do(call{method: "GET", path: paths[2], cred: cred}), 404, "not_found")
	e.plugin.set(nil)

	e.plugin.revoke(cred)
	for _, path := range paths {
		e.want(e.do(call{method: "GET", path: path, cred: cred}), 401, "unauthenticated")
	}
	e.want(e.do(call{method: "GET", path: "/v1/projects", cred: cred}), 401, "unauthenticated")
}

func TestRevocationRefusesTheReconnectOfAWatch(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	s := e.session(agent)
	cred := e.newCredential(e.project)
	watch := "/v1/sessions/" + s + "/watch"
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", e.srv.URL+watch, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+cred)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("watch: status %d", resp.StatusCode)
	}
	events := make(chan string)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if name, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				select {
				case events <- name:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	next := func() string {
		t.Helper()
		select {
		case name, ok := <-events:
			if !ok {
				t.Fatal("the watch closed")
			}
			return name
		case <-time.After(wait):
			t.Fatal("no frame")
			return ""
		}
	}
	for next() != "synced" {
	}

	e.plugin.revoke(cred)
	e.want(e.do(call{method: "PATCH", path: "/v1/sessions/" + s, body: map[string]any{"metadata": map[string]any{"k": "v"}}}), 200, "")
	for next() != "session" {
	}
	e.want(e.do(call{method: "GET", path: watch, cred: cred}), 401, "unauthenticated")
}

func TestPluginErrors(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	unavailable := func(c call) {
		t.Helper()
		r := e.do(c)
		e.want(r, 503, "unavailable")
		if er, _ := r.json(t)["error"].(map[string]any); er["reason"] != "authorization" {
			t.Errorf("%s %s: error %v", c.method, c.path, er)
		}
	}
	writes := []call{
		{method: "POST", path: "/v1/projects/" + e.project + "/agents", body: map[string]any{}},
		{method: "POST", path: "/v1/projects", body: map[string]any{"name": "x"}},
		{method: "PATCH", path: "/v1/agents/" + agent, body: map[string]any{"metadata": map[string]any{"k": "v"}}},
		{method: "POST", path: "/v1/agents/" + agent + "/sessions", body: map[string]any{"harness": "claude-code"}},
	}
	before := []int{e.count(`SELECT count(*) FROM api_agent_registry`), e.count(`SELECT count(*) FROM api_projects`), e.count(`SELECT count(*) FROM gw_events`)}
	for _, auth := range []func(string) (authz.Identity, error){
		func(string) (authz.Identity, error) { return authz.Identity{}, errors.New("the key store is down") },
		func(string) (authz.Identity, error) { return authz.Identity{Name: "no id"}, nil },
		func(string) (authz.Identity, error) { return authz.Identity{ID: strings.Repeat("i", 256)}, nil },
		func(string) (authz.Identity, error) {
			return authz.Identity{ID: "idn_1", Name: strings.Repeat("n", 201)}, nil
		},
	} {
		e.plugin.setAuthenticate(auth)
		for _, c := range append(writes, call{method: "GET", path: "/v1/projects"}, call{method: "GET", path: "/v1/projects/" + e.project + "/sessions?agent=" + agent}) {
			unavailable(c)
		}
	}
	e.plugin.setAuthenticate(nil)
	e.plugin.set(func(authz.Request) (bool, error) { return false, errors.New("the policy store is down") })
	for _, c := range writes {
		unavailable(c)
	}
	e.plugin.set(nil)
	e.plugin.setProjects(func(authz.Identity) (authz.Projects, error) { return authz.Projects{}, errors.New("down") })
	unavailable(call{method: "GET", path: "/v1/projects"})
	unavailable(call{method: "GET", path: "/v1/projects/" + e.project})
	e.plugin.setProjects(nil)
	after := []int{e.count(`SELECT count(*) FROM api_agent_registry`), e.count(`SELECT count(*) FROM api_projects`), e.count(`SELECT count(*) FROM gw_events`)}
	if !slices.Equal(before, after) {
		t.Fatalf("requests the plugin failed wrote: %v, then %v", before, after)
	}
}

func TestActorAndAuthor(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	id := e.identityOf(e.cred)
	if a := e.lastActor(agent); a["kind"] != "service" || a["id"] != id.ID || a["name"] != "ci" {
		t.Fatalf("the agent's creation is recorded as %v", a)
	}
	session := e.session(agent)
	if a := e.lastActor(agent); a["kind"] != "service" || a["id"] != id.ID {
		t.Fatalf("a session's creation through the gateway is recorded as %v", a)
	}

	ada := map[string]string{"Paddock-Author": `{"id":"usr_ada","name":"Ada"}`}
	for _, c := range []call{
		{method: "PATCH", path: "/v1/agents/" + agent, body: map[string]any{"metadata": map[string]any{"k": "1"}}, headers: ada},
		{method: "PATCH", path: "/v1/sessions/" + session, body: map[string]any{"metadata": map[string]any{"k": "1"}}, headers: ada},
	} {
		e.plugin.take()
		e.want(e.do(c), 200, "")
		seen, _ := e.plugin.take()
		if len(seen) == 0 {
			t.Fatalf("%s %s asked nothing", c.method, c.path)
		}
		for _, r := range seen {
			if r.Author != "usr_ada" || r.Identity != id {
				t.Errorf("%s %s asked %+v, want the author usr_ada", c.method, c.path, r)
			}
		}
		if a := e.lastActor(agent); a["kind"] != "user" || a["id"] != "usr_ada" || a["name"] != "Ada" {
			t.Errorf("%s %s is recorded as %v", c.method, c.path, a)
		}
	}

	e.plugin.set(func(r authz.Request) (bool, error) { return r.Author == "" || r.Action == authz.AgentsRead, nil })
	head := e.count(`SELECT count(*) FROM gw_events WHERE agent_id = $1`, agent)
	e.want(e.do(call{method: "PATCH", path: "/v1/agents/" + agent, body: map[string]any{"metadata": map[string]any{"k": "2"}}, headers: ada}), 403, "forbidden")
	e.want(e.do(call{method: "PATCH", path: "/v1/sessions/" + session, body: map[string]any{"metadata": map[string]any{"k": "2"}}, headers: ada}), 403, "forbidden")
	e.want(e.do(call{method: "POST", path: "/v1/projects", body: map[string]any{"name": "x"}, headers: ada}), 403, "forbidden")
	e.want(e.do(call{method: "DELETE", path: "/v1/sessions/" + session, headers: ada}), 403, "forbidden")
	if n := e.count(`SELECT count(*) FROM gw_events WHERE agent_id = $1`, agent); n != head {
		t.Fatalf("a write the plugin refused for its author wrote %d events", n-head)
	}
	e.want(e.do(call{method: "PATCH", path: "/v1/agents/" + agent, body: map[string]any{"metadata": map[string]any{"k": "3"}}}), 200, "")

	e.plugin.set(nil)
	e.plugin.take()
	e.want(e.do(call{method: "DELETE", path: "/v1/sessions/" + session, headers: ada}), 204, "")
	seen, _ := e.plugin.take()
	if len(seen) == 0 {
		t.Fatal("DELETE /sessions asked nothing")
	}
	for _, r := range seen {
		if r.Author != "usr_ada" {
			t.Errorf("DELETE /sessions asked %+v, want the author usr_ada", r)
		}
	}
	if a := e.lastActor(agent); a["kind"] != "user" || a["id"] != "usr_ada" {
		t.Errorf("DELETE /sessions is recorded as %v", a)
	}
}

func TestScopeIsThePlugins(t *testing.T) {
	e := newEnv(t)
	other := e.newProject()
	cred := e.newCredential(e.project)
	e.want(e.do(call{method: "GET", path: "/v1/projects/" + e.project + "/agents", cred: cred}), 200, "")
	e.want(e.do(call{method: "GET", path: "/v1/projects/" + other + "/agents", cred: cred}), 403, "forbidden")
	e.want(e.do(call{method: "GET", path: "/v1/projects/" + other, cred: cred}), 403, "forbidden")
	if got := names(t, e.do(call{method: "GET", path: "/v1/projects", cred: cred}), "id"); !slices.Equal(got, []string{e.project}) {
		t.Fatalf("GET /projects = %v, want only %s", got, e.project)
	}
}

func TestAHostedStylePlugin(t *testing.T) {
	e := newEnv(t)
	org := map[string]bool{e.project: true}
	orgCred, oneCred := "hosted-org-key", "hosted-project-key"
	orgID, oneID := authz.Identity{ID: "key_org", Name: "org key"}, authz.Identity{ID: "key_one", Name: "project key"}
	e.plugin.add(orgCred, orgID, "")
	e.plugin.add(oneCred, oneID, "")
	e.plugin.set(func(r authz.Request) (bool, error) {
		switch r.Identity {
		case orgID:
			if r.Action == authz.ProjectsCreate {
				org[r.Project] = true
				return true, nil
			}
			return org[r.Project], nil
		case oneID:
			return r.Project == e.project && r.Action != authz.ProjectsCreate, nil
		}
		return false, nil
	})
	e.plugin.setProjects(func(id authz.Identity) (authz.Projects, error) {
		if id == oneID {
			return authz.Projects{IDs: []string{e.project}}, nil
		}
		var out []string
		for p := range org {
			out = append(out, p)
		}
		return authz.Projects{IDs: out}, nil
	})

	r := e.do(call{method: "POST", path: "/v1/projects", cred: orgCred, body: map[string]any{"name": "new"}})
	e.want(r, 200, "")
	created := r.json(t)["id"].(string)
	if got := names(t, e.do(call{method: "GET", path: "/v1/projects", cred: orgCred}), "id"); !slices.Contains(got, created) {
		t.Fatalf("the org key does not list its new project: %v", got)
	}
	e.want(e.do(call{method: "POST", path: "/v1/projects", cred: oneCred, body: map[string]any{"name": "nope"}}), 403, "forbidden")
	e.want(e.do(call{method: "GET", path: "/v1/projects/" + created, cred: oneCred}), 403, "forbidden")

	e.want(e.do(call{method: "DELETE", path: "/v1/projects/" + created, cred: orgCred}), 204, "")
	if got := names(t, e.do(call{method: "GET", path: "/v1/projects", cred: orgCred}), "id"); slices.Contains(got, created) {
		t.Fatalf("a deleted project is still listed: %v", got)
	}
	e.plugin.revoke(orgCred)
	e.want(e.do(call{method: "GET", path: "/v1/projects", cred: orgCred}), 401, "unauthenticated")
	e.want(e.do(call{method: "GET", path: "/v1/projects/" + e.project + "/agents", cred: oneCred}), 200, "")
}

func TestNoKeyRoutes(t *testing.T) {
	e := newEnv(t)
	for _, c := range []call{
		{method: "GET", path: "/v1/api-keys"},
		{method: "POST", path: "/v1/api-keys", body: map[string]any{"name": "x"}},
		{method: "DELETE", path: "/v1/api-keys/" + ids.New("key")},
	} {
		e.want(e.do(c), 404, "not_found")
	}
	if n := e.count(`SELECT count(*) FROM pg_tables WHERE tablename = 'api_keys'`); n != 0 {
		t.Fatal("the api's schema has an api_keys table")
	}
}
