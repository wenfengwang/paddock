// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
)

type sentRequest struct {
	method, path, contentType, author, body string
}

// attachmentServer takes a message's files and the message; the first request of each method fails.
func attachmentServer(t *testing.T, sent *[]sentRequest) *Client {
	return newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		first := !slices.ContainsFunc(*sent, func(s sentRequest) bool { return s.method == r.Method })
		*sent = append(*sent, sentRequest{r.Method, r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Paddock-Author"), string(b)})
		switch {
		case r.Header.Get("Idempotency-Key") != "":
			t.Errorf("%s %s has a key", r.Method, r.URL.Path)
		case first:
			writeError(w, http.StatusInternalServerError, "internal")
		case r.Method == http.MethodPut:
			writeJSON(w, 200, map[string]any{"name": path.Base(r.URL.Path), "mediaType": r.Header.Get("Content-Type"), "size": len(b), "sha256": "of " + string(b)})
		default:
			writeJSON(w, 200, map[string]any{"messageId": "msg_1", "sessionId": "ses_1", "session": map[string]any{"id": "ses_1"}, "created": true})
		}
	}), Options{})
}

func TestASendWritesItsFilesThenTheMessageThatNamesThem(t *testing.T) {
	var sent []sentRequest
	c := attachmentServer(t, &sent)
	files := []AttachmentInput{{Name: "shot.png", MediaType: "image/png", Data: []byte("PNG")}, {Name: "résumé.txt", Data: []byte("plain")}}
	if _, err := c.Session("ses_1").Send(context.Background(), SessionMessage{Text: "look", Attachments: files}, WithAuthor(Author{ID: "u1", Name: Ptr("Ann")})); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Message struct {
			MessageID, Text string
			Attachments     []WrittenAttachment
		}
	}
	if err := json.Unmarshal([]byte(sent[len(sent)-1].body), &body); err != nil {
		t.Fatal(err)
	}
	m := body.Message
	if !idPattern.MatchString(m.MessageID) || m.Text != "look" || !slices.Equal(m.Attachments, []WrittenAttachment{
		{Name: "shot.png", MediaType: "image/png", Size: 3, Sha256: "of PNG"},
		{Name: "résumé.txt", MediaType: "application/octet-stream", Size: 5, Sha256: "of plain"},
	}) {
		t.Fatalf("message %+v", m)
	}
	const ann = `{"id":"u1","name":"Ann"}`
	at := "/v1/sessions/ses_1/messages"
	shot := sentRequest{"PUT", at + "/" + m.MessageID + "/attachments/shot.png", "image/png", ann, "PNG"}
	message := sentRequest{"POST", at, "application/json", ann, sent[len(sent)-1].body}
	want := []sentRequest{shot, shot, {"PUT", path.Dir(shot.path) + "/résumé.txt", "application/octet-stream", ann, "plain"}, message, message}
	if !slices.Equal(sent, want) {
		t.Fatalf("sent %+v, want %+v", sent, want)
	}
}

func TestACreateWritesItsMessagesFilesBelowTheAgent(t *testing.T) {
	var sent []sentRequest
	c := attachmentServer(t, &sent)
	id := "msg_01"
	req := CreateSessionRequest{ExternalID: Ptr("thread_1"), Message: &SessionMessage{MessageID: &id, Attachments: []AttachmentInput{{Name: "spec.pdf", MediaType: "application/pdf", Data: []byte("%PDF")}}}}
	if _, err := c.Agent("agt_1").Sessions.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	last := sent[len(sent)-1]
	if sent[0].path != "/v1/agents/agt_1/messages/msg_01/attachments/spec.pdf" || last.path != "/v1/agents/agt_1/sessions" ||
		!strings.Contains(last.body, `"externalId":"thread_1"`) || !strings.Contains(last.body, `"attachments":[{"name":"spec.pdf"`) {
		t.Fatalf("sent %+v", sent)
	}
}

func TestAMessageWhoseFileIsRefusedIsNotSent(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large")
	}), Options{})
	_, err := c.Session("ses_1").Send(context.Background(), SessionMessage{Text: "look", Attachments: []AttachmentInput{{Name: "big", Data: []byte("x")}}})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("a refused file: %v", err)
	}
	_, err = c.Session("ses_1").Send(context.Background(), SessionMessage{Attachments: make([]AttachmentInput, 11)})
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || *apiErr.Details.Field != "attachments" {
		t.Fatalf("eleven files: %v", err)
	}
}

func TestASendWithoutFilesIsOneRequest(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, _ := io.ReadAll(r.Body); r.Method != http.MethodPost || strings.Contains(string(b), "attachments") {
			t.Errorf("%s %s %s", r.Method, r.URL.Path, b)
		}
		writeJSON(w, 200, map[string]any{"messageId": "msg_1", "sessionId": "ses_1"})
	}), Options{})
	if _, err := c.Session("ses_1").Send(context.Background(), SessionMessage{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
}

func TestReadAttachment(t *testing.T) {
	var ranges []string
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/v1/sessions/ses_1/messages/msg_1/attachments/my%20shot.png" {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		ranges = append(ranges, r.Header.Get("Range"))
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 1-2/3")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("NG"))
			return
		}
		w.Write([]byte("PNG"))
	}), Options{})
	ctx := context.Background()
	ses := c.Session("ses_1")
	if b, err := ses.ReadAttachment(ctx, "msg_1", "my shot.png", ReadOptions{}); err != nil || string(b.Data) != "PNG" || b.Size != 3 || b.Range != nil {
		t.Fatalf("read %+v %v", b, err)
	}
	if b, err := ses.ReadAttachment(ctx, "msg_1", "my shot.png", ReadOptions{Range: ByteRange(1, 2)}); err != nil || string(b.Data) != "NG" ||
		b.Size != 3 || *b.Range != (ServedRange{1, 2}) {
		t.Fatalf("ranged read %+v %v", b, err)
	}
	if len(ranges) != 2 || ranges[0] != "" || ranges[1] != "bytes=1-2" {
		t.Fatalf("ranges %q", ranges)
	}
	_, err := ses.ReadAttachment(ctx, "msg_1", "other.png", ReadOptions{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("a missing attachment: %v", err)
	}
}
