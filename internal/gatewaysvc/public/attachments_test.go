// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

type part struct {
	name, mediaType string
	data            []byte
}

// upload writes a file for a message of a session, or for the first one that an agent gets with a new session.
func (e *env) upload(to, messageID string, p part, opts ...opt) resp {
	e.t.Helper()
	if p.mediaType != "" {
		opts = append(opts, header("Content-Type", p.mediaType))
	}
	return e.do("PUT", "/v1/"+to+"/messages/"+messageID+"/attachments/"+url.PathEscape(p.name), string(p.data), opts...)
}

// message is a body whose message has files, which are written before.
func (e *env) message(to, messageID, text, rest string, parts ...part) string {
	e.t.Helper()
	var files []string
	for _, p := range parts {
		r := e.upload(to, messageID, p)
		e.want(r, 200, "")
		files = append(files, string(r.raw))
	}
	return `{` + rest + `"message":{"messageId":"` + messageID + `","text":"` + text + `","attachments":[` + strings.Join(files, ",") + `]}}`
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var png = []byte("\x89PNG\r\n\x1a\nfake image bytes")

func (e *env) raw(method, path string, opts ...opt) (int, http.Header, []byte) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.ctx, method, e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	asKey(req)
	for _, o := range opts {
		o(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, b
}

func TestSendWithAttachments(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"k"}`).session()
	msg := ids.New("msg")
	pdf := []byte("%PDF-1.7 fake")
	head := e.head()
	shot, spec := part{"shot.png", "image/PNG", png}, part{"spec.pdf", "Application/PDF; name=\"spec.pdf\"", pdf}
	body := e.message("sessions/"+s, msg, "Look", "", shot, spec)
	r := e.do("POST", "/v1/sessions/"+s+"/messages", body)
	e.want(r, 200, "")
	if r.str("messageId") != msg {
		t.Fatalf("receipt %s", r.raw)
	}
	files, wakes, writes := e.rt.snapshot()
	dir := "/home/user/workspace/.paddock/attachments/" + msg + "/"
	if !bytes.Equal(files[dir+"shot.png"], png) || !bytes.Equal(files[dir+"spec.pdf"], pdf) || wakes != 1 || writes != 2 {
		t.Fatalf("files %v wakes %d writes %d", len(files), wakes, writes)
	}
	evs := e.events()[head:]
	queued := storetest.JSON(evs[len(evs)-1].Data)
	for _, want := range []string{`"name":"shot.png"`, `"path":"` + dir + `shot.png"`, `"mediaType":"image/png"`, `"mediaType":"application/pdf"`, `"sha256":"` + sum(png) + `"`, fmt.Sprintf(`"size":%d`, len(pdf))} {
		if !strings.Contains(queued, want) {
			t.Fatalf("message.queued has no %s: %s", want, queued)
		}
	}
	if strings.Contains(queued, "fake image bytes") {
		t.Fatal("the log holds the attachment's bytes")
	}

	snap := e.do("GET", "/v1/sessions/"+s+"/view", "")
	e.want(snap, 200, "")
	if !strings.Contains(string(snap.raw), `"attachments":[{"name":"shot.png"`) || strings.Contains(string(snap.raw), `"deliveries"`) {
		t.Fatalf("the queued input has no attachments: %s", snap.raw)
	}
	e.startTurn(s, "trn_1")
	e.daemonEvent(s, "main", "trn_1", &corev1.EventData{Data: &corev1.EventData_MessageAccepted{
		MessageAccepted: &corev1.MessageAcceptedData{MessageId: msg, Deliveries: []string{"native", "path"}}}})
	turn := e.do("GET", "/v1/sessions/"+s+"/turns/trn_1", "")
	e.want(turn, 200, "")
	if !strings.Contains(string(turn.raw), `"deliveries":["native","path"]`) {
		t.Fatalf("the accepted input has no deliveries: %s", turn.raw)
	}

	head = e.head()
	if repeated := e.message("sessions/"+s, msg, "Look", "", shot, spec); repeated != body {
		t.Fatalf("the files of a retry are answered as %s, want %s", repeated, body)
	}
	again := e.do("POST", "/v1/sessions/"+s+"/messages", body)
	if again.status != 200 || again.str("messageId") != msg || e.head() != head {
		t.Fatalf("a retry %d %s", again.status, again.raw)
	}
	if _, _, w := e.rt.snapshot(); w != writes {
		t.Fatalf("a retry wrote files: %d writes", w)
	}
	other := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"other"}`).session()
	for what, r := range map[string]resp{
		"other bytes":           e.upload("sessions/"+s, msg, part{"shot.png", "image/png", []byte("other")}),
		"another media type":    e.upload("sessions/"+s, msg, part{"shot.png", "image/gif", png}),
		"another name":          e.upload("sessions/"+s, msg, part{"more.png", "image/png", png}),
		"another session":       e.upload("sessions/"+other, msg, shot),
		"a send of other bytes": e.do("POST", "/v1/sessions/"+s+"/messages", strings.Replace(body, sum(png), sum([]byte("other")), 1)),
	} {
		if r.status != 409 || !r.is("conflict(message_id_exists)") {
			t.Errorf("%s under the id of a message that was sent: %d %s", what, r.status, r.raw)
		}
	}
	if _, _, w := e.rt.snapshot(); w != writes {
		t.Fatal("a changed retry wrote files")
	}

	b, h, got := e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png")
	if b != 200 || !bytes.Equal(got, png) || h.Get("Content-Type") != "image/png" {
		t.Fatalf("read %d %s %q", b, h.Get("Content-Type"), got)
	}
	b, h, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png", header("Range", "bytes=0-3"))
	if b != 206 || !bytes.Equal(got, png[:4]) || h.Get("Content-Range") != fmt.Sprintf("bytes 0-3/%d", len(png)) {
		t.Fatalf("ranged read %d %q %s", b, got, h.Get("Content-Range"))
	}
	sender := e.token(s, []string{"sessions:send"}, e.clock.Now().Add(3600e9))
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/spec.pdf", bearer(sender)); b != 200 || !bytes.Equal(got, pdf) {
		t.Fatalf("a send-only token reads %d", b)
	}
	if b, _, _ = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/none.png"); b != 404 {
		t.Fatalf("a missing attachment %d", b)
	}
	if b, _, _ = e.raw("GET", "/v1/sessions/"+other+"/messages/"+msg+"/attachments/shot.png"); b != 404 {
		t.Fatalf("another session's message %d", b)
	}
	e.rt.mu.Lock()
	e.rt.files[dir+"shot.png"] = []byte("changed")
	delete(e.rt.files, dir+"spec.pdf")
	e.rt.mu.Unlock()
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png"); b != 409 || !strings.Contains(string(got), "attachment_changed") {
		t.Fatalf("a changed file %d %s", b, got)
	}
	if b, _, _ = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/spec.pdf"); b != 404 {
		t.Fatalf("a deleted file %d", b)
	}
	e.rt.mu.Lock()
	e.rt.files[dir+"shot.png"] = append(append([]byte{}, png...), "grown"...)
	e.rt.mu.Unlock()
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png"); b != 409 || !strings.Contains(string(got), "attachment_changed") {
		t.Fatalf("a grown file %d %s", b, got)
	}
	e.rt.mu.Lock()
	e.rt.files[dir+"shot.png"] = png
	e.rt.fail = codes.FailedPrecondition
	e.rt.mu.Unlock()
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png"); b != 409 || !strings.Contains(string(got), "attachment_changed") {
		t.Fatalf("a file that is no longer a regular file %d %s", b, got)
	}
	e.rt.mu.Lock()
	prior := e.rt.state
	e.rt.state, e.rt.fail = "asleep", codes.Unavailable
	e.rt.mu.Unlock()
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png"); b != 503 || !strings.Contains(string(got), "provider_unreachable") {
		t.Fatalf("a read whose wake fails %d %s", b, got)
	}
	e.rt.mu.Lock()
	e.rt.state = "awake"
	e.rt.mu.Unlock()
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png"); b != 503 || !strings.Contains(string(got), `"disconnected"`) {
		t.Fatalf("a read of an awake sandbox that cannot be reached %d %s", b, got)
	}
	e.rt.mu.Lock()
	e.rt.state, e.rt.fail = prior, codes.OK
	e.rt.mu.Unlock()
	big := bytes.Repeat([]byte("b"), 3<<20)
	bigMsg := ids.New("msg")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", e.message("sessions/"+s, bigMsg, "x", "", part{"big.bin", "", big})), 200, "")
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+bigMsg+"/attachments/big.bin"); b != 200 || !bytes.Equal(got, big) {
		t.Fatalf("a read past the held range %d, %d bytes", b, len(got))
	}
	if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+bigMsg+"/attachments/big.bin", header("Range", "bytes=1-2097152")); b != 206 || !bytes.Equal(got, big[1:2097153]) {
		t.Fatalf("a long ranged read %d, %d bytes", b, len(got))
	}
	for _, h := range []string{"bytes=0-1,4-5", "items=0-3", "bytes=x-3"} {
		if b, _, got = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png", header("Range", h)); b != 200 || !bytes.Equal(got, png) {
			t.Fatalf("Range %q is ignored like a file read's, got %d", h, b)
		}
	}
	if b, _, _ = e.raw("GET", "/v1/sessions/"+s+"/messages/"+msg+"/attachments/shot.png", header("Range", fmt.Sprintf("bytes=%d-", len(png)))); b != 416 {
		t.Fatalf("a range past the end %d", b)
	}
}

func TestInvalidSendWithAttachmentsWritesNothing(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"k"}`).session()
	head := e.head()
	_, wakes0, writes0 := e.rt.snapshot()
	msg := ids.New("msg")
	with := `"messageId":"` + msg + `","attachments":[{"name":"a.txt","mediaType":"text/plain","size":1,"sha256":"` + sum([]byte("x")) + `"}]`
	long, _ := json.Marshal(strings.Repeat("x", 100<<10+1))
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"text":`+string(long)+`,`+with+`}}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"k2","harness":"nope","message":{"text":"x",`+with+`}}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"cwd":"a\u0000b","message":{"text":"x",`+with+`}}`), 400, "invalid_request")
	stranger := header("Authorization", "Bearer nope")
	if r := e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"text":"x",`+with+`}}`, stranger); r.status != 401 {
		t.Fatalf("an unauthenticated send %d", r.status)
	}
	if r := e.upload("sessions/"+s, msg, part{"a.txt", "", []byte("x")}, stranger); r.status != 401 {
		t.Fatalf("an unauthenticated upload %d", r.status)
	}
	if e.head() != head {
		t.Fatal("an invalid send appended")
	}
	if _, wakes, writes := e.rt.snapshot(); wakes != wakes0 || writes != writes0 {
		t.Fatalf("an invalid send woke the sandbox %d times and wrote %d files", wakes-wakes0, writes-writes0)
	}
}

func TestSendAttachmentsRefused(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"k"}`).session()
	msg := ids.New("msg")
	fact := func(name, mediaType string, size int) string {
		return fmt.Sprintf(`{"name":%q,"mediaType":%q,"size":%d,"sha256":%q}`, name, mediaType, size, sum(nil))
	}
	send := func(facts ...string) resp {
		return e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"messageId":"`+msg+`","text":"x","attachments":[`+strings.Join(facts, ",")+`]}}`)
	}
	var eleven []string
	for i := range 11 {
		eleven = append(eleven, fact(fmt.Sprintf("f%d.txt", i), "text/plain", 1))
	}
	head := e.head()
	e.want(send(eleven...), 400, "invalid_request")
	e.want(send(fact("a.txt", "", 1), fact("a.txt", "", 1)), 400, "invalid_request")
	for _, name := range []string{"", ".", "..", "a/b", strings.Repeat("n", 256)} {
		e.want(send(fact(name, "", 1)), 400, "invalid_request")
	}
	e.want(send(fact("a.bin", "nonsense", 1)), 400, "invalid_request")
	e.want(send(fact("a.bin", "", -1)), 400, "invalid_request")
	e.want(send(strings.Replace(fact("a.bin", "", 1), sum(nil), "E3B0", 1)), 400, "invalid_request")
	e.want(send(fact("big.bin", "", 20<<20+1)), 413, "payload_too_large")
	e.want(send(fact("a.bin", "", 18<<20), fact("b.bin", "", 15<<20)), 413, "payload_too_large")
	nameless := `{"message":{"text":"x","attachments":[` + fact("a.txt", "", 1) + `]}}`
	for _, path := range []string{"/v1/sessions/" + s + "/messages", "/v1/agents/" + e.agent + "/sessions"} {
		r := e.do("POST", path, nameless)
		e.want(r, 400, "invalid_request")
		if !strings.Contains(string(r.raw), `"field":"messageId"`) {
			t.Fatalf("attachments without a message id: %s", r.raw)
		}
	}
	form := header("Content-Type", "multipart/form-data; boundary=b")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", "--b\r\nContent-Disposition: form-data; name=\"message\"\r\n\r\n{}\r\n--b--\r\n", form), 400, "invalid_request")

	for _, name := range []string{"a/b", "a\x00b", "\xff", strings.Repeat("n", 256)} {
		e.want(e.upload("sessions/"+s, msg, part{name, "", []byte("x")}), 400, "invalid_request")
	}
	e.want(e.upload("sessions/"+s, "msg_1", part{"a.txt", "", []byte("x")}), 400, "invalid_request")
	e.want(e.upload("sessions/"+s, msg, part{"a.bin", "nonsense", []byte("x")}), 400, "invalid_request")
	big := bytes.Repeat([]byte("x"), 20<<20+1)
	r := e.upload("sessions/"+s, msg, part{"big.bin", "", big})
	e.want(r, 413, "payload_too_large")
	if !bytes.Contains(r.raw, []byte("big.bin")) {
		t.Fatalf("which attachment is too large: %s", r.raw)
	}
	if e.head() != head {
		t.Fatal("a refused send appended")
	}
	if _, wakes, w := e.rt.snapshot(); w != 0 || wakes != 0 {
		t.Fatal("a refused upload wrote a file, or woke the sandbox")
	}

	octet := e.do("POST", "/v1/sessions/"+s+"/messages", e.message("sessions/"+s, msg, "x", "", part{"blob", "", []byte("x")}, part{"none", "", nil}))
	e.want(octet, 200, "")
	if !strings.Contains(storetest.JSON(e.events()[len(e.events())-1].Data), `"application/octet-stream"`) {
		t.Fatal("an attachment without a type is not application/octet-stream")
	}
	files, _, _ := e.rt.snapshot()
	if none, ok := files["/home/user/workspace/.paddock/attachments/"+msg+"/none"]; len(files) != 2 || !ok || len(none) != 0 {
		t.Fatalf("an empty file is not among %v", files)
	}

	head = e.head()

	for _, c := range []struct {
		state  string
		fail   codes.Code
		status int
		code   string
	}{
		{"lost", codes.OK, 409, "conflict(sandbox_lost)"},
		{"asleep", codes.Unavailable, 503, "unavailable"},
		{"asleep", codes.DeadlineExceeded, 503, "unavailable"},
		{"awake", codes.ResourceExhausted, 507, "insufficient_storage"},
		{"awake", codes.FailedPrecondition, 409, "conflict(file_type)"},
		{"awake", codes.NotFound, 409, "conflict(file_type)"}, // .paddock is a file
		{"awake", codes.Internal, 500, "internal"},
	} {
		e.rt.mu.Lock()
		e.rt.state, e.rt.fail = c.state, c.fail
		e.rt.mu.Unlock()
		e.want(e.upload("sessions/"+s, ids.New("msg"), part{"a.txt", "", []byte("x")}), c.status, c.code)
	}
	if e.head() != head {
		t.Fatal("a failed upload appended")
	}
}

// TestTwoWholeSendsOfOneMessageAtOnce has a client give up on an upload whose sandbox is slow to wake, and begin again.
func TestTwoWholeSendsOfOneMessageAtOnce(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"k"}`).session()
	block := make(chan struct{})
	e.rt.mu.Lock()
	e.rt.block = block
	e.rt.mu.Unlock()
	msg, head := ids.New("msg"), e.head()
	var wg sync.WaitGroup
	res := make([]resp, 2)
	for i := range res {
		wg.Go(func() {
			res[i] = e.do("POST", "/v1/sessions/"+s+"/messages", e.message("sessions/"+s, msg, "x", "", part{"a.txt", "", []byte("x")}))
		})
	}
	for held := 0; held < 2; {
		e.rt.mu.Lock()
		held = e.rt.held
		e.rt.mu.Unlock()
	}
	close(block)
	wg.Wait()
	for _, r := range res {
		e.want(r, 200, "")
	}
	if res[0].str("messageId") != msg || string(res[0].raw) != string(res[1].raw) {
		t.Fatalf("the two sends got %s and %s", res[0].raw, res[1].raw)
	}
	if evs := e.events()[head:]; len(evs) != 1 || evs[0].Type != "message.queued" {
		t.Fatalf("the two sends appended %v", evs)
	}
}

// TestAnUploadThatEndsAfterItsMessageWasSent has the first of two uploads end last, when the message names the file of the second.
func TestAnUploadThatEndsAfterItsMessageWasSent(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"k"}`).session()
	for name, late := range map[string]string{"the same bytes": "what the user attached", "other bytes": "what the app made anew"} {
		msg := ids.New("msg")
		first, more := io.Pipe()
		slow := make(chan *http.Response)
		path := "/v1/sessions/" + s + "/messages/" + msg + "/attachments/a.txt"
		go func() {
			req, _ := http.NewRequestWithContext(e.ctx, "PUT", e.srv.URL+path, first)
			asKey(req)
			req.Header.Set("Content-Type", "text/plain")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
			}
			slow <- res
		}()
		io.WriteString(more, late[:4])
		body := e.message("sessions/"+s, msg, "x", "", part{"a.txt", "text/plain", []byte("what the user attached")})
		e.want(e.do("POST", "/v1/sessions/"+s+"/messages", body), 200, "")
		read := func(when string) {
			if status, _, got := e.raw("GET", path); status != 200 || string(got) != "what the user attached" {
				t.Fatalf("%s: the message's file is %d %q %s", name, status, got, when)
			}
		}
		read("before the slow upload has ended")
		io.WriteString(more, late[4:])
		more.Close()
		res := <-slow
		answer, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if same := late == "what the user attached"; same != (res.StatusCode == 200) || same != strings.Contains(string(answer), sum([]byte(late))) ||
			!same && !strings.Contains(string(answer), "message_id_exists") {
			t.Fatalf("%s: the slow upload got %d %s", name, res.StatusCode, answer)
		}
		read("after the slow upload has ended")
	}
}

func TestAttachmentSendsWithOneConnection(t *testing.T) {
	e := newEnv(t, 1)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"k"}`).session()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	e.ctx = ctx
	var wg sync.WaitGroup
	res := make([]resp, 3)
	for i := range res {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i] = e.do("POST", "/v1/sessions/"+s+"/messages", e.message("sessions/"+s, ids.New("msg"), "x", "", part{"a.txt", "", []byte("x")}))
		}()
	}
	wg.Wait()
	for _, r := range res {
		e.want(r, 200, "")
	}
	if _, wakes, writes := e.rt.snapshot(); wakes == 0 || writes != 3 {
		t.Fatalf("wakes %d writes %d", wakes, writes)
	}
}

func TestCreateWithAttachments(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	msg, first := ids.New("msg"), "agents/"+e.agent
	body := e.message(first, msg, "", `"externalId":"k","cwd":"/srv/repo",`, part{"shot.png", "image/png", png})
	r := e.do("POST", "/v1/agents/"+e.agent+"/sessions", body)
	e.want(r, 200, "")
	if r.str("messageId") != msg || r.body["created"] != true || r.body["session"].(map[string]any)["cwd"] != "/srv/repo" {
		t.Fatalf("create %s", r.raw)
	}
	files, _, _ := e.rt.snapshot()
	if !bytes.Equal(files["/home/user/workspace/.paddock/attachments/"+msg+"/shot.png"], png) {
		t.Fatal("the first message's attachment was not written")
	}
	if repeated := e.message(first, msg, "", `"externalId":"k","cwd":"/srv/repo",`, part{"shot.png", "image/png", png}); repeated != body {
		t.Fatalf("the file of a retried create is answered as %s, want %s", repeated, body)
	}
	again := e.do("POST", "/v1/agents/"+e.agent+"/sessions", body)
	if again.status != 200 || again.body["created"] != false || again.str("messageId") != msg {
		t.Fatalf("a retried create %s", again.raw)
	}
	body = e.message(first, ids.New("msg"), "more", `"externalId":"k","cwd":"/elsewhere",`, part{"a.txt", "", []byte("x")})
	found := e.do("POST", "/v1/agents/"+e.agent+"/sessions", body)
	e.want(found, 200, "")
	if found.body["created"] != false || found.session() != r.session() || found.body["session"].(map[string]any)["cwd"] != "/srv/repo" {
		t.Fatalf("create with an existing external id: %s", found.raw)
	}
	narrowed := e.token(r.session(), []string{"sessions:manage"}, time.Time{})
	e.want(e.upload(first, ids.New("msg"), part{"a.txt", "", []byte("x")}, bearer(narrowed)), 403, "forbidden")
	e.want(e.upload("sessions/"+r.session(), ids.New("msg"), part{"a.txt", "", []byte("x")}, bearer(narrowed)), 200, "")

	e.rt.mu.Lock()
	e.rt.state = "lost"
	e.rt.mu.Unlock()
	head := e.head()
	e.want(e.upload(first, ids.New("msg"), part{"a.txt", "", []byte("x")}), 409, "conflict(sandbox_lost)")
	if e.head() != head {
		t.Fatal("a failed upload made a session")
	}
}
