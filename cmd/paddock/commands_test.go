// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	sessionJSON = `{"id":"ses_1","agentId":"agt_1","externalId":"thread_1","harness":"claude-code","cwd":null,"metadata":{},"config":{},` +
		`"createdAt":"2026-11-19T08:16:00.000Z","deleted":false}`
	receiptJSON = `{"messageId":"msg_1","sessionId":"ses_1"}`
	eventJSON   = `{"id":"evt_%d","seq":%d,"type":"message.queued","agentId":"agt_1","sessionId":"ses_1","threadId":null,"turnId":null,` +
		`"actor":{"kind":"service","id":"key_1","name":"ci"},"cause":null,"occurredAt":"2026-11-19T08:16:00.000Z","recordedAt":"2026-11-19T08:16:00.000Z",` +
		`"data":{"message":{"id":"msg_%d","kind":"user.text","text":"hello %d","replyTo":null,"metadata":{}}}}`
)

func decodeBody(t *testing.T, r recorded) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("body %q: %v", r.body, err)
	}
	return m
}

func TestAgentCommands(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("POST /v1/projects/prj_test/agents", 200, agentJSON)
	t.Setenv("MY_HOOK", "h1")
	r := run(t, "agents", "create", "--template", "repo-explainer", "--id", "agt_01jd7b3kq2v8w5x0m4n6p9r3t1", "--metadata", "team=t", "--metadata", "n=3",
		"--secret", "TOKEN=t1", "--secret-from-env", "HOOK=MY_HOOK")
	got := f.requests()
	if r.code != 0 || !strings.Contains(r.stdout, "repo-explainer@1") || !strings.Contains(r.stdout, "sleeping") {
		t.Fatalf("create: %+v", r)
	}
	body := decodeBody(t, got[0])
	if body["template"] != "repo-explainer" || body["id"] != "agt_01jd7b3kq2v8w5x0m4n6p9r3t1" || fmt.Sprint(body["metadata"]) != "map[n:3 team:t]" ||
		fmt.Sprint(body["secrets"]) != "map[HOOK:map[value:h1] TOKEN:map[value:t1]]" {
		t.Fatalf("create body %s", got[0].body)
	}
	if r := run(t, "agents", "create"); r.code != 0 {
		t.Fatalf("bare: %+v", r)
	}
	if b := decodeBody(t, f.requests()[1]); b["template"] != nil || b["selfEdit"] != nil {
		t.Fatalf("bare body %s", f.requests()[1].body)
	}
	r = run(t, "agents", "create", "--secret", "GH=ghp", "--secret-host", "GH=api.github.com", "--secret-host", "GH=github.com::basic:x-access-token",
		"--idle-sleep", "600", "--sandbox-provider", "sbp_1", "--self-edit", "false")
	b := decodeBody(t, f.requests()[len(f.requests())-1])
	if r.code != 0 || fmt.Sprint(b["secrets"]) != "map[GH:map[hosts:[map[host:api.github.com] map[auth:basic host:github.com username:x-access-token]] value:ghp]]" ||
		b["idleSleepSeconds"] != 600.0 || b["sandboxProvider"] != "sbp_1" || b["selfEdit"] != false {
		t.Fatalf("create with hosts: %+v %v", r, b)
	}

	f.on("GET /v1/projects/prj_test/agents", 200, `{"data":[`+agentJSON+`],"nextCursor":null}`)
	if r := run(t, "agents", "list"); r.code != 0 || !strings.Contains(r.stdout, "agt_01jd7b3kq2v8w5x0m4n6p9r3t1  repo-explainer@1  sleeping  2026-11-19 16:16:00 +08:00") {
		t.Fatalf("list: %+v", r)
	}
	f.on("PATCH /v1/agents/agt_1", 200, agentJSON)
	if r := run(t, "agents", "metadata", "set", "agt_1", "team=", "owner=ada"); r.code != 0 {
		t.Fatalf("metadata: %+v", r)
	}
	if b := f.requests()[len(f.requests())-1].body; !strings.Contains(b, `"team":null`) || !strings.Contains(b, `"owner":"ada"`) {
		t.Fatalf("metadata body %s", b)
	}
	f.on("PATCH /v1/agents/agt_1", 200, strings.Replace(agentJSON, `"idleSleepSeconds":null`, `"idleSleepSeconds":400`, 1))
	if r := run(t, "agents", "update", "agt_1", "--idle-sleep", "400", "--sandbox-provider", "sbp_1"); r.code != 0 {
		t.Fatalf("update: %+v", r)
	}
	if b := f.requests()[len(f.requests())-1].body; b != `{"sandboxProvider":"sbp_1","idleSleepSeconds":400}` {
		t.Fatalf("update body %s", b)
	}
	if r := run(t, "agents", "update", "agt_1", "--idle-sleep", "none"); r.code != 0 || f.requests()[len(f.requests())-1].body != `{"idleSleepSeconds":null}` {
		t.Fatalf("update none: %+v %s", r, f.requests()[len(f.requests())-1].body)
	}
	f.on("PATCH /v1/agents/agt_1", 200, strings.NewReplacer(`"selfEdit":true`, `"selfEdit":false`, `"latest":1`, `"latest":3`).Replace(agentJSON))
	if r := run(t, "agents", "update", "agt_1", "--self-edit", "false"); r.code != 0 || f.requests()[len(f.requests())-1].body != `{"selfEdit":false}` ||
		!regexp.MustCompile(`template:\s+repo-explainer@1 \(the latest is 3\)\ncommit:\s+63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34\nself edit:\s+false\n`).MatchString(r.stdout) {
		t.Fatalf("update self edit: %+v %s", r, f.requests()[len(f.requests())-1].body)
	}
	for _, args := range [][]string{{"agents", "update", "agt_1", "--self-edit", "maybe"}, {"agents", "create", "--self-edit", "maybe"}} {
		if r := run(t, args...); r.code != 2 || !strings.Contains(r.stderr, `--self-edit "maybe": want true or false`) {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	if r := run(t, "agents", "update", "agt_1"); r.code != 2 || !strings.Contains(r.stderr, "--sandbox-provider, --idle-sleep or --self-edit") {
		t.Fatalf("update nothing: %+v", r)
	}
	f.on("POST /v1/agents/agt_1/sandbox/recreate", 202, "")
	if r := run(t, "agents", "recreate-sandbox", "agt_1"); r.code != 0 || !strings.Contains(r.stdout, "recreating") {
		t.Fatalf("recreate: %+v", r)
	}
	f.on("DELETE /v1/agents/agt_1", 204, "")
	if r := run(t, "agents", "delete", "agt_1", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"deleted": "agt_1"`) {
		t.Fatalf("delete: %+v", r)
	}
	for _, req := range f.requests() {
		if req.method != "GET" && req.idempotencyKey == "" {
			t.Errorf("%s %s without an Idempotency-Key", req.method, req.path)
		}
	}
	if r := run(t, "agents", "get", "agt_missing"); r.code != 1 || !strings.Contains(r.stderr, "error: not_found") {
		t.Fatalf("missing: %+v", r)
	}
}

func TestSessionCommands(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("POST /v1/agents/agt_1/sessions", 200, `{"session":`+sessionJSON+`,"created":true,"messageId":null}`)
	r := run(t, "sessions", "create", "agt_1", "--harness", "codex", "--external-id", "thread_1", "--system-prompt", "Be brief.", "--metadata", "title=one")
	if r.code != 0 || !strings.Contains(r.stdout, "ses_1") || !strings.Contains(r.stdout, "thread_1") {
		t.Fatalf("create: %+v", r)
	}
	b := decodeBody(t, f.requests()[0])
	if b["harness"] != "codex" || b["externalId"] != "thread_1" || b["systemPrompt"] != "Be brief." || fmt.Sprint(b["metadata"]) != "map[title:one]" {
		t.Fatalf("create body %v", b)
	}
	tagged := strings.Replace(strings.Replace(sessionJSON, `"metadata":{}`, `"metadata":{"title":"x","ticket":"PR-42"}`, 1), `"ses_1"`, `"ses_2"`, 1)
	f.on("GET /v1/projects/prj_test/sessions", 200, `{"data":[`+sessionJSON+`,`+tagged+`],"nextCursor":null}`)
	r = run(t, "sessions", "list")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || !strings.HasPrefix(lines[0], "SESSION  METADATA                        AGENT  EXTERNAL ID  HARNESS") ||
		!strings.HasPrefix(lines[1], "ses_1    -                               agt_1  thread_1     claude-code") ||
		!strings.HasPrefix(lines[2], `ses_2    {"ticket":"PR-42","title":"x"}  agt_1  thread_1     claude-code`) {
		t.Fatalf("list: %+v", r)
	}
	if r := run(t, "sessions", "list", "--metadata", "team=a"); r.code != 2 {
		t.Fatalf("list --metadata: %+v", r)
	}
	f.on("POST /v1/agents/agt_1/sessions", 200, `{"session":`+sessionJSON+`,"created":false,"messageId":"msg_7"}`)
	r = run(t, "sessions", "create", "agt_1", "--external-id", "thread_1", "--message", "hello")
	if b := decodeBody(t, f.requests()[len(f.requests())-1]); r.code != 0 || !strings.Contains(r.stdout, "queued") || !strings.Contains(r.stdout, "msg_7") ||
		b["message"].(map[string]any)["text"] != "hello" || !strings.HasPrefix(fmt.Sprint(b["message"].(map[string]any)["messageId"]), "msg_") {
		t.Fatalf("create with message: %+v %v", r, b)
	}

	f.on("POST /v1/sessions/ses_1/messages", 200, receiptJSON)
	r = run(t, "sessions", "send", "ses_1", "Fix the login bug")
	if r.code != 0 || r.stdout != "queued msg_1 in ses_1\n" {
		t.Fatalf("send: %+v", r)
	}
	b = decodeBody(t, f.requests()[len(f.requests())-1])
	msg := b["message"].(map[string]any)
	if msg["text"] != "Fix the login bug" || !strings.HasPrefix(msg["messageId"].(string), "msg_") || b["session"] != nil {
		t.Fatalf("send body %v", b)
	}
	r = runWith(t, runOpts{stdin: "from stdin"}, "sessions", "send", "ses_1", "-")
	if b := decodeBody(t, f.requests()[len(f.requests())-1]); r.code != 0 || b["message"].(map[string]any)["text"] != "from stdin" {
		t.Fatalf("send -: %+v %v", r, b)
	}
	f.on("POST /v1/sessions/ses_1/stop", 200, receiptJSON)
	if r := run(t, "sessions", "stop", "ses_1", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"messageId": "msg_1"`) {
		t.Fatalf("stop: %+v", r)
	}
	for _, c := range []struct {
		args   []string
		target string
	}{{[]string{"sessions", "stop", "ses_1", "--thread", "thr-a"}, "map[threadId:thr-a]"}, {[]string{"sessions", "stop", "ses_1", "--task", "bg1"}, "map[taskId:bg1]"}} {
		if r := run(t, c.args...); r.code != 0 || !strings.Contains(r.stdout, "queued msg_1") {
			t.Fatalf("%v: %+v", c.args, r)
		}
		req := f.requests()[len(f.requests())-1]
		if b := decodeBody(t, req); req.path != "/v1/sessions/ses_1/stop" || !strings.HasPrefix(fmt.Sprint(b["messageId"]), "msg_") || fmt.Sprint(b["target"]) != c.target {
			t.Fatalf("%v: %s body %v", c.args, req.path, b)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"sessions", "stop", "ses_1"}, "<nil>"},
		{[]string{"sessions", "stop", "ses_1", "--cancel-queued"}, "true"},
		{[]string{"sessions", "stop", "ses_1", "--cancel-queued=false"}, "false"},
		{[]string{"sessions", "stop", "ses_1", "--task", "bg1", "--cancel-queued=true"}, "true"},
	} {
		if r := run(t, c.args...); r.code != 0 {
			t.Fatalf("%v: %+v", c.args, r)
		}
		if b := decodeBody(t, f.requests()[len(f.requests())-1]); fmt.Sprint(b["cancelQueued"]) != c.want {
			t.Fatalf("%v: cancelQueued %v, want %s", c.args, b["cancelQueued"], c.want)
		}
	}
	if r := run(t, "sessions", "stop", "ses_1", "--cancel-queued=maybe"); r.code != 2 {
		t.Fatalf("stop with --cancel-queued=maybe: %+v", r)
	}
	if r := run(t, "sessions", "stop", "ses_1", "--thread", "thr-a", "--task", "bg1"); r.code != 2 {
		t.Fatalf("stop with --thread and --task: %+v", r)
	}
	n := len(f.requests())
	for _, args := range [][]string{{"sessions", "stop", "ses_1", "--thread", ""}, {"sessions", "stop", "ses_1", "--thread="}, {"sessions", "stop", "ses_1", "--task", ""}} {
		if r := run(t, args...); r.code != 2 {
			t.Fatalf("%q: %+v", args, r)
		}
	}
	if len(f.requests()) != n {
		t.Fatal("a stop with an empty --thread or --task sent a request")
	}
	f.on("POST /v1/sessions/ses_1/compact", 200, receiptJSON)
	if r := run(t, "sessions", "compact", "ses_1", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"messageId": "msg_1"`) {
		t.Fatalf("compact: %+v", r)
	}
	if b := decodeBody(t, f.requests()[len(f.requests())-1]); !strings.HasPrefix(fmt.Sprint(b["messageId"]), "msg_") {
		t.Fatalf("compact body %v", b)
	}
	for _, args := range [][]string{{"sessions", "stop", "ses_1"}, {"sessions", "compact", "ses_1"}} {
		if r := run(t, append(args, "--message-id", "msg_01jexample00000000000000003")...); r.code != 0 {
			t.Fatalf("%q --message-id: %+v", args, r)
		}
		if b := f.requests()[len(f.requests())-1].body; !strings.Contains(b, `"messageId":"msg_01jexample00000000000000003"`) {
			t.Fatalf("%q --message-id body %s", args, b)
		}
	}

	f.on("POST /v1/sessions/ses_1/questions/evt_q/answer", 200, receiptJSON)
	r = run(t, "questions", "answer", "ses_1", "evt_q", "--answers", `{"q1":{"optionIds":["pg"],"text":null}}`, "--message-id", "msg_01jexample00000000000000002")
	if r.code != 0 || r.stdout != "answered with msg_1 in ses_1\n" {
		t.Fatalf("answer: %+v", r)
	}
	if b := f.requests()[len(f.requests())-1].body; !strings.Contains(b, `"messageId":"msg_01jexample00000000000000002"`) {
		t.Fatalf("answer body %s", b)
	}
	r = run(t, "questions", "answer", "ses_1", "evt_q", "--answers", `{"q1":{"optionIds":["pg"],"text":null}}`, "--json")
	var printed map[string]any
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &printed) != nil || printed["messageId"] != "msg_1" {
		t.Fatalf("answer --json: %+v", r)
	}
	if b := f.requests()[len(f.requests())-1].body; !strings.Contains(b, `"answers":{"q1":{"optionIds":["pg"]}}`) || strings.Contains(b, `"dismiss"`) ||
		!strings.Contains(b, `"messageId":"msg_`) {
		t.Fatalf("answer body %s", b)
	}
	if r := run(t, "questions", "dismiss", "ses_1", "evt_q"); r.code != 0 || !strings.Contains(f.requests()[len(f.requests())-1].body, `"dismiss":true`) {
		t.Fatalf("dismiss: %+v", r)
	}

	f.on("POST /v1/projects/prj_test/tokens", 200, `{"token":"tok_value","id":"tok_1","projectId":"prj_test","agents":["agt_1"],"session":"ses_1",`+
		`"grants":["sessions:send","usage:read"],"author":{"kind":"user","id":"usr_1","name":"Ada"},"expiresAt":"2026-11-19T09:16:00.000Z"}`)
	r = run(t, "tokens", "create", "--session", "ses_1", "--author", "usr_1:Ada", "--grant", "sessions:send", "--grant", "usage:read", "--ttl", "30m")
	if r.code != 0 || r.stdout != "tok_value\n" {
		t.Fatalf("token: %+v", r)
	}
	b = decodeBody(t, f.requests()[len(f.requests())-1])
	if b["ttlSeconds"] != 1800.0 || b["session"] != "ses_1" || fmt.Sprint(b["agents"]) != "[]" || fmt.Sprint(b["author"]) != "map[id:usr_1 name:Ada]" ||
		fmt.Sprint(b["grants"]) != "[sessions:send usage:read]" {
		t.Fatalf("token body %v", b)
	}
	r = run(t, "tokens", "create", "--agent", "agt_1", "--agent", "agt_2", "--author", "usr_1", "--grant", "terminal", "--grant", "usage:read")
	if b := decodeBody(t, f.requests()[len(f.requests())-1]); r.code != 0 || fmt.Sprint(b["agents"]) != "[agt_1 agt_2]" || b["session"] != nil ||
		fmt.Sprint(b["author"]) != "map[id:usr_1 name:<nil>]" || fmt.Sprint(b["grants"]) != "[terminal usage:read]" {
		t.Fatalf("agents token: %+v %v", r, b)
	}

}

func TestEvents(t *testing.T) {
	f := newFake(t)
	f.env(t)
	page := func(seqs ...int) string {
		var evs []string
		for _, s := range seqs {
			evs = append(evs, fmt.Sprintf(eventJSON, s, s, s, s))
		}
		return strings.Join(evs, ",")
	}
	serve := func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		c := q.Get("cursor")
		switch {
		case c != "" && (q.Get("after") != "" || q.Get("before") != ""), c != "" && c != "evc-fwd-2":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"code":"invalid_request","message":"bad cursor","details":{"field":"cursor"}}}`)
		case q.Get("before") == "head":
			fmt.Fprintf(w, `{"data":[%s],"nextCursor":"evc-back-2"}`, page(2, 3))
		case c == "":
			fmt.Fprintf(w, `{"data":[%s],"nextCursor":"evc-fwd-2"}`, page(1, 2))
		default:
			fmt.Fprintf(w, `{"data":[%s],"nextCursor":null}`, page(3))
		}
	}
	f.handle("GET /v1/agents/agt_1/events", serve)
	f.handle("GET /v1/sessions/ses_1/events", serve)
	r := run(t, "events", "list", "--session", "ses_1", "--types", "message.queued")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 3 || !strings.HasPrefix(lines[2], "3  2026-11-19 16:16:00 +08:00  message.queued  ses_1  user.text: hello 3") {
		t.Fatalf("events: %+v", r)
	}
	if req := f.requests()[0]; req.path != "/v1/sessions/ses_1/events" || strings.Contains(req.query, "session=") || !strings.Contains(req.query, "types=message.queued") {
		t.Fatalf("request %s %q", req.path, req.query)
	}
	if reqs := f.requests(); len(reqs) != 2 || !strings.Contains(reqs[1].query, "cursor=evc-fwd-2") || strings.Contains(reqs[1].query, "after=") || !strings.Contains(reqs[1].query, "types=message.queued") {
		t.Fatalf("pages %+v", reqs)
	}
	r = run(t, "events", "list", "agt_1", "--before", "head", "--limit", "2")
	if req := f.requests()[len(f.requests())-1]; r.code != 0 || strings.Count(r.stdout, "\n") != 2 || req.path != "/v1/agents/agt_1/events" || !strings.Contains(req.query, "before=head") {
		t.Fatalf("before: %+v", r)
	}
	stream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: event\nid: 4\ndata: %s\n\nevent: synced\ndata: {\"seq\":4}\n\nevent: end\ndata: {\"reason\":\"deleted\"}\n\n", page(4))
	}
	f.handle("GET /v1/agents/agt_1/stream", stream)
	f.handle("GET /v1/sessions/ses_1/stream", stream)
	r = run(t, "events", "stream", "agt_1", "--after", "3", "--json")
	if req := f.requests()[len(f.requests())-1]; r.code != 0 || !strings.Contains(r.stdout, `"seq":4`) || req.path != "/v1/agents/agt_1/stream" || !strings.Contains(req.query, "after=3") {
		t.Fatalf("stream: %+v", r)
	}
	r = run(t, "events", "stream", "--session", "ses_1", "--json")
	if req := f.requests()[len(f.requests())-1]; r.code != 0 || req.path != "/v1/sessions/ses_1/stream" {
		t.Fatalf("stream --session: %+v %s", r, req.path)
	}
}

func TestAnEventShowsATextThatWasCutOffWithItsState(t *testing.T) {
	f := newFake(t)
	f.env(t)
	created := func(id, state string) string {
		return fmt.Sprintf(`{"id":%q,"seq":1,"agentId":"agt_1","sessionId":"ses_1","threadId":"main","turnId":"trn_1","actor":{"kind":"agent"},"cause":null,`+
			`"occurredAt":"2026-11-19T08:16:00.000Z","recordedAt":"2026-11-19T08:16:00.000Z","type":"message.created",`+
			`"data":{"message":{"id":"msg_1","kind":"assistant.text","replyTo":null,"metadata":{},"text":"so far","phase":null},"state":%q,"modelMessageId":null,"blockIndex":null}}`, id, state)
	}
	f.on("GET /v1/agents/agt_1/events", 200, `{"data":[`+created("evt_1", "superseded")+`,`+created("evt_2", "unfinished")+`,`+created("evt_3", "complete")+`],"nextCursor":null}`)
	r := run(t, "events", "list", "agt_1")
	for i, line := range strings.Split(strings.TrimSpace(r.stdout), "\n") {
		want := []string{"assistant.text: so far  [superseded]", "assistant.text: so far  [unfinished]", "assistant.text: so far"}[i]
		if !strings.HasSuffix(line, want) {
			t.Errorf("line %d: %q, want it to end with %q", i, line, want)
		}
	}
	if r.code != 0 || strings.Count(r.stdout, "\n") != 3 {
		t.Fatalf("events: %+v", r)
	}
}

func TestConfigCommands(t *testing.T) {
	f := newFake(t)
	f.env(t)
	layers := `{"agent":{"model":"claude-opus-5-5","mcpServers":[{"name":"github","kind":"http","url":"https://api.githubcopilot.com/mcp/","enabled":true}]},` +
		`"session":{"mcpServers":[{"name":"github","enabled":false}]},` +
		`"merged":{"model":"claude-opus-5-5","mcpServers":[{"name":"github","kind":"http","url":"https://api.githubcopilot.com/mcp/","enabled":false}]}}`
	for _, route := range []string{"GET /v1/sessions/ses_1/config", "PATCH /v1/sessions/ses_1/config", "PATCH /v1/agents/agt_1/config"} {
		f.on(route, 200, layers)
	}
	r := run(t, "config", "mcp", "disable", "github", "--session", "ses_1")
	if req := f.requests()[0]; r.code != 0 || req.path != "/v1/sessions/ses_1/config" || req.body != `{"mcpServers":{"github":{"enabled":false}}}` {
		t.Fatalf("disable: %+v %+v", r, req)
	}
	r = run(t, "config", "get", "--session", "ses_1")
	if r.code != 0 || !strings.Contains(r.stdout, "mcp github  disabled") || !strings.Contains(r.stdout, "agent, session (enabled only)") ||
		!strings.Contains(r.stdout, `model       "claude-opus-5-5"  agent`) {
		t.Fatalf("get: %+v", r)
	}
	if r := run(t, "config", "set", "model=claude-opus-5-5", "askUserTimeout=600", "--agent", "agt_1", "--reset-sessions"); r.code != 0 {
		t.Fatalf("set: %+v", r)
	}
	if req := f.requests()[len(f.requests())-1]; req.query != "resetSessions=true" || req.body != `{"model":"claude-opus-5-5","askUserTimeout":600}` {
		t.Fatalf("set request %+v", req)
	}
	if r := run(t, "config", "unset", "model", "--agent", "agt_1"); r.code != 0 || f.requests()[len(f.requests())-1].body != `{"model":null}` ||
		f.requests()[len(f.requests())-1].query != "" {
		t.Fatalf("unset: %+v %+v", r, f.requests()[len(f.requests())-1])
	}
	if r := run(t, "config", "plugin", "set", "fmt", `{"source":"fmt@acme"}`, "--agent", "agt_1"); r.code != 0 ||
		f.requests()[len(f.requests())-1].body != `{"plugins":{"fmt":{"source":"fmt@acme"}}}` {
		t.Fatalf("plugin set: %+v %s", r, f.requests()[len(f.requests())-1].body)
	}
	if r := run(t, "config", "skill", "remove", "review", "--agent", "agt_1"); r.code != 0 || f.requests()[len(f.requests())-1].body != `{"skills":{"review":null}}` {
		t.Fatalf("skill remove: %+v", r)
	}
	if r := run(t, "config", "marketplace", "set", "acme", "acme/plugins", "--agent", "agt_1"); r.code != 0 ||
		f.requests()[len(f.requests())-1].body != `{"marketplaces":{"acme":{"source":"acme/plugins"}}}` {
		t.Fatalf("marketplace set: %+v", r)
	}
}

func TestAFieldThatDoesNotExistIsRefused(t *testing.T) {
	f := newFake(t)
	f.env(t)
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(`{"model":"claude-opus-5-5","mcpServers":{"github":{"kind":"http","url":"https://mcp.example.com","header":{}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const fields = " Fields: model, smallModel, effort, speed, permissionMode, rules, env, askUserTimeout\n"
	for _, c := range []struct {
		code int
		want string
		args []string
	}{
		{2, `paddock config set: no field "nosuch" to set.` + fields, []string{"config", "set", "nosuch=1", "--agent", "agt_1"}},
		{2, `no field "nosuch" to set.` + fields, []string{"config", "set", "model=claude-opus-5-5", "nosuch=1", "--session", "ses_1"}},
		{2, `no field "skills" to set.` + fields, []string{"config", "set", "skills=[]", "--agent", "agt_1"}},
		{2, `there is no field "rules.denny"`, []string{"config", "set", `rules={"allow":[],"denny":["Bash(rm *)"]}`, "--agent", "agt_1"}},
		{2, `paddock config unset: no field "nosuch" to unset.` + fields, []string{"config", "unset", "model", "nosuch", "--agent", "agt_1"}},
		{2, `there is no field "header"`, []string{"config", "mcp", "set", "github", `{"kind":"http","url":"https://mcp.example.com","header":{"X-Team":"web"}}`, "--agent", "agt_1"}},
		{2, `there is no field "sorce"`, []string{"config", "plugin", "set", "fmt", `{"sorce":"fmt@acme"}`, "--agent", "agt_1"}},
		{2, `there is no field "file"`, []string{"config", "skill", "set", "review", `{"file":{"SKILL.md":"IyBSZXZpZXcK"}}`, "--agent", "agt_1"}},
		{1, `there is no field "mcpServers.github.header"`, []string{"sessions", "create", "agt_1", "--config", file}},
		{2, `there is no field "q1.options"`, []string{"questions", "answer", "ses_1", "evt_q", "--answers", `{"q1":{"options":["pg"]}}`}},
	} {
		if r := run(t, c.args...); r.code != c.code || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v: %+v, want %d and %q", c.args, r, c.code, c.want)
		}
	}
	if len(f.requests()) != 0 {
		t.Fatalf("sent %v", f.requests())
	}
}

func TestSandboxCommands(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.handle("POST /v1/agents/agt_1/exec", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: stdout\ndata: {\"data\":\"out\\n\"}\n\nevent: stderr\ndata: {\"data\":\"err\\n\"}\n\nevent: exit\ndata: {\"exitCode\":3,\"signal\":null,\"durationMs\":5}\n\n")
	})
	r := run(t, "exec", "agt_1", "--cwd", "app", "--", "git", "status", "--porcelain")
	if r.code != 3 || r.stdout != "out\n" || r.stderr != "err\n" {
		t.Fatalf("exec: %+v", r)
	}
	b := decodeBody(t, f.requests()[0])
	if fmt.Sprint(b["command"]) != "[git status --porcelain]" || b["cwd"] != "app" {
		t.Fatalf("exec body %v", b)
	}
	f.handle("GET /v1/agents/agt_1/file-watch", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") != "src" {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: resync\ndata: {}\n\nevent: change\ndata: {\"path\":\"src/a.go\",\"change\":\"moved\",\"to\":\"src/b.go\"}\n\n")
		f.on("GET /v1/agents/agt_1/file-watch", 403, `{"error":{"code":"forbidden","message":"no files grant","details":{}}}`)
	})
	r = run(t, "files", "watch", "agt_1", "src")
	if r.code != 1 || r.stdout != "resync\nmoved src/a.go -> src/b.go\n" || !strings.Contains(r.stderr, "forbidden") {
		t.Fatalf("watch: %+v", r)
	}
}
