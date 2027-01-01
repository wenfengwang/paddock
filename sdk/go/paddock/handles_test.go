// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestModelFacts(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[%s,%s,{"name":"acme/basic","provider":"acme","scope":"project","contextWindow":null,"maxInputTokens":null,"maxOutputTokens":null,"efforts":[],"defaultEffort":null,"speeds":[]}],"nextCursor":null}`,
			fixture(t, "Model/deployment.json"), fixture(t, "Model/project.json"))
	}), Options{})
	for _, models := range []*Models{c.Project("prj_1").Models, c.Agent("agt_1").Models} {
		page, err := models.ListPage(t.Context(), ListOptions{})
		if err != nil || len(page.Data) != 3 {
			t.Fatalf("models: %+v, %v", page, err)
		}
		m, unknown, empty := page.Data[0], page.Data[1], page.Data[2]
		if m.ContextWindow == nil || *m.ContextWindow != 1_000_000 || m.MaxInputTokens != nil || m.MaxOutputTokens == nil || *m.MaxOutputTokens != 128_000 ||
			m.DefaultEffort == nil || *m.DefaultEffort != "high" || !slices.Contains(m.Efforts, "max") || !slices.Equal(m.Speeds, []string{"standard"}) {
			t.Fatalf("facts: %+v", m)
		}
		if unknown.Efforts != nil || unknown.Speeds != nil || empty.Efforts == nil || empty.Speeds == nil || len(empty.Efforts)+len(empty.Speeds) != 0 {
			t.Fatalf("unknown and empty: %+v, %+v", unknown, empty)
		}
	}
}

func TestHandlesSendNothingAndNameTheirRoutes(t *testing.T) {
	var mu sync.Mutex
	var got []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		route := r.Method + " " + r.URL.EscapedPath()
		if r.URL.RawQuery != "" {
			route += "?" + r.URL.RawQuery
		}
		got = append(got, route)
		mu.Unlock()
		writeJSON(w, 200, map[string]any{})
	}), Options{})
	prj, agt, ses := c.Project("prj_1"), c.Agent("agt_1"), c.Session("ses_1")
	if len(got) != 0 || prj.ID != "prj_1" || agt.ID != "agt_1" || ses.ID != "ses_1" {
		t.Fatalf("handles sent %q", got)
	}
	ctx := context.Background()
	prj.Models.ListPage(ctx, ListOptions{Limit: 2})
	prj.Agents.ListPage(ctx, AgentListOptions{ListOptions: ListOptions{Limit: 3}})
	prj.Sessions.ListPage(ctx, SessionListOptions{Agents: []string{"agt_1", "agt_2"}, Order: SessionsByLastActivityAt})
	agt.Sessions.ListPage(ctx, AgentSessionListOptions{Order: SessionsByLastActivityAt, ListOptions: ListOptions{Limit: 5}})
	ses.Get(ctx)
	ses.View(ctx, ViewOptions{Turns: 5})
	ses.HistoryPage(ctx, HistoryOptions{ThreadID: "thr_1", ListOptions: ListOptions{Cursor: "tc_1", Limit: 3}})
	ses.HistoryPage(ctx, HistoryOptions{})
	ses.GetTurn(ctx, "trn/1")
	ses.GetThread(ctx, "thr_1")
	ses.GetTask(ctx, "bg1")
	ses.Update(ctx, UpdateMetadataRequest{Metadata: map[string]any{"title": "t"}})
	agt.Terminals.List(ctx)
	agt.Models.ListPage(ctx, ListOptions{})
	agt.Harnesses(ctx)
	want := []string{
		"GET /v1/projects/prj_1/models?limit=2",
		"GET /v1/projects/prj_1/agents?limit=3",
		"GET /v1/projects/prj_1/sessions?agent=agt_1&agent=agt_2&order=lastActivityAt",
		"GET /v1/agents/agt_1/sessions?limit=5&order=lastActivityAt",
		"GET /v1/sessions/ses_1",
		"GET /v1/sessions/ses_1/view?turns=5",
		"GET /v1/sessions/ses_1/history?cursor=tc_1&limit=3&threadId=thr_1",
		"GET /v1/sessions/ses_1/history",
		"GET /v1/sessions/ses_1/turns/trn%2F1",
		"GET /v1/sessions/ses_1/threads/thr_1",
		"GET /v1/sessions/ses_1/tasks/bg1",
		"PATCH /v1/sessions/ses_1",
		"GET /v1/agents/agt_1/terminals",
		"GET /v1/agents/agt_1/models",
		"GET /v1/agents/agt_1/harnesses",
	}
	if !slices.Equal(got, want) {
		t.Errorf("routes\n got %q\nwant %q", got, want)
	}
}

func TestACreateSendsTheTemplateAsGiven(t *testing.T) {
	var body CreateAgentRequest
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "POST /v1/projects/prj_1/agents" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&body)
		writeJSON(w, 200, Agent{ID: "agt_1"})
	}), Options{})
	if _, err := c.Project("prj_1").Agents.Create(context.Background(), CreateAgentRequest{Template: Ptr("coder")}); err != nil {
		t.Fatal(err)
	}
	if body.Template == nil || *body.Template != "coder" {
		t.Fatalf("template %v", body.Template)
	}
}

func TestRetriesFollowRetryable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(w http.ResponseWriter)
		calls int
	}{
		{"429 rate_limited", func(w http.ResponseWriter) { writeError(w, 429, "rate_limited") }, 3},
		{"500 internal", func(w http.ResponseWriter) { writeError(w, 500, "internal") }, 3},
		{"503 unavailable(sleeping)", func(w http.ResponseWriter) {
			writeJSON(w, 503, map[string]any{"error": map[string]any{"code": "unavailable", "reason": "sleeping", "message": "", "retryable": false, "details": map[string]any{}}})
		}, 1},
		{"507 insufficient_storage", func(w http.ResponseWriter) { writeError(w, 507, "insufficient_storage") }, 1},
		{"409 conflict(sandbox_provider_in_use)", func(w http.ResponseWriter) { writeConflict(w, "sandbox_provider_in_use", false) }, 1},
		{"409 conflict(request_in_progress)", func(w http.ResponseWriter) { writeConflict(w, "request_in_progress", true) }, 3},
		{"409 conflict, retryable", func(w http.ResponseWriter) { writeConflict(w, "some_future_reason", true) }, 3},
		{"418 an unknown code, retryable", func(w http.ResponseWriter) {
			writeJSON(w, 418, map[string]any{"error": map[string]any{"code": "some_future_code", "message": "", "retryable": true, "details": map[string]any{}}})
		}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				tc.reply(w)
			}), Options{})
			if _, err := c.Agent("agt_1").Get(context.Background()); err == nil {
				t.Fatal("no error")
			}
			if calls != tc.calls {
				t.Errorf("%d calls, want %d", calls, tc.calls)
			}
		})
	}
}

func TestADeleteWithoutReceiptCountsARetrys404AsDone(t *testing.T) {
	calls := 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			writeError(w, http.StatusBadGateway, "internal")
			return
		}
		writeError(w, http.StatusNotFound, "not_found")
	}), Options{})
	ctx := context.Background()
	if err := c.Agent("agt_1").Terminals.Close(ctx, "main"); err != nil || calls != 2 {
		t.Fatalf("delete after an unanswered attempt: %v after %d calls", err, calls)
	}
	calls = 1
	err := c.Agent("agt_1").Files.Delete(ctx, "a.txt", false)
	wantAPICode(t, err, ErrorCodeNotFound)
	calls = 1
	if err := c.Agent("agt_1").Secrets.Delete(ctx, "S"); err == nil {
		t.Fatal("a delete with a receipt took a 404 as done")
	}
	calls = 0
	if err := c.Project("prj_1").Templates.Delete(ctx, "t"); err == nil || calls != 2 {
		t.Fatalf("a delete with a receipt took a retry's 404 as done, after %d calls", calls)
	}
}

func TestATokenIsCreatedOnce(t *testing.T) {
	calls := 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeError(w, http.StatusInternalServerError, "internal")
	}), Options{})
	_, err := c.Project("prj_1").Tokens.Create(context.Background(), CreateClientTokenRequest{Agents: []string{"agt_1"}})
	wantAPICode(t, err, ErrorCodeInternal)
	if calls != 1 {
		t.Fatalf("%d calls", calls)
	}
}

func TestWriteOptions(t *testing.T) {
	var keys, bodies, authors []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		authors = append(authors, r.Header.Get("Paddock-Author"))
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		writeJSON(w, 200, map[string]any{})
	}), Options{})
	ctx := context.Background()
	author := WithAuthor(Author{ID: "u1", Name: Ptr("Zoë 😀")})
	c.Session("ses_1").Update(ctx, UpdateMetadataRequest{Metadata: map[string]any{"a": 1}}, WithIdempotencyKey("k-1"), author)
	c.Agent("agt_1").Config.Update(ctx, ConfigPatch{Model: Set("m")}, author)
	c.Projects.Create(ctx, CreateProjectRequest{Name: "p"})
	c.Session("ses_1").Delete(ctx, author)
	var _ func(context.Context, string, OpenTerminalRequest) (*Terminal, error) = c.Agent("agt_1").Terminals.Open
	var _ func(context.Context, string) error = c.Agent("agt_1").Terminals.Close
	if keys[0] != "k-1" || keys[1] == "" || keys[1] == "k-1" {
		t.Errorf("keys %q", keys)
	}
	want := []string{
		`{"metadata":{"a":1}}`,
		`{"model":"m"}`,
		`{"name":"p"}`,
		``,
	}
	if !slices.Equal(bodies, want) {
		t.Errorf("bodies\n got %q\nwant %q", bodies, want)
	}
	header := `{"id":"u1","name":"Zo\u00eb \ud83d\ude00"}`
	if wantAuthors := []string{header, header, "", header}; !slices.Equal(authors, wantAuthors) {
		t.Errorf("Paddock-Author\n got %q\nwant %q", authors, wantAuthors)
	}
}

func TestMessageIDFromSharedVectors(t *testing.T) {
	b, err := os.ReadFile("../../../api/fixtures/message-ids.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct{ Seed, ID string }
		Invalid []string
	}
	if err := json.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 || len(file.Invalid) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range file.Vectors {
		if got, err := MessageIDFrom(v.Seed); err != nil || got != v.ID {
			t.Errorf("MessageIDFrom(%q) = %q, %v; want %q", v.Seed, got, err, v.ID)
		}
	}
	for _, seed := range append(file.Invalid, "a\xffb") {
		_, err := MessageIDFrom(seed)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeInvalidRequest || apiErr.Details.Field == nil || *apiErr.Details.Field != "seed" {
			t.Errorf("seed of %d bytes: %v", len(seed), err)
		}
	}
}

func viewKinds(t *testing.T, updates func(func(ViewUpdate, error) bool), stopAt string) []string {
	t.Helper()
	var got []string
	for u, err := range updates {
		if err != nil {
			got = append(got, "error "+err.Error())
			break
		}
		switch {
		case u.Connection != nil:
			got = append(got, "connection "+string(u.Connection.State))
		case u.Kind == "end":
			got = append(got, "end "+string(u.EndReason))
		case u.Item != nil:
			it := u.Item.Item
			got = append(got, fmt.Sprintf("item %s %v %s", it.ID, it.State == "streaming", it.Message.Text))
		default:
			got = append(got, string(u.Kind))
		}
		if string(u.Kind) == stopAt {
			break
		}
	}
	return got
}

const streamingItem = `{"item":{"id":"msg_a","turnId":"trn_1","threadId":"main","position":"p1","state":"streaming","message":{"id":"msg_a","kind":"assistant.text","text":"he"}}}`

const completeItem = `{"item":{"id":"msg_a","turnId":"trn_1","threadId":"main","position":"p1","state":"complete","message":{"id":"msg_a","kind":"assistant.text","text":"hello"}}}`

func TestSessionWatchResumesFromItsCursor(t *testing.T) {
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: snapshot\nid: c1\ndata: %s\n\n", `{"session":{"id":"ses_1","turns":[]},"cursor":"c1"}`)
			fmt.Fprintf(w, "event: synced\nid: c1\ndata: {\"cursor\":\"c1\"}\n\n")
			fmt.Fprintf(w, "event: item\ndata: %s\n\n", streamingItem)
			fmt.Fprintf(w, "event: delta\ndata: %s\n\n", `{"turnId":"trn_1","itemId":"msg_a","append":"l","cursor":null}`)
		},
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: item\ndata: %s\n\n", streamingItem)
			fmt.Fprintf(w, "event: delta\ndata: %s\n\n", `{"turnId":"trn_1","itemId":"msg_a","append":"l","cursor":null}`)
			fmt.Fprintf(w, "event: end\ndata: {\"reason\":\"token_expired\"}\n\n")
		},
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: item\nid: c2\ndata: %s\n\n", completeItem)
			fmt.Fprintf(w, "event: newkind\nid: c3\ndata: {\"x\":1}\n\n")
			fmt.Fprintf(w, "event: synced\nid: c3\ndata: {\"cursor\":\"c3\"}\n\n")
			fmt.Fprintf(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
		},
	}}
	var mu sync.Mutex
	tokens := 0
	c := newTestClient(t, s, Options{CredentialFunc: func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		tokens++
		return fmt.Sprintf("tok_%d", tokens), nil
	}})
	got := viewKinds(t, c.Session("ses_1").Watch(context.Background(), WatchOptions{Turns: 3}), "")
	want := []string{
		"connection connecting", "connection open", "snapshot", "synced", "item msg_a true he", "item msg_a true hel",
		"connection reconnecting", "connection open", "item msg_a true he", "item msg_a true hel",
		"item msg_a false hello", "newkind", "synced", "end deleted",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("updates\n got %q\nwant %q", got, want)
	}
	if len(s.query) != 3 || s.query[0] != "turns=3" || s.query[1] != "since=c1&turns=3" || s.query[2] != "since=c1&turns=3" {
		t.Errorf("queries %q", s.query)
	}
	if s.conns[2].Get("Authorization") != "Bearer tok_3" || s.paths[0] != "/v1/sessions/ses_1/watch" {
		t.Errorf("token %q path %q", s.conns[2].Get("Authorization"), s.paths[0])
	}
}

func TestSessionWatchResumesBetweenTextAndItsModelMessageStop(t *testing.T) {
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprint(w, "event: snapshot\nid: c1\ndata: "+`{"session":{"id":"ses_1","turns":[{"id":"trn_1","modelMessageStops":{},"items":[]}]},"cursor":"c1"}`+"\n\n")
			fmt.Fprint(w, "event: synced\nid: c1\ndata: {\"cursor\":\"c1\"}\n\n")
			fmt.Fprint(w, "event: item\nid: c2\ndata: "+`{"item":{"id":"msg_a","turnId":"trn_1","threadId":"main","state":"complete","message":{"id":"msg_a","kind":"assistant.text","text":"hello"},"modelMessageId":"m1","blockIndex":0},"cursor":"c2"}`+"\n\n")
		},
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprint(w, "event: turn\nid: c2\ndata: "+`{"turn":{"id":"trn_1","modelMessageStops":{"m1":"tool_use"}},"cursor":"c2"}`+"\n\n")
			fmt.Fprint(w, "event: synced\nid: c3\ndata: {\"cursor\":\"c3\"}\n\n")
			fmt.Fprint(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
		},
	}}
	c := newTestClient(t, s, Options{})
	var text Item
	var got []string
	for u, err := range c.Session("ses_1").Watch(context.Background(), WatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case u.Snapshot != nil:
			if stops := u.Snapshot.Session.Turns[0].ModelMessageStops; stops == nil || len(stops) != 0 {
				t.Fatalf("snapshot stops: %#v", stops)
			}
		case u.Item != nil:
			text = u.Item.Item
			if text.Message == nil || text.ModelMessageID == nil || *text.ModelMessageID != "m1" || text.BlockIndex == nil || *text.BlockIndex != 0 {
				t.Fatalf("text: %+v", text)
			}
			got = append(got, text.Message.Text+"@"+string(u.Cursor()))
		case u.Turn != nil:
			if text.TurnID == nil || *text.TurnID != u.Turn.Turn.ID {
				t.Fatalf("text: %+v, turn: %+v", text, u.Turn.Turn)
			}
			got = append(got, u.Turn.Turn.ModelMessageStops[*text.ModelMessageID]+"@"+string(u.Cursor()))
		case u.Synced != nil:
			got = append(got, "synced@"+string(u.Cursor()))
		}
	}
	if !slices.Equal(s.query, []string{"", "since=c2"}) || !slices.Equal(got, []string{"synced@c1", "hello@c2", "tool_use@c2", "synced@c3"}) {
		t.Fatalf("queries %q, updates %q", s.query, got)
	}
}

func TestSessionWatchPutsEachDeltaOntoItsItemAtOnce(t *testing.T) {
	read := make(chan struct{})
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, f http.Flusher) {
			fmt.Fprintf(w, "event: snapshot\nid: c1\ndata: %s\n\n", `{"session":{"id":"ses_1","turns":[{"id":"trn_1","items":[`+
				`{"id":"msg_a","turnId":"trn_1","threadId":"main","position":"p1","state":"streaming","message":{"id":"msg_a","kind":"assistant.text","text":"h"}}]}]},"cursor":"c1"}`)
			fmt.Fprintf(w, "event: synced\nid: c1\ndata: {\"cursor\":\"c1\"}\n\n")
			for _, a := range []string{"e", "l", "l", "o"} {
				fmt.Fprintf(w, "event: delta\ndata: {\"turnId\":\"trn_1\",\"itemId\":\"msg_a\",\"append\":%q,\"cursor\":null}\n\n", a)
				f.Flush()
				<-read
			}
			fmt.Fprintf(w, "event: item\nid: c2\ndata: %s\n\n", completeItem)
			fmt.Fprintf(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
		},
	}}
	c := newTestClient(t, s, Options{})
	var got []Item
	for u, err := range c.Session("ses_1").Watch(context.Background(), WatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if u.Item != nil {
			got = append(got, u.Item.Item)
			if u.Item.Item.State == "streaming" {
				read <- struct{}{}
			}
		}
	}
	var texts []string
	for _, it := range got {
		texts = append(texts, it.Message.Text)
	}
	if !slices.Equal(texts, []string{"he", "hel", "hell", "hello", "hello"}) {
		t.Fatalf("items %q", texts)
	}
}

func TestSessionWatchMergedItemKeepsTheCursorBeforeTheNextFrame(t *testing.T) {
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: snapshot\nid: c1\ndata: %s\n\n", `{"session":{"id":"ses_1","turns":[]},"cursor":"c1"}`)
			fmt.Fprintf(w, "event: synced\nid: c1\ndata: {\"cursor\":\"c1\"}\n\n")
			fmt.Fprintf(w, "event: item\ndata: %s\n\n", streamingItem)
			fmt.Fprintf(w, "event: delta\ndata: %s\n\n", `{"turnId":"trn_1","itemId":"msg_a","append":"llo","cursor":null}`)
			fmt.Fprintf(w, "event: turn\nid: c2\ndata: %s\n\n", `{"turn":{"id":"trn_2"},"cursor":"c2"}`)
			fmt.Fprintf(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
		},
	}}
	c := newTestClient(t, s, Options{})
	var got []string
	for u, err := range c.Session("ses_1").Watch(context.Background(), WatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case u.Item != nil:
			got = append(got, u.Item.Item.Message.Text+"@"+string(u.Cursor()))
		case u.Turn != nil:
			got = append(got, "turn@"+string(u.Cursor()))
		}
	}
	if !slices.Equal(got, []string{"he@c1", "hello@c1", "turn@c2"}) {
		t.Fatalf("updates %q", got)
	}
}

func TestSessionWatchEndsOnA404AndOnCancel(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeError(w, 404, "not_found") }), Options{})
	got := viewKinds(t, c.Session("ses_1").Watch(context.Background(), WatchOptions{}), "")
	if len(got) != 2 || !strings.HasPrefix(got[1], "error paddock: 404 not_found") {
		t.Errorf("updates %q", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c = newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: synced\nid: c1\ndata: {\"cursor\":\"c1\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}), Options{})
	got = nil
	for u, err := range c.Session("ses_1").Watch(ctx, WatchOptions{Since: "c0"}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(u.Kind)+" "+string(u.EndReason)+" "+string(u.Cursor()))
		if u.Kind == UpdateSynced {
			cancel()
		}
	}
	if want := []string{"connection  c0", "connection  c0", "synced  c1", "end closed c1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("updates %q", got)
	}
}

func TestUpdateCursorIsTheLastFrameCursor(t *testing.T) {
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: synced\nid: c1\ndata: {\"cursor\":\"c1\"}\n\n")
			fmt.Fprintf(w, "event: item\nid: c2\ndata: %s\n\n", streamingItem)
			fmt.Fprintf(w, "event: delta\ndata: %s\n\n", `{"turnId":"trn_1","itemId":"msg_a","append":"l","cursor":null}`)
			fmt.Fprintf(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
		},
	}}
	c := newTestClient(t, s, Options{})
	var got []string
	for u, err := range c.Session("ses_1").Watch(context.Background(), WatchOptions{Since: "c0"}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(u.Kind)+" "+string(u.Cursor()))
	}
	if want := []string{"connection c0", "connection c0", "synced c1", "item c2", "item c2", "end c2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("session updates %q", got)
	}
	a := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: synced\nid: a1\ndata: {\"cursor\":\"a1\"}\n\n")
			fmt.Fprintf(w, "event: newkind\ndata: {\"x\":1}\n\n")
			fmt.Fprintf(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
		},
	}}
	c = newTestClient(t, a, Options{})
	got = nil
	for u, err := range c.Agent("agt_1").Watch(context.Background(), AgentWatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(u.Kind)+" "+string(u.Cursor()))
	}
	if want := []string{"connection ", "connection ", "synced a1", "newkind a1", "end a1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("agent updates %q", got)
	}
}

func TestAgentWatch(t *testing.T) {
	s := &sseServer{plays: []func(io.Writer, http.Flusher){
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: snapshot\nid: a1\ndata: %s\n\n", `{"agent":{"id":"agt_1","sandbox":{"state":"awake"}},"cursor":"a1"}`)
			fmt.Fprintf(w, "event: synced\nid: a1\ndata: {\"cursor\":\"a1\"}\n\n")
			fmt.Fprintf(w, "event: marker\nid: a2\ndata: %s\n\n", `{"marker":{"kind":"sandbox","turnId":null,"position":null},"cursor":"a2"}`)
		},
		func(w io.Writer, _ http.Flusher) {
			fmt.Fprintf(w, "event: agent\nid: a3\ndata: %s\n\n", `{"agent":{"id":"agt_1","sandbox":{"state":"sleeping"}},"cursor":"a3"}`)
			fmt.Fprintf(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
		},
	}}
	c := newTestClient(t, s, Options{})
	var got []string
	for u, err := range c.Agent("agt_1").Watch(context.Background(), AgentWatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case u.Snapshot != nil:
			got = append(got, "snapshot "+string(u.Snapshot.Agent.Sandbox.State))
		case u.Agent != nil:
			got = append(got, "agent "+string(u.Agent.Agent.Sandbox.State))
		case u.Connection != nil:
			got = append(got, "connection "+string(u.Connection.State))
		default:
			got = append(got, string(u.Kind)+" "+string(u.EndReason))
		}
	}
	want := []string{"connection connecting", "connection open", "snapshot awake", "synced ", "marker ",
		"connection reconnecting", "connection open", "agent sleeping", "end deleted"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("updates\n got %q\nwant %q", got, want)
	}
	if s.paths[0] != "/v1/agents/agt_1/watch" || s.query[0] != "" || s.query[1] != "since=a2" {
		t.Errorf("paths %q queries %q", s.paths, s.query)
	}
}

func TestATerminalReattachesAfterADisconnect(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"paddock.terminal.v1"}})
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		conns++
		n := conns
		mu.Unlock()
		ctx := r.Context()
		ws.Write(ctx, websocket.MessageBinary, []byte(fmt.Sprintf("screen %d", n)))
		if n == 1 {
			ws.CloseNow()
			return
		}
		ws.Write(ctx, websocket.MessageText, []byte(`{"exit":{"exitCode":2}}`))
		ws.Close(websocket.StatusNormalClosure, "")
	}), Options{})
	ctx := context.Background()
	conn, err := c.Agent("agt_1").Terminals.Attach(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for {
		m, err := conn.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch m.Kind {
		case TerminalOutput:
			got = append(got, string(m.Data))
		case TerminalExited:
			got = append(got, fmt.Sprintf("exit %d", *m.ExitCode))
		default:
			got = append(got, string(m.State))
		}
	}
	if want := []string{"open", "screen 1", "reconnecting", "open", "screen 2", "exit 2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("messages %q", got)
	}
}

func TestATerminalEndsWhenTheCredentialIsRefusedTwice(t *testing.T) {
	var mu sync.Mutex
	attaches, gets := 0, 0
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/attach") {
			attaches++
			if attaches == 1 {
				ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"paddock.terminal.v1"}})
				if err != nil {
					t.Error(err)
					return
				}
				ws.CloseNow()
				return
			}
		} else {
			gets++
		}
		writeError(w, 401, "unauthorized")
	}), Options{})
	c.t.backoff = func(int, time.Duration) time.Duration { return time.Millisecond }
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn, err := c.Agent("agt_1").Terminals.Attach(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for {
		m, err := conn.Next(ctx)
		if err != nil {
			got = append(got, "error "+err.Error())
			break
		}
		got = append(got, string(m.State))
	}
	if len(got) != 3 || got[0] != "open" || got[1] != "reconnecting" || !strings.HasPrefix(got[2], "error paddock: 401 unauthorized") {
		t.Errorf("messages %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if attaches != 3 || gets != 2 {
		t.Errorf("%d attaches and %d gets, want 3 and 2", attaches, gets)
	}
}

func TestTerminalAttachKeepsTheFailedWakeInsteadOfCheckingForSleep(t *testing.T) {
	body := fixture(t, "ErrorResponse/wake-failed.json")
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/attach") {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write(body)
			return
		}
		t.Error("a diagnostic GET loses the wake failure")
		writeJSON(w, 503, map[string]any{"error": map[string]any{"code": "unavailable", "reason": "sleeping"}})
	}), Options{})
	_, err := c.Agent("agt_1").Terminals.Attach(t.Context(), "t1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != "wake_failed" || apiErr.Details.RetryAt == nil || reattachable(err) {
		t.Fatalf("attach: %+v", err)
	}
	if !reattachable(&APIError{Status: 503, Code: ErrorCodeUnavailable, Reason: "sleeping"}) {
		t.Fatal("a sleeping sandbox can still be woken by an attach")
	}
}

func TestFilesListLeavesTheNextWakeToTheCaller(t *testing.T) {
	body := fixture(t, "ErrorResponse/wake-failed.json")
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var now, calls atomic.Int64
	now.Store(at.UnixMilli() - 200)
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if now.Load() < at.UnixMilli() {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write(body)
			return
		}
		writeJSON(w, http.StatusOK, FileEntryPage{Data: []FileEntry{{Path: "a.txt"}}})
	}), Options{})
	c.t.backoff = func(int, time.Duration) time.Duration { now.Add(750); return 0 }
	files := c.Agent("agt_1").Files
	_, err := files.ListPage(t.Context(), FileListOptions{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.Reason != "wake_failed" || apiErr.Retryable || apiErr.RetryAfter != 0 ||
		apiErr.Details.RetryAt == nil || *apiErr.Details.RetryAt != at.Format("2006-01-02T15:04:05.000Z") || calls.Load() != 1 {
		t.Fatalf("list: %v after %d calls", err, calls.Load())
	}
	now.Store(at.UnixMilli())
	page, err := files.ListPage(t.Context(), FileListOptions{})
	if err != nil || len(page.Data) != 1 || calls.Load() != 2 {
		t.Fatalf("explicit list: %+v, %v after %d calls", page, err, calls.Load())
	}
}

func TestFileReadsAndStreamingWrites(t *testing.T) {
	var bodies []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if r.Header.Get("Range") == "bytes=-2" {
				w.Header().Set("Content-Range", "bytes 3-4/5")
				w.WriteHeader(http.StatusPartialContent)
				w.Write([]byte("lo"))
				return
			}
			w.Write([]byte("hello"))
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(b))
			if len(bodies) == 1 {
				writeError(w, http.StatusInternalServerError, "internal")
				return
			}
			writeJSON(w, 200, FileEntry{Path: "a.txt"})
		}
	}), Options{})
	ctx := context.Background()
	files := c.Agent("agt_1").Files
	if f, err := files.Read(ctx, "a.txt", ReadOptions{Range: LastBytes(2)}); err != nil || string(f.Data) != "lo" || f.Size != 5 || *f.Range != (ServedRange{3, 4}) {
		t.Fatalf("ranged read %+v %v", f, err)
	}
	rc, err := files.ReadStream(ctx, "a.txt", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "hello" {
		t.Fatalf("stream %q", b)
	}
	positioned := strings.NewReader("--data")
	positioned.Seek(2, io.SeekStart)
	if _, err := files.Write(ctx, "a.txt", positioned); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bodies, []string{"data", "data"}) {
		t.Errorf("a seekable body was not replayed from its position: %q", bodies)
	}
	bodies = nil
	_, err = files.Write(ctx, "a.txt", io.MultiReader(strings.NewReader("once")))
	wantAPICode(t, err, ErrorCodeInternal)
	if !slices.Equal(bodies, []string{"once"}) {
		t.Errorf("a stream was retried: %q", bodies)
	}
}

func TestAPathWithTwoDotsIsRefusedBeforeSending(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("sent %s %s", r.Method, r.URL) }), Options{})
	agent := c.Agent("agt_1")
	ctx := context.Background()
	for _, p := range []string{"..", "a/../../etc", "/tmp/.."} {
		_, rerr := agent.Files.Read(ctx, p, ReadOptions{})
		_, serr := agent.Files.ReadStream(ctx, p, ReadOptions{})
		_, werr := agent.Files.Write(ctx, p, strings.NewReader("x"))
		_, derr := agent.Definition.Read(ctx, p)
		for _, err := range []error{rerr, serr, werr, derr, agent.Files.Delete(ctx, p, true)} {
			if got := refusedField(err); got != "path" {
				t.Errorf("path %q: %s", p, got)
			}
		}
	}
}

func TestAnIDThatLeadsElsewhereIsRefusedBeforeSending(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("sent %s %s", r.Method, r.URL) }), Options{})
	project, agent, session := c.Project("prj_1"), c.Agent("agt_1"), c.Session("ses_1")
	ctx := context.Background()
	for _, id := range []string{"", ".", ".."} {
		_, attach := agent.Terminals.Attach(ctx, id)
		_, read := session.ReadAttachment(ctx, "msg_1", id, ReadOptions{})
		_, send := session.Send(ctx, SessionMessage{Text: "look", Attachments: []AttachmentInput{{Name: id}}})
		_, upload := project.Templates.CreateVersion(ctx, id, CreateVersionRequest{})
		var watch error
		for _, watch = range c.Agent(id).Files.Watch(ctx, "") {
			continue
		}
		for _, refused := range []struct {
			field string
			err   error
		}{
			{"projectId", c.Project(id).Delete(ctx)}, {"agentId", c.Agent(id).Delete(ctx)}, {"agentId", watch}, {"sessionId", c.Session(id).Delete(ctx)},
			{"terminalId", agent.Terminals.Close(ctx, id)}, {"terminalId", attach}, {"secret", agent.Secrets.Delete(ctx, id)},
			{"name", project.Templates.Delete(ctx, id)}, {"name", upload}, {"name", read}, {"attachments", send},
		} {
			if got := refusedField(refused.err); got != refused.field {
				t.Errorf("%q for %s: %s", id, refused.field, got)
			}
		}
	}
}

func refusedField(err error) string {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Code != ErrorCodeInvalidRequest || apiErr.Details.Field == nil {
		return fmt.Sprint(err)
	}
	return *apiErr.Details.Field
}

func wantAPICode(t *testing.T, err error, code ErrorCode) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != code {
		t.Fatalf("err %v, want %s", err, code)
	}
}

func TestHistoryIteratesEveryPage(t *testing.T) {
	var queries []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		pages := map[string]string{
			"":   `{"turns":[{"id":"trn_5"},{"id":"trn_6"}],"items":[],"markers":[],"nextCursor":"c2"}`,
			"c2": `{"turns":[{"id":"trn_3"},{"id":"trn_4"}],"items":[],"markers":[],"nextCursor":"c3"}`,
			"c3": `{"turns":[{"id":"trn_1"},{"id":"trn_2"}],"items":[],"markers":[],"nextCursor":null}`,
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, pages[r.URL.Query().Get("cursor")])
	}), Options{})
	var got []string
	for turn, err := range c.Session("ses_1").History(context.Background(), HistoryOptions{ThreadID: "sub_1", ListOptions: ListOptions{Limit: 2}}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, turn.ID)
	}
	if !slices.Equal(got, []string{"trn_5", "trn_6", "trn_3", "trn_4", "trn_1", "trn_2"}) {
		t.Fatalf("turns %q", got)
	}
	if !slices.Equal(queries, []string{"limit=2&threadId=sub_1", "cursor=c2&limit=2&threadId=sub_1", "cursor=c3&limit=2&threadId=sub_1"}) {
		t.Fatalf("queries %q", queries)
	}
}

func TestAgentSessionsWatchAndFollow(t *testing.T) {
	session := func(w io.Writer, id, created, cursor string) {
		fmt.Fprintf(w, `event: session`+"\nid: %[3]s\ndata: "+
			`{"session":{"id":%[1]q,"agentId":"agt_1","metadata":{},"createdAt":%[2]q,"deleted":false,"summary":{"lastActivityAt":%[2]q}},"cursor":%[3]q}`+"\n\n", id, created, cursor)
	}
	cut := func(w io.Writer, _ http.Flusher) { session(w, "ses_9", "2026-12-03T10:00:09.000Z", "a0") }
	play := func(w io.Writer, _ http.Flusher) {
		session(w, "ses_2", "2026-12-03T10:00:02.000Z", "a0")
		session(w, "ses_1", "2026-12-03T10:00:01.000Z", "a0")
		fmt.Fprint(w, "event: synced\nid: a1\ndata: {\"cursor\":\"a1\",\"hasMore\":false}\n\n")
		session(w, "ses_3", "2026-12-03T10:00:03.000Z", "a2")
		fmt.Fprint(w, "event: sessionDeleted\nid: a3\ndata: {\"sessionId\":\"ses_0\",\"agentId\":\"agt_1\",\"cursor\":\"a3\"}\n\n")
		fmt.Fprint(w, "event: sessionDeleted\nid: a4\ndata: {\"sessionId\":\"ses_1\",\"agentId\":\"agt_1\",\"cursor\":\"a4\"}\n\n")
		fmt.Fprint(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
	}
	more := func(w io.Writer, _ http.Flusher) {
		session(w, "ses_3", "2026-12-03T10:00:03.000Z", "b0")
		session(w, "ses_2", "2026-12-03T10:00:02.000Z", "b0")
		fmt.Fprint(w, "event: synced\nid: b1\ndata: {\"cursor\":\"b1\",\"hasMore\":true}\n\n")
		session(w, "ses_1", "2026-12-03T10:00:01.000Z", "b2")
		session(w, "ses_2", "2026-12-03T10:00:01.000Z", "b3")
		session(w, "ses_4", "2026-12-03T10:00:04.000Z", "b4")
		fmt.Fprint(w, "event: end\ndata: {\"reason\":\"deleted\"}\n\n")
	}
	s := &sseServer{plays: []func(io.Writer, http.Flusher){cut, play, more, play}}
	sessions := newTestClient(t, s, Options{}).Agent("agt_1").Sessions
	for _, tc := range []struct {
		opts AgentSessionFollowOptions
		want []string
	}{
		{AgentSessionFollowOptions{Order: SessionsByLastActivityAt}, []string{"ses_2 ses_1", "ses_3 ses_2 ses_1", "ses_3 ses_2"}},
		{AgentSessionFollowOptions{Limit: Ptr(2)}, []string{"ses_3 ses_2 more", "ses_3 ses_2 more", "ses_4 ses_3 ses_2 more"}},
	} {
		var got []string
		for list, err := range sessions.Follow(context.Background(), tc.opts) {
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, s := range list.Sessions {
				ids = append(ids, s.ID)
			}
			if list.HasMore {
				ids = append(ids, "more")
			}
			got = append(got, strings.Join(ids, " "))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%+v: lists %q, want %q", tc.opts, got, tc.want)
		}
	}

	var kinds []string
	var end EndReason
	for u, err := range sessions.Watch(context.Background(), AgentSessionWatchOptions{Limit: Ptr(0)}) {
		if err != nil {
			t.Fatal(err)
		}
		if u.Synced != nil && (u.Synced.HasMore == nil || *u.Synced.HasMore) {
			t.Errorf("synced %+v", u.Synced)
		}
		kinds = append(kinds, string(u.Kind))
		end = u.EndReason
	}
	if want := []string{"session", "session", "synced", "session", "sessionDeleted", "sessionDeleted", "end"}; !slices.Equal(kinds[len(kinds)-len(want):], want) || end != EndDeleted {
		t.Errorf("updates %q, end %q", kinds, end)
	}
	if want := []string{"limit=50&order=lastActivityAt", "limit=50&order=lastActivityAt&since=a0", "limit=2", "limit=0"}; !slices.Equal(s.query, want) || s.paths[0] != "/v1/agents/agt_1/sessions/watch" {
		t.Errorf("requests %q %q, want %q", s.paths, s.query, want)
	}
}
