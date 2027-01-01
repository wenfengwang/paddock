// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func apiFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "fixtures", name))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func sseFrames(t *testing.T, w http.ResponseWriter, frames ...string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	for i, name := range frames {
		data := apiFixture(t, name)
		var head struct {
			Kind string `json:"kind"`
		}
		json.Unmarshal([]byte(data), &head)
		fmt.Fprintf(w, "event: %s\nid: c%d\ndata: %s\n\n", head.Kind, i+1, data)
	}
}

func TestSessionViewCommands(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("GET /v1/sessions/ses_1", 200, sessionJSON)
	r := run(t, "sessions", "get", "ses_1", "--json")
	if req := f.requests()[0]; r.code != 0 || req.query != "" || strings.Contains(r.stdout, `"turns": [`) || !strings.Contains(r.stdout, `"summary"`) {
		t.Fatalf("get: %+v %+v", r, req)
	}
	f.on("GET /v1/sessions/ses_1/view", 200, apiFixture(t, "SessionSnapshot/running.json"))
	r = run(t, "sessions", "snapshot", "ses_1", "--turns", "2")
	if req := f.requests()[len(f.requests())-1]; r.code != 0 || req.query != "turns=2" || !strings.Contains(r.stdout, "state") || !strings.Contains(r.stdout, "turn ") ||
		!strings.Contains(r.stdout, "cursor: ") {
		t.Fatalf("snapshot: %+v %+v", r, req)
	}
	if r := run(t, "sessions", "snapshot", "ses_1", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"turns": [`) || !strings.Contains(r.stdout, `"cursor": `) {
		t.Fatalf("snapshot --json: %+v", r)
	}

	f.on("GET /v1/sessions/ses_1/history", 200, apiFixture(t, "TurnPage/child.json"))
	r = run(t, "sessions", "history", "ses_1", "--thread", "thr_1", "--cursor", "tc_9", "--limit", "3")
	if req := f.requests()[len(f.requests())-1]; r.code != 0 || req.query != "cursor=tc_9&limit=3&threadId=thr_1" || !strings.Contains(r.stdout, "turn ") {
		t.Fatalf("history: %+v %+v", r, req)
	}

	busy := false
	f.handle("GET /v1/sessions/ses_1/watch", func(w http.ResponseWriter, r *http.Request) {
		if busy {
			busy = false
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":"unavailable","message":"starting","retryable":true,"details":{}}}`)
			return
		}
		sseFrames(t, w, "SessionWatchFrame/snapshot.json", "SessionWatchFrame/item.json", "SessionWatchFrame/synced.json", "SessionWatchFrame/end.json")
	})
	r = run(t, "sessions", "watch", "ses_1", "--since", "c0", "--json")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if req := f.requests()[len(f.requests())-1]; r.code != 0 || req.query != "since=c0" || len(lines) != 6 ||
		!strings.Contains(lines[0], `"kind":"connection"`) || !strings.Contains(lines[2], `"kind":"snapshot"`) || !strings.Contains(lines[3], `"kind":"item"`) ||
		!strings.Contains(lines[5], `"reason":"deleted"`) {
		t.Fatalf("watch: %+v %+v", r, req)
	}
	busy = true
	if r := run(t, "sessions", "watch", "ses_1"); r.code != 0 || !strings.Contains(r.stdout, "synced ") || !strings.Contains(r.stderr, "the watch ended: deleted") ||
		!strings.Contains(r.stderr, "[connecting]\n[reconnecting: 503 unavailable: starting") {
		t.Fatalf("watch: %+v", r)
	}

	f.on("PATCH /v1/sessions/ses_1", 200, sessionJSON)
	if r := run(t, "sessions", "metadata", "set", "ses_1", "title=Fix login", "old="); r.code != 0 ||
		f.requests()[len(f.requests())-1].body != `{"metadata":{"old":null,"title":"Fix login"}}` {
		t.Fatalf("metadata set: %+v %s", r, f.requests()[len(f.requests())-1].body)
	}

	f.on("GET /v1/projects/prj_test/sessions", 200, `{"data":[`+sessionJSON+`],"nextCursor":null}`)
	if r := run(t, "sessions", "list", "--agent", "agt_1", "--agent", "agt_2", "--order", "lastActivityAt"); r.code != 0 ||
		f.requests()[len(f.requests())-1].query != "agent=agt_1&agent=agt_2&order=lastActivityAt" || !strings.Contains(r.stdout, "LAST ACTIVITY") {
		t.Fatalf("list: %+v %+v", r, f.requests()[len(f.requests())-1])
	}
	if r := run(t, "sessions", "list", "--order", "newest"); r.code != 2 {
		t.Fatalf("list --order newest: %+v", r)
	}

	f.handle("GET /v1/agents/agt_1/watch", func(w http.ResponseWriter, r *http.Request) {
		sseFrames(t, w, "AgentWatchFrame/snapshot.json", "AgentWatchFrame/marker.json")
		fmt.Fprint(w, "event: end\ndata: {\"kind\":\"end\",\"reason\":\"deleted\"}\n\n")
	})
	if r := run(t, "agents", "watch", "agt_1"); r.code != 0 || !strings.Contains(r.stdout, "agent ") || !strings.Contains(r.stdout, "marker ") {
		t.Fatalf("agents watch: %+v", r)
	}

	f.handle("GET /v1/agents/agt_1/sessions/watch", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("since") != "" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"gone","details":{}}}`)
			return
		}
		if r.URL.RawQuery != "limit=0" {
			t.Errorf("sessions watch begins with more than the changes from now on: %q", r.URL.RawQuery)
		}
		sseFrames(t, w, "SessionsWatchFrame/session.json", "SessionsWatchFrame/session-deleted.json", "SessionsWatchFrame/synced.json")
	})
	r = run(t, "sessions", "watch", "--agent", "agt_1")
	if !strings.Contains(r.stdout, "session ses_01JEXAMPLE  agent agt_01JEXAMPLE  ") || !strings.Contains(r.stdout, "deleted") || !strings.Contains(r.stdout, "synced ") {
		t.Fatalf("sessions watch: %+v", r)
	}
	if r := run(t, "sessions", "watch"); r.code != 2 {
		t.Fatalf("sessions watch without SESSION or --agent: %+v", r)
	}
	if r := run(t, "sessions", "watch", "ses_1", "--agent", "agt_1"); r.code != 2 {
		t.Fatalf("sessions watch with SESSION and --agent: %+v", r)
	}
}

func TestMessageIDAndAttachmentsOnCreate(t *testing.T) {
	f := newFake(t)
	f.env(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "shot.png")
	os.WriteFile(file, []byte("PNG"), 0o644)
	if r := run(t, "sessions", "create", "agt_1", "--attach", file); r.code != 2 || len(f.requests()) != 0 {
		t.Fatalf("--attach without --message: %+v", r)
	}
	f.on("POST /v1/agents/agt_1/sessions", 200, `{"session":`+sessionJSON+`,"created":true,"messageId":"msg_01jexample00000000000000000"}`)
	f.on("PUT /v1/agents/agt_1/messages/msg_01jexample00000000000000000/attachments/shot.png", 200, `{"name":"shot.png","mediaType":"image/png","size":3,"sha256":"ab"}`)
	r := run(t, "sessions", "create", "agt_1", "--message", "look", "--message-id", "msg_01jexample00000000000000000", "--attach", file)
	reqs := f.requests()
	if r.code != 0 || len(reqs) != 2 || reqs[0].body != "PNG" || !strings.Contains(reqs[1].body, `"messageId":"msg_01jexample00000000000000000"`) ||
		!strings.Contains(reqs[1].body, `"attachments":[{"name":"shot.png"`) {
		t.Fatalf("create: %+v %+v", r, reqs)
	}
	f.on("POST /v1/sessions/ses_1/messages", 200, receiptJSON)
	if r := run(t, "sessions", "send", "ses_1", "again", "--message-id", "msg_01jexample00000000000000001"); r.code != 0 ||
		!strings.Contains(f.requests()[len(f.requests())-1].body, `"messageId":"msg_01jexample00000000000000001"`) {
		t.Fatalf("send: %+v", r)
	}
}
