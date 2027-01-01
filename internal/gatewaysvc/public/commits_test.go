// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) commit(body map[string]any, opts ...opt) resp {
	e.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.do("POST", "/v1/agents/"+e.agent+"/commits", string(b), opts...)
}

func (e *env) committed(message string, files map[string]any) resp {
	e.t.Helper()
	r := e.commit(map[string]any{"message": message, "files": files})
	if r.status != 200 {
		e.t.Fatalf("%s: %d %s", message, r.status, r.raw)
	}
	return r
}

func (r resp) message() string {
	e, _ := r.body["error"].(map[string]any)
	s, _ := e["message"].(string)
	return s
}

func TestCommitsAreListedAndRead(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	path := "/v1/agents/" + e.agent + "/commits"
	first := e.do("GET", path, "").list()[0].(map[string]any)
	second := e.committed("Take notes\n\nThey help.", map[string]any{"notes.md": "a\n"})
	third := e.committed("Drop them", map[string]any{"notes.md": nil})
	if a := third.body["author"].(map[string]any); a["kind"] != "developer" || a["sessionId"] != nil || third.str("status") != "live" || third.str("message") != "Drop them" ||
		fmt.Sprint(third.body["files"]) != "[notes.md]" {
		t.Errorf("the commit is answered as %s", third.raw)
	}

	var ids []string
	for page := path + "?limit=2"; len(ids) < 10; {
		r := e.do("GET", page, "")
		for _, c := range r.list() {
			ids = append(ids, c.(map[string]any)["id"].(string))
		}
		next, _ := r.body["nextCursor"].(string)
		if next == "" {
			break
		}
		page = path + "?limit=2&cursor=" + next
	}
	if !slices.Equal(ids, []string{third.str("id"), second.str("id"), first["id"].(string)}) {
		t.Errorf("the pages have %v", ids)
	}
	if a := first["author"].(map[string]any); a["kind"] != "paddock" {
		t.Errorf("the first commit is by %v", a)
	}

	r := e.do("GET", path+"/"+second.str("id")[:7], "")
	if r.str("id") != second.str("id") || r.str("status") != "replaced" || r.body["diffTruncated"] != false ||
		!strings.Contains(r.str("diff"), "+++ b/notes.md\n@@ -0,0 +1 @@\n+a\n") {
		t.Errorf("the commit is %s", r.raw)
	}
	e.want(e.do("GET", path+"/"+second.str("id")[:6], ""), 404, "not_found")
	e.want(e.do("GET", path+"/"+strings.Repeat("0", 40), ""), 404, "not_found")
	e.want(e.do("GET", path+"?cursor=nonsense", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/agents/agt_none/commits", ""), 404, "not_found")
}

func TestCommitsThatAreRefused(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	first := e.do("GET", "/v1/agents/"+e.agent+"/commits", "").list()[0].(map[string]any)["id"].(string)
	second := e.committed("Say who you are", map[string]any{"AGENTS.md": "You are a support bot.\n"}).str("id")
	third := e.committed("Another name", map[string]any{"AGENTS.md": "You are a sales bot.\n"}).str("id")
	head := e.head()

	r := e.commit(map[string]any{"message": "Break it", "files": map[string]any{"paddock.yaml": "instructions: missing.md\nharnes: pi\n"}})
	e.want(r, 400, "invalid_request")
	if m := r.message(); !strings.HasPrefix(m, "Rejected: ") || strings.Count(m, "Rejected: ") != 2 || !strings.HasSuffix(m, "\nNothing changed. What was running keeps running.") {
		t.Errorf("the refusal says %q", m)
	}
	file := map[string]any{"a": "b"}
	for name, body := range map[string]map[string]any{
		"no files":                {"message": "m"},
		"empty files":             {"message": "m", "files": map[string]any{}},
		"no message":              {"files": file},
		"files and a revert":      {"message": "m", "files": file, "revert": second},
		"a path out of the tree":  {"message": "m", "files": map[string]any{"../a": "b"}},
		"a field no commit has":   {"message": "m", "files": file, "branch": "x"},
		"the directory of git":    {"message": "m", "files": map[string]any{".git/config": "x"}},
		"a file and one under it": {"message": "m", "files": map[string]any{"a": "x", "a/b": "y"}},
	} {
		if r := e.commit(body); r.status != 400 || !r.is("invalid_request") || r.message() == "" {
			t.Errorf("%s = %d %s", name, r.status, r.raw)
		}
	}
	e.want(e.commit(map[string]any{"message": "m", "files": file, "parent": second}), 409, "conflict(behind)")
	e.want(e.commit(map[string]any{"revert": second}), 409, "conflict(revert)")
	e.want(e.commit(map[string]any{"revert": strings.Repeat("0", 40)}), 404, "not_found")
	e.want(e.commit(map[string]any{"message": "m", "files": map[string]any{"a": strings.Repeat("x", 5<<20)}}), 413, "payload_too_large")
	if r := e.commit(map[string]any{"message": "m", "files": map[string]any{"../a": strings.Repeat("x", 4<<20)}}); r.status != 400 {
		t.Errorf("a commit of 4 MiB is not read: %d %s", r.status, r.raw)
	}
	if e.head() != head {
		t.Error("a refused commit wrote an event")
	}

	if r := e.commit(map[string]any{"message": "m", "files": file, "parent": third[:12]}); r.status != 200 {
		t.Errorf("a commit on the live version = %d %s", r.status, r.raw)
	}
	r = e.commit(map[string]any{"revert": third, "files": map[string]any{}})
	if r.status != 200 || r.str("message") != "Revert \"Another name\"\n\nThis reverts commit "+third+"." {
		t.Errorf("a revert = %d %s", r.status, r.raw)
	}
	if status, _, b := e.raw("GET", "/v1/agents/"+e.agent+"/definition/AGENTS.md", asKey); status != 200 || string(b) != "You are a support bot.\n" {
		t.Errorf("after the revert AGENTS.md has %d %q; the first commit is %s", status, b, first)
	}
}

func TestACommitThatIsSentAgainIsOneCommit(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	body := map[string]any{"message": "Take notes", "files": map[string]any{"notes.md": "a\n"}}
	first := e.commit(body, idem("k1"))
	e.committed("Something else", map[string]any{"other.md": "b\n"})
	again := e.commit(body, idem("k1"))
	if first.status != 200 || again.status != 200 || string(again.raw) != string(first.raw) {
		t.Errorf("the second answer is %d %s, want %s", again.status, again.raw, first.raw)
	}
	if n := len(e.do("GET", "/v1/agents/"+e.agent+"/commits", "").list()); n != 3 {
		t.Errorf("%d versions, want 3", n)
	}
	body["message"] = "Take other notes"
	e.want(e.commit(body, idem("k1")), 409, "conflict(idempotency_key_reused)")
}

func TestACommitOfAFunctionNeedsTheSandbox(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	change := map[string]any{"message": "Handle GitHub events", "files": map[string]any{
		"paddock.yaml": "harness: claude-code\ninstructions: AGENTS.md\ninbox:\n  github: inbox/github.ts\n", "inbox/github.ts": "export default () => {}\n"}}
	answer := func(l *linkv1.LoadedEntry) {
		e.daemon.mu.Lock()
		defer e.daemon.mu.Unlock()
		e.daemon.load = func(*linkv1.CheckCommit) *linkv1.Reply {
			return &linkv1.Reply{Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_LoadedEntries{
				LoadedEntries: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{l}}}}}}
		}
	}
	e.daemon.load = func(*linkv1.CheckCommit) *linkv1.Reply {
		return &linkv1.Reply{Outcome: &linkv1.Reply_Error{Error: &linkv1.CallError{Message: "the disk is full"}}}
	}
	e.want(e.commit(change), 503, "unavailable(sandbox)")
	answer(&linkv1.LoadedEntry{Name: "github", File: "inbox/github.ts", Error: `inbox/github.ts:1:1 Unexpected "x"`})
	r := e.commit(change)
	e.want(r, 400, "invalid_request")
	if want := "Rejected: inbox github: inbox/github.ts:1:1 Unexpected \"x\"\nNothing changed. What was running keeps running."; r.message() != want {
		t.Errorf("the refusal says %q, want %q", r.message(), want)
	}
	answer(inboxtest.Webhook("github", "d1"))
	if r := e.commit(change); r.status != 200 {
		t.Fatalf("the commit = %d %s", r.status, r.raw)
	}
	if entries := e.do("GET", "/v1/agents/"+e.agent+"/inbox", "").list(); len(entries) != 1 || entries[0].(map[string]any)["status"] != "open" {
		t.Errorf("the entries are %v", entries)
	}

	lost := newEnv(t)
	lost.createAgent(true)
	lost.agentEvent("agent.sandbox.lost", `{}`)
	lost.want(lost.commit(change), 409, "conflict(sandbox_lost)")
}

func TestTheFilesOfTheLiveVersionAreRead(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	e.committed("A page", map[string]any{"site/index.html": "<script>alert(1)</script>", "notes/größe 1.md": "groß\n"})
	at := "/v1/agents/" + e.agent + "/definition/"
	status, h, b := e.raw("GET", at+"site/index.html", asKey)
	if status != 200 || string(b) != "<script>alert(1)</script>" || h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("the page is %d %v %q", status, h, b)
	}
	if status, _, b := e.raw("GET", at+"notes/gr%C3%B6%C3%9Fe%201.md", asKey); status != 200 || string(b) != "groß\n" {
		t.Errorf("a name that is not ASCII = %d %q", status, b)
	}
	status, h, b = e.raw("GET", at+"site/index.html", asKey, header("Range", "bytes=1-6"))
	if status != 206 || string(b) != "script" || h.Get("Content-Range") != "bytes 1-6/25" {
		t.Errorf("a range = %d %v %q", status, h, b)
	}
	e.want(e.do("GET", at+"site/index.html", "", header("Range", "bytes=25-")), 416, "range_not_satisfiable")
	e.want(e.do("GET", at+"site", ""), 404, "not_found")
	e.want(e.do("GET", at+"missing.md", ""), 404, "not_found")
}

func TestCommitsAreNotForClients(t *testing.T) {
	e := newEnv(t)
	e.createAgent(true)
	token := bearer(e.token("", []string{"sessions:send", "files:read", "files:write", "sessions:manage", "terminal"}, time.Time{}))
	at := "/v1/agents/" + e.agent
	id := e.do("GET", at+"/commits", "").list()[0].(map[string]any)["id"].(string)
	e.want(e.do("GET", at+"/commits", "", token), 403, "forbidden")
	e.want(e.do("GET", at+"/commits/"+id, "", token), 403, "forbidden")
	e.want(e.do("GET", at+"/definition", "", token), 403, "forbidden")
	e.want(e.do("GET", at+"/definition/AGENTS.md", "", token), 403, "forbidden")
	e.want(e.do("POST", at+"/commits", `{"message":"m","files":{"a":"b"}}`, token), 403, "forbidden")
}
