// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
)

const refusedCommit = "Rejected: inbox github: inbox/github.ts:3:32 Expected \")\" but found \"{\"\n" +
	"Nothing changed. What was running keeps running."

func TestACommitSendsNullForADeletedFileAndKeepsAnEmptyOne(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{"POST /v1/agents/agt_1/commits": {200, "AgentCommit/live.json"}})
	commits := c.Agent("agt_1").Commits
	got, err := commits.Create(t.Context(), CreateCommitRequest{
		Message: Ptr("Answer in Spanish"),
		Files:   map[string]*string{"AGENTS.md": Ptr("Answer in Spanish.\n"), "inbox/old.ts": nil, "notes.md": Ptr("")},
		Parent:  Ptr("d133041"),
	})
	if err != nil || got.Status != AgentCommitStatusLive || got.Author.Kind != CommitAuthorKindDeveloper || got.Author.SessionID != nil {
		t.Fatalf("commit %+v %v", got, err)
	}
	if want, body := string(fixture(t, "CreateCommitRequest/files.json")), f.bodies["POST /v1/agents/agt_1/commits"]; body+"\n" != want {
		t.Errorf("commit body %s, want %s", body, want)
	}
	if _, err := commits.Revert(t.Context(), "d133041"); err != nil {
		t.Fatal(err)
	}
	if want, body := string(fixture(t, "CreateCommitRequest/revert.json")), f.bodies["POST /v1/agents/agt_1/commits"]; body+"\n" != want {
		t.Errorf("revert body %s, want %s", body, want)
	}
}

func TestCommitsAreListedAndReadWithTheirDiff(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/agents/agt_1/commits":         {200, "page:AgentCommit/rolled-back.json"},
		"GET /v1/agents/agt_1/commits?limit=5": {200, "page:AgentCommit/live.json"},
		"GET /v1/agents/agt_1/commits/63ee660": {200, "AgentCommitDetail/diff.json"},
	})
	commits := c.Agent("agt_1").Commits
	all, err := Collect(commits.List(t.Context(), ListOptions{}))
	if err != nil || len(all) != 1 || all[0].Status != AgentCommitStatusRolledBack || *all[0].Author.SessionID != "ses_01JEXAMPLE" {
		t.Fatalf("list %+v %v", all, err)
	}
	page, err := commits.ListPage(t.Context(), ListOptions{Limit: 5})
	if err != nil || len(page.Data) != 1 || page.NextCursor != nil {
		t.Fatalf("page %+v %v", page, err)
	}
	d, err := commits.Get(t.Context(), "63ee660")
	if err != nil || d.Diff == "" || d.DiffTruncated {
		t.Fatalf("get %+v %v", d, err)
	}
	if len(f.got) != 3 {
		t.Errorf("routes %q", f.got)
	}
}

func TestARefusedCommitIsTheTextTheAgentWouldRead(t *testing.T) {
	c, _ := newFixtureClient(t, map[string]reply{"POST /v1/agents/agt_1/commits": {400, "ErrorResponse/commit-rejected.json"}})
	_, err := c.Agent("agt_1").Commits.Create(t.Context(), CreateCommitRequest{Message: Ptr("m"), Files: map[string]*string{"inbox/github.ts": Ptr("(")}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Code != ErrorCodeInvalidRequest || apiErr.Retryable || apiErr.Message != refusedCommit {
		t.Fatalf("error %+v", err)
	}
}

func TestACommitWhoseSandboxDidNotComeUpIsRetriedWithItsKey(t *testing.T) {
	var keys []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if len(keys) == 1 {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": "unavailable", "reason": "sandbox", "message": "sandbox", "retryable": true, "details": map[string]any{}}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(fixture(t, "AgentCommit/live.json"))
	}), Options{})
	if _, err := c.Agent("agt_1").Commits.Revert(t.Context(), "d133041", WithIdempotencyKey("undo-1")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"undo-1", "undo-1"}) {
		t.Errorf("keys %q", keys)
	}
}

func TestACommitOnAnotherParentIsBehind(t *testing.T) {
	calls := 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeConflict(w, "behind", false)
	}), Options{})
	_, err := c.Agent("agt_1").Commits.Create(t.Context(), CreateCommitRequest{Message: Ptr("m"), Files: map[string]*string{"notes.md": nil}, Parent: Ptr("d133041")})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeConflict || apiErr.Reason != "behind" || calls != 1 {
		t.Fatalf("%v after %d calls", err, calls)
	}
}

func TestADefinitionFileIsReadByItsPath(t *testing.T) {
	want := []byte("\xef\xbb\xbf# Review\n\xff")
	var got []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.EscapedPath())
		w.Write(want)
	}), Options{})
	def := c.Agent("agt_1").Definition
	b, err := def.Read(t.Context(), "skills/review it/SKILL.md")
	if err != nil || !slices.Equal(b, want) {
		t.Fatalf("read %q %v", b, err)
	}
	var apiErr *APIError
	if _, err := def.Read(t.Context(), "../commits"); !errors.As(err, &apiErr) || apiErr.Details.Field == nil || *apiErr.Details.Field != "path" {
		t.Fatalf("a path that leaves the directory: %v", err)
	}
	if !slices.Equal(got, []string{"GET /v1/agents/agt_1/definition/skills/review%20it/SKILL.md"}) {
		t.Errorf("routes %q", got)
	}
}

func TestSelfEditIsTurnedOff(t *testing.T) {
	var body json.RawMessage
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		writeJSON(w, 200, Agent{ID: "agt_1"})
	}), Options{})
	if _, err := c.Agent("agt_1").Update(t.Context(), UpdateAgentRequest{SelfEdit: Set(false)}); err != nil || string(body) != `{"selfEdit":false}` {
		t.Fatalf("body %s %v", body, err)
	}
}
