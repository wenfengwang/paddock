// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func TestHistoryAfterCompactionReopenAndModelChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	type request struct {
		Model        string
		Input, Tools json.RawMessage
		reply        chan string
	}
	calls := make(chan request)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := request{reply: make(chan string, 1)}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		select {
		case calls <- q:
		case <-ctx.Done():
			return
		}
		select {
		case output := <-q.reply:
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[%s],"usage":{"input_tokens":37}}}`+"\n\n", output)
		case <-ctx.Done():
		}
	}))
	t.Cleanup(srv.Close)
	work, home := t.TempDir(), t.TempDir()
	project := func(name, dir string, id *string) *session {
		t.Helper()
		l := launch(t, &adapter.ModelEndpoint{BaseURL: srv.URL, Session: name, Token: "test", Models: map[string]adapter.ModelInfo{"next": {ContextWindow: 8192}}})
		l.WorkDir, l.Home = work, dir
		return open(t, l, adapter.Options{SystemPrompt: "Orchid private-prompt", Conversation: id}, runs("initial"))
	}
	var id *string
	var compactions int
	turn := func(s *session, start error, replies ...string) []request {
		t.Helper()
		check(t, start)
		var got []request
		for _, reply := range replies {
			select {
			case q := <-calls:
				q.reply <- reply
				got = append(got, q)
			case <-ctx.Done():
				t.Fatalf("%v after %d of %d model requests", ctx.Err(), len(got), len(replies))
			}
		}
		for {
			ev := s.next()
			switch e := ev.Data.(type) {
			case threadStarted:
				id = e.HarnessSessionId
			case *corev1.SessionContextCompactedData:
				if e.Trigger == string(types.CompactManual) {
					compactions++
				}
			case errorReport:
				t.Fatal(e.Message)
			case turnEnded:
				if e.Outcome != "completed" {
					t.Fatalf("turn ended %+v", ev)
				}
				return got
			}
		}
	}
	text := func(s string) string {
		return fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}`, s)
	}
	call := func(id, name, args string) string {
		return fmt.Sprintf(`{"type":"function_call","id":"fc_%s","call_id":%q,"name":%q,"arguments":%q}`, id, id, name, args)
	}

	other := project("other", t.TempDir(), nil)
	turn(other, other.StartTurn(adaptertest.Text("other", "Orchid private-other")), text("Noted"))
	check(t, other.Close())

	const goal, evidence, decision = "Orchid must export SVG", "Orchid baseline 431", "Orchid colors locked"
	const read = `{"file_path":"report"}`
	path := filepath.Join(work, "report")
	check(t, os.WriteFile(path, []byte(evidence), 0600))
	a := project("project", home, nil)
	turn(a, a.StartTurn(notice("notice", "Orchid private-notice"), adaptertest.Text("goal", goal)), call("original", "Read", read), text("Baseline verified"))
	turn(a, a.Compact(compaction("c1")), text("Vector export planned"))
	turn(a, a.StartTurn(adaptertest.Text("palette", "Keep the palette")), text(decision))
	second := turn(a, a.Compact(compaction("c2")), text("Vector export with fixed palette"))[0]
	if compactions != 2 || !strings.Contains(string(second.Input), "Vector export planned") {
		t.Fatalf("second compaction did not build on the first: %s", second.Input)
	}

	check(t, os.WriteFile(path, []byte("revision 902"), 0600))
	const private = `{"type":"reasoning","encrypted_content":"private-blob","summary":[{"type":"summary_text","text":"Orchid private-reason"}]}`
	last := turn(a, a.StartTurn(adaptertest.Text("inspect", "Inspect revision")), private+","+call("recent", "Read", read), text("Revision verified"))
	if !strings.Contains(string(last[1].Input), "private-blob") || id == nil || *id == "" {
		t.Fatal("missing same-model reasoning or conversation id")
	}
	check(t, a.Close())

	a = project("project", home, id)
	check(t, a.SetModel("next"))
	facts, err := a.Facts(ctx)
	check(t, err)
	if usage := facts.Context; usage.GetWindowTokens() != 8192 || usage.UsedTokens != nil {
		t.Fatalf("context after model change: %+v", usage)
	}
	search := call("all", "History", `{"query":"Orchid"}`) + "," + call("page", "History", `{"query":"Orchid","start":2,"limit":1}`)
	lookup := turn(a, a.StartTurn(adaptertest.Text("lookup", "Recover original details")), search, text("Recovered details"))
	before := string(lookup[0].Input)
	if !strings.Contains(string(lookup[0].Tools), `"History"`) || strings.Contains(before, "Orchid") || strings.Count(before, `"call_id":"recent"`) != 2 {
		t.Fatalf("unexpected context before History: %s", before)
	}
	for _, want := range []string{"Vector export with fixed palette", "Inspect revision", "revision 902", "Revision verified"} {
		if !strings.Contains(before, want) {
			t.Errorf("missing %q after reopen: %s", want, before)
		}
	}
	var items []struct {
		Type, Output string
		CallID       string `json:"call_id"`
	}
	check(t, json.Unmarshal(lookup[1].Input, &items))
	results := map[string]string{}
	for _, item := range items {
		if item.Type == "function_call_output" {
			results[item.CallID] = item.Output
		}
	}
	all, page := results["all"], results["page"]
	if !strings.Contains(all, goal) || !strings.Contains(all, evidence) || !strings.Contains(all, decision) || strings.Contains(all, "Baseline verified") ||
		!strings.Contains(page, evidence) || strings.Contains(page, goal) || strings.Contains(page, decision) {
		t.Fatalf("wrong History results: %v", results)
	}
	next := turn(a, a.StartTurn(adaptertest.Text("continue", "Continue")), text("Done"))[0]
	if !strings.Contains(string(next.Input), "Recovered details") {
		t.Fatalf("lost the lookup turn: %s", next.Input)
	}
	for _, q := range append(lookup, next) {
		if q.Model != "next" || strings.Contains(string(q.Input), "private-") || strings.Contains(string(q.Input), "fc_recent") {
			t.Errorf("wrong model or private content sent to %s: %s", q.Model, q.Input)
		}
	}
}
