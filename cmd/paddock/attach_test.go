// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSendWithAttachments(t *testing.T) {
	f := newFake(t)
	f.env(t)
	dir := t.TempDir()
	shot, log, odd, notes := filepath.Join(dir, "shot.png"), filepath.Join(dir, "build.log"), filepath.Join(dir, "a=b"), filepath.Join(dir, "Notes.LOG")
	for path, data := range map[string]string{shot: "PNG", log: "line 1\n", odd: "odd", notes: "n"} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const id = "msg_01jexample00000000000000000"
	want := []struct{ name, mediaType, data string }{
		{"shot.png", "image/png", "PNG"},
		{"build.log", "text/x-log", "line 1\n"},
		{"a=b", "application/octet-stream", "odd"},
		{"Notes.LOG", "text/plain", "n"},
	}
	at := "/v1/sessions/ses_1/messages/" + id + "/attachments/"
	named := make([]string, len(want))
	for i, w := range want {
		named[i] = fmt.Sprintf(`{"name":%q,"mediaType":%q,"size":%d,"sha256":"ab"}`, w.name, w.mediaType, len(w.data))
		f.on("PUT "+at+w.name, 200, named[i])
	}
	f.on("POST /v1/sessions/ses_1/messages", 200, receiptJSON)
	r := run(t, "sessions", "send", "ses_1", "What is wrong here?", "--message-id", id, "--attach", shot, "--attach", log+"=text/x-log", "--attach", odd, "--attach", notes)
	if r.code != 0 || r.stdout != "queued msg_1 in ses_1\n" {
		t.Fatalf("send: %+v", r)
	}
	requests := f.requests()
	if last := requests[len(requests)-1].body; len(requests) != 5 || !strings.Contains(last, `"text":"What is wrong here?"`) ||
		!strings.Contains(last, `"attachments":[`+strings.Join(named, ",")+`]`) {
		t.Fatalf("requests %+v", requests)
	}
	for i, w := range want {
		if put := requests[i]; put.path != at+w.name || put.contentType != w.mediaType || put.body != w.data {
			t.Errorf("attachment %d %+v, want %+v", i, put, w)
		}
	}

	if r := run(t, "sessions", "send", "ses_1", "hi", "--attach", filepath.Join(dir, "missing.png")); r.code == 0 || !strings.Contains(r.stderr, "--attach") {
		t.Fatalf("send a missing file: %+v", r)
	}
}

func TestReadAttachment(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.handle("GET /v1/sessions/ses_1/messages/msg_1/attachments/shot.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("PNG bytes"))
	})
	if r := run(t, "sessions", "attachment", "ses_1", "msg_1", "shot.png"); r.code != 0 || r.stdout != "PNG bytes" {
		t.Fatalf("attachment: %+v", r)
	}
	out := filepath.Join(t.TempDir(), "copy.png")
	if r := run(t, "sessions", "attachment", "ses_1", "msg_1", "shot.png", "--output", out); r.code != 0 || r.stdout != "" {
		t.Fatalf("attachment --output: %+v", r)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "PNG bytes" {
		t.Fatalf("written %q %v", b, err)
	}
	f.on("GET /v1/sessions/ses_1/messages/msg_1/attachments/gone.png", 409,
		`{"error":{"code":"conflict","message":"the attachment's file changed after the send","details":{"reason":"attachment_changed"}}}`)
	if r := run(t, "sessions", "attachment", "ses_1", "msg_1", "gone.png"); r.code != 1 || !strings.Contains(r.stderr, "conflict") {
		t.Fatalf("a changed attachment: %+v", r)
	}
}
