// SPDX-License-Identifier: Apache-2.0

//go:build integration

package paddock

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type cutWatch struct {
	base    http.RoundTripper
	mu      sync.Mutex
	queries []string
	cut     bool
}

type cutBody struct {
	io.ReadCloser
	seen bytes.Buffer
	cut  bool
}

func (b *cutBody) Read(p []byte) (int, error) {
	if b.cut {
		return 0, errors.New("the connection dropped")
	}
	n, err := b.ReadCloser.Read(p)
	b.seen.Write(p[:n])
	b.cut = bytes.Contains(b.seen.Bytes(), []byte("event: synced"))
	return n, err
}

func (c *cutWatch) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err != nil || !strings.HasSuffix(r.URL.Path, "/watch") {
		return resp, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queries = append(c.queries, r.URL.RawQuery)
	if !c.cut {
		c.cut = true
		resp.Body = &cutBody{ReadCloser: resp.Body}
	}
	return resp, err
}

func says(it Item, text string) bool {
	return it.Message != nil && it.Message.Kind == MessageKindAssistantText && it.State == ItemStateComplete && it.Message.Text == text
}

func replied(u ViewUpdate, text string) bool {
	if u.Snapshot != nil {
		for _, turn := range u.Snapshot.Session.Turns {
			if slices.ContainsFunc(turn.Items, func(it Item) bool { return says(it, text) }) {
				return true
			}
		}
	}
	return u.Item != nil && says(u.Item.Item, text)
}

func TestIntegrationViewReadsAndWatches(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	a := bareAgent(t, c)
	created, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("claude-code"), Message: &SessionMessage{Text: "one"}})
	if err != nil {
		t.Fatal(err)
	}
	ses := c.Session(created.Session.ID)
	for {
		v, err := ses.View(ctx, ViewOptions{Turns: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(v.Turns) == 1 && slices.ContainsFunc(v.Turns[0].Items, func(it Item) bool { return says(it, "echo: one") }) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cut := &cutWatch{base: http.DefaultTransport}
	watcher := integrationClient(t, Options{HTTPClient: &http.Client{Transport: cut}})
	watcher.t.backoff = func(int, time.Duration) time.Duration { return 10 * time.Millisecond }
	var kinds []string
	sentTwo, sawTwo := false, false
	for u, err := range watcher.Session(ses.ID).Watch(ctx, WatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, string(u.Kind))
		if u.Connection != nil {
			kinds[len(kinds)-1] += " " + string(u.Connection.State)
		}
		if replied(u, "echo: one") && !sentTwo {
			sentTwo = true
			if _, err := ses.Send(ctx, SessionMessage{Text: "two"}); err != nil {
				t.Fatal(err)
			}
		}
		sawTwo = sawTwo || replied(u, "echo: two")
		if sawTwo && u.Turn != nil && u.Turn.Turn.ThreadID == "main" && u.Turn.Turn.EndedAt != nil {
			break
		}
	}
	cut.mu.Lock()
	queries := cut.queries
	cut.mu.Unlock()
	if len(queries) < 2 || queries[0] != "" || !strings.HasPrefix(queries[1], "since=") {
		t.Fatalf("watch queries %q", queries)
	}
	if kinds[0] != "connection connecting" || kinds[2] != "snapshot" || !strings.Contains(strings.Join(kinds, ","), "connection reconnecting,connection open") {
		t.Fatalf("updates %q", kinds)
	}

	snap, err := ses.View(ctx, ViewOptions{Turns: 1})
	if err != nil || snap.ID != ses.ID || len(snap.Turns) != 1 || snap.NextCursor == nil || len(snap.Threads) == 0 || snap.Threads[0].ID != "main" || snap.Cursor == "" {
		t.Fatalf("snapshot %+v %v", snap, err)
	}
	if snap.Summary.Running {
		t.Fatalf("summary %+v", snap.Summary)
	}
	page, err := ses.HistoryPage(ctx, HistoryOptions{ListOptions: ListOptions{Cursor: *snap.NextCursor, Limit: 5}})
	if err != nil || len(page.Turns) != 1 || page.NextCursor != nil || page.Turns[0].ID == snap.Turns[0].ID {
		t.Fatalf("history %+v %v", page, err)
	}
	if latest, err := ses.HistoryPage(ctx, HistoryOptions{ThreadID: "main"}); err != nil || len(latest.Turns) != 2 {
		t.Fatalf("latest page %+v %v", latest, err)
	}
	turn, err := ses.GetTurn(ctx, page.Turns[0].ID)
	if err != nil || turn.ID != page.Turns[0].ID || len(turn.Items) == 0 {
		t.Fatalf("turn %+v %v", turn, err)
	}
	if th, err := ses.GetThread(ctx, "main"); err != nil || th.ID != "main" {
		t.Fatalf("thread %+v %v", th, err)
	}
	_, err = ses.GetTask(ctx, "task-none")
	wantCode(t, err, ErrorCodeNotFound)

	if _, err := ses.Send(ctx, SessionMessage{Text: "three"}); err != nil {
		t.Fatal(err)
	}
	resumed := []string{}
	for u, err := range ses.Watch(ctx, WatchOptions{Since: snap.Cursor}) {
		if err != nil {
			t.Fatal(err)
		}
		resumed = append(resumed, string(u.Kind))
		if replied(u, "echo: three") {
			break
		}
	}
	for _, k := range resumed {
		if k == "snapshot" {
			t.Fatalf("a resumed watch sent a snapshot: %q", resumed)
		}
	}

	agentKinds := []string{}
	for u, err := range c.Agent(a.ID).Watch(ctx, AgentWatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		agentKinds = append(agentKinds, string(u.Kind))
		if u.Kind == "synced" {
			break
		}
	}
	if !slices.Contains(agentKinds, "snapshot") {
		t.Fatalf("agent watch %q", agentKinds)
	}

	sessions := c.Agent(a.ID).Sessions
	var cursor Cursor
	for u, err := range sessions.Watch(ctx, AgentSessionWatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if u.Kind == "synced" && cursor == "" {
			if _, err := ses.Update(ctx, UpdateMetadataRequest{Metadata: map[string]any{"title": "renamed"}}); err != nil {
				t.Fatal(err)
			}
		}
		if u.Session != nil && u.Session.Session.ID == ses.ID && u.Session.Session.Metadata["title"] == "renamed" {
			cursor = u.Cursor()
			break
		}
	}
	if cursor == "" {
		t.Fatal("the session watch missed the rename")
	}
	other, err := c.Agent(a.ID).Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("claude-code")})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for u, err := range sessions.Watch(ctx, AgentSessionWatchOptions{Since: cursor}) {
		if err != nil {
			t.Fatal(err)
		}
		found = found || (u.Session != nil && u.Session.Session.ID == other.Session.ID)
		if u.Kind == "synced" {
			break
		}
	}
	if !found {
		t.Fatal("the resumed session watch missed the new session")
	}
}
