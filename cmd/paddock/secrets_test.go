// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"strings"
	"testing"
)

func TestSecretCommands(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("PUT /v1/agents/agt_1/secrets/TOKEN", 200, `{"name":"TOKEN","setAt":"2026-11-19T08:15:30.123Z"}`)
	f.on("GET /v1/agents/agt_1/secrets", 200, `{"data":[{"name":"TOKEN","setAt":"2026-11-19T08:15:30.123Z","hosts":null}],"nextCursor":null}`)
	if r := runWith(t, runOpts{terminal: true}, "agents", "secrets", "set", "agt_1", "TOKEN"); r.code != 2 || len(f.requests()) != 0 {
		t.Fatalf("terminal: %+v", r)
	}
	r := runWith(t, runOpts{stdin: "s3cret\n"}, "agents", "secrets", "set", "agt_1", "TOKEN")
	if r.code != 0 || f.requests()[0].body != `{"value":"s3cret"}` || strings.Contains(r.stdout, "s3cret") {
		t.Fatalf("set: %+v %+v", r, f.requests())
	}
	if r := run(t, "agents", "secrets", "list", "agt_1"); r.code != 0 || !strings.HasPrefix(r.stdout, "NAME   HOSTS  SET\nTOKEN  -      ") {
		t.Fatalf("list: %+v", r)
	}
	f.on("PUT /v1/agents/agt_1/secrets/GH", 200, `{"name":"GH","setAt":"2026-11-19T08:15:30.123Z","hosts":[{"host":"github.com","auth":"basic","username":"x"}]}`)
	r = runWith(t, runOpts{stdin: "ghp"}, "agents", "secrets", "set", "agt_1", "GH", "--host", "api.github.com", "--host", "github.com::basic:x")
	if b := f.requests()[len(f.requests())-1].body; r.code != 0 || b != `{"value":"ghp","hosts":[{"host":"api.github.com"},{"host":"github.com","auth":"basic","username":"x"}]}` ||
		!strings.Contains(r.stdout, "GH    github.com") {
		t.Fatalf("set with hosts: %+v %s", r, b)
	}
	f.on("DELETE /v1/agents/agt_1/secrets/TOKEN", 204, "")
	if r := run(t, "agents", "secrets", "delete", "agt_1", "TOKEN"); r.code != 0 {
		t.Fatalf("delete: %+v", r)
	}
	f.on("DELETE /v1/agents/agt_1/secrets/NONE", 404, `{"error":{"code":"not_found","reason":null,"message":"no secret NONE","retryable":false,"details":{}}}`)
	if r := run(t, "agents", "secrets", "delete", "agt_1", "NONE"); r.code != 1 || !strings.Contains(r.stderr, "no secret NONE") {
		t.Fatalf("delete one the agent does not have: %+v", r)
	}
	if r := run(t, "templates", "secrets", "list", "repo-explainer"); r.code != 2 {
		t.Fatalf("templates secrets: %+v", r)
	}
}
