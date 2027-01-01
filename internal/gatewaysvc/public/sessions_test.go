// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func TestSessionLifecycle(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	r := e.do("POST", "/v1/agents/"+e.agent+"/sessions",
		`{"externalId":"thread_1","cwd":"work","systemPrompt":"Be brief.","config":{"permissionMode":"auto"},"metadata":{"title":"Login"}}`)
	e.want(r, 200, "")
	s := r.session()
	created := r.body["session"].(map[string]any)
	if !ids.Valid("ses", s) || created["harness"] != "claude-code" || created["externalId"] != "thread_1" || created["cwd"] != "work" ||
		created["deleted"] != false || r.body["created"] != true || r.body["messageId"] != nil {
		t.Fatalf("created %s", r.raw)
	}
	cfg := created["config"].(map[string]any)
	if cfg["model"] != "claude-sonnet-5-5" || cfg["permissionMode"] != "auto" {
		t.Fatalf("config %v", cfg)
	}
	if _, ok := created["systemPrompt"]; ok {
		t.Fatal("the session resource returns the system prompt")
	}
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":""}`), 400, "invalid_request")

	r = e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"thread_1","cwd":"/srv/other"}`)
	e.want(r, 200, "")
	if r.body["created"] != false || r.session() != s || r.body["session"].(map[string]any)["cwd"] != "work" {
		t.Fatalf("a create with a taken key %s", r.raw)
	}

	r = e.do("GET", "/v1/sessions/"+s, "")
	e.want(r, 200, "")
	if r.str("id") != s || r.body["live"] != nil || r.body["running"] != nil {
		t.Fatalf("get %s", r.raw)
	}
	if live := e.viewLive(s); live != nil {
		t.Fatalf("a sleeping sandbox: live %v", live)
	}

	r = e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"title":"Login bug","draft":null,"pinned":true}}`)
	e.want(r, 200, "")
	if md := r.body["metadata"].(map[string]any); md["title"] != "Login bug" || md["pinned"] != true {
		t.Fatalf("metadata %v", md)
	}
	r = e.do("PATCH", "/v1/sessions/"+s+"/config", `{"model":"claude-opus-5-5","permissionMode":null}`)
	e.want(r, 200, "")
	if cfg := r.body["merged"].(map[string]any); cfg["model"] != "claude-opus-5-5" || cfg["permissionMode"] != nil {
		t.Fatalf("config %v", cfg)
	}
	e.want(e.do("PATCH", "/v1/sessions/"+s+"/config", `{"harness":"codex"}`), 400, "invalid_request")
	e.want(e.do("PATCH", "/v1/sessions/"+s+"/config", `{"systemPrompt":"x"}`), 400, "invalid_request")
	e.want(e.do("PATCH", "/v1/sessions/"+s+"/config?resetSessions=true", `{"model":"x"}`), 400, "invalid_request")
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{},"unknown":1}`), 400, "invalid_request")
	sessions := "/v1/agents/" + e.agent + "/sessions"
	for field, own := range map[string]string{
		"permissionMode":    `"permissionMode":"full"`,
		"effort":            `"effort":"ultra"`,
		"speed":             `"speed":"slow"`,
		"mcpServers.s.kind": `"mcpServers":{"s":{"kind":"sse","url":"https://x"}}`,
		"env.A":             `"env":{"A":"${secrets.TOKEN}"}`,
		"env.B":             `"env":{"B":"Bearer ${{ secrets.TOKEN }}"}`,
		"env.HOME":          `"env":{"HOME":"/srv"}`,
		"env.MY-VAR":        `"env":{"MY-VAR":"x"}`,
		"env.BIG":           `"env":{"BIG":"` + strings.Repeat("x", 16<<10+1) + `"}`,
	} {
		for _, c := range []struct{ method, path, body, field string }{
			{"PATCH", "/v1/sessions/" + s + "/config", `{` + own + `}`, field},
			{"POST", sessions, `{"config":{` + own + `}}`, "config." + field},
			{"POST", sessions, `{"config":{` + own + `},"message":{"text":"Hello"}}`, "config." + field},
		} {
			r := e.do(c.method, c.path, c.body)
			e.want(r, 400, "invalid_request")
			if f := r.body["error"].(map[string]any)["details"].(map[string]any)["field"]; f != c.field {
				t.Errorf("%s %s is refused at %v: %s", c.method, own, f, r.raw)
			}
		}
	}

	var older []string
	for i := range 3 {
		r := e.do("POST", "/v1/agents/"+e.agent+"/sessions", fmt.Sprintf(`{"harness":"codex","metadata":{"n":%d}}`, i))
		e.want(r, 200, "")
		older = append([]string{r.session()}, older...)
	}
	all := append(older, s)
	var listed []string
	cursor := ""
	for {
		path := "/v1/projects/" + testProject + "/sessions?limit=3"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		r := e.do("GET", path, "")
		e.want(r, 200, "")
		for _, it := range r.list() {
			m := it.(map[string]any)
			if m["live"] != nil {
				t.Fatal("a list item has live")
			}
			listed = append(listed, m["id"].(string))
		}
		c, _ := r.body["nextCursor"].(string)
		if c == "" {
			break
		}
		cursor = c
	}
	if fmt.Sprint(listed) != fmt.Sprint(all) {
		t.Fatalf("listed %v, want newest first %v", listed, all)
	}

	r = e.do("DELETE", "/v1/sessions/"+s, "")
	if r.status != 204 || len(r.raw) != 0 {
		t.Fatalf("delete = %d %s", r.status, r.raw)
	}
	r = e.do("GET", "/v1/sessions/"+s, "")
	e.want(r, 200, "")
	if r.body["deleted"] != true {
		t.Fatalf("a deleted session reads %s", r.raw)
	}
	if r := e.do("GET", "/v1/projects/"+testProject+"/sessions", ""); len(r.list()) != 3 {
		t.Fatalf("the list after a delete has %d", len(r.list()))
	}
	e.want(e.do("DELETE", "/v1/sessions/"+s, ""), 404, "not_found")
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":1}}`), 404, "not_found")
	e.want(e.do("GET", "/v1/sessions/"+ids.New("ses"), ""), 404, "not_found")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"thread_1"}`), 200, "")
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions?limit=500", ""), 400, "invalid_request")
}

func TestSessionCwdWithAndWithoutAFirstMessage(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	path := "/v1/agents/" + e.agent + "/sessions"
	for _, message := range []string{``, `,"message":{"text":"hi"}`} {
		for _, cwd := range []string{"repo", "/srv/repo"} {
			r := e.do("POST", path, `{"cwd":"`+cwd+`"`+message+`}`)
			e.want(r, 200, "")
			if r.body["created"] != true || r.body["session"].(map[string]any)["cwd"] != cwd || ids.Valid("msg", r.str("messageId")) != (message != "") {
				t.Fatalf("create with cwd %q and %q: %s", cwd, message, r.raw)
			}
			got := e.do("GET", "/v1/sessions/"+r.session(), "")
			e.want(got, 200, "")
			if got.str("cwd") != cwd {
				t.Fatalf("stored cwd = %q, want %q", got.str("cwd"), cwd)
			}
		}
		if message == "" {
			if _, wakes, _ := e.rt.snapshot(); wakes != 0 || e.life.woken() != 0 {
				t.Fatal("creating an empty session contacted the sandbox")
			}
		}
		r := e.do("POST", path, `{"cwd":"a\u0000b"`+message+`}`)
		e.want(r, 400, "invalid_request")
		if r.body["error"].(map[string]any)["details"].(map[string]any)["field"] != "cwd" {
			t.Fatalf("invalid cwd: %s", r.raw)
		}
	}
}

func TestBareAgentSessionNeedsAHarness(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	r := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`)
	e.want(r, 400, "invalid_request")
	if r.body["error"].(map[string]any)["details"].(map[string]any)["field"] != "harness" {
		t.Fatalf("details %s", r.raw)
	}
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"harness":"pi"}`), 200, "")
	r = e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"harness":"native","config":{"model":"gpt-5.5","permissionMode":"bypass"}}`)
	e.want(r, 200, "")
	if r.body["session"].(map[string]any)["harness"] != "native" {
		t.Fatalf("native session: %s", r.raw)
	}
}

func TestSessionMetadataTooLarge(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	big := fmt.Sprintf(`{"blob":%q}`, strings.Repeat("x", control.MaxMetadataBytes))
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"metadata":`+big+`}`), 413, "payload_too_large")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"metadata":`+big+`,"message":{"messageId":"`+ids.New("msg")+`","text":"hi"}}`), 413, "payload_too_large")
	body := e.message("agents/"+e.agent, ids.New("msg"), "Look", `"metadata":`+big+`,`, part{"a.txt", "text/plain", []byte("a")})
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", body), 413, "payload_too_large")
	full := fmt.Sprintf(`{"blob":%q}`, strings.Repeat("x", control.MaxMetadataBytes-11))
	r := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"metadata":`+full+`}`)
	e.want(r, 200, "")
	e.want(e.do("PATCH", "/v1/sessions/"+r.session(), `{"metadata":`+big+`}`), 413, "payload_too_large")
}
