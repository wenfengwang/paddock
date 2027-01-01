// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// sender posts to the addresses of an inbox over HTTP.
type sender struct {
	e   *env
	url string
	c   *http.Client
}

func (e *env) sender(svc *inbox.Service) *sender {
	srv := httptest.NewServer(svc)
	e.t.Cleanup(srv.Close)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: wait}
	return &sender{e: e, url: srv.URL, c: c}
}

type reply struct {
	status int
	header http.Header
	body   string
	took   time.Duration
}

func (s *sender) do(method, address string, header http.Header, body io.Reader) reply {
	s.e.t.Helper()
	req, err := http.NewRequest(method, s.url+strings.TrimPrefix(address, publicURL), body)
	if err != nil {
		s.e.t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	start := time.Now()
	resp, err := s.c.Do(req)
	if err != nil {
		s.e.t.Fatalf("%s: %v", method, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		s.e.t.Fatal(err)
	}
	return reply{resp.StatusCode, resp.Header, string(b), time.Since(start)}
}

// patience is how long a sender waits at least: an answer that takes longer may be the empty one.
const patience = 1900 * time.Millisecond

// within repeats a request until its answer comes in less than d: on a busy machine one may take longer.
func within(d time.Duration, do func() reply) reply {
	for end := time.Now().Add(wait); ; {
		if r := do(); r.took < d || time.Now().After(end) {
			return r
		}
	}
}

// serve answers every event the daemon gets with f, until the test ends.
func (d *daemon) serve(f func(*linkv1.InboxEvent) []result) {
	go func() {
		for {
			select {
			case fr := <-d.frames:
				if ev := fr.GetInboxEvent(); ev != nil {
					_, _ = d.svc.FinishRun(context.Background(), d.e.agent, finished(ev, f(ev)...))
				}
			case err := <-d.end:
				d.end <- err
				return
			}
		}
	}()
}

func TestEveryMethodOfAnAddress(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	ran := make(chan string, 16)
	e.connect().serve(func(ev *linkv1.InboxEvent) []result {
		ran <- fmt.Sprintf("%s question=%v", ev.GetRequest().GetMethod(), ev.GetQuestion())
		return []result{answers(202, "text/plain", "from the function")}
	})
	s := e.sender(e.svc)
	for method, want := range map[string]string{
		http.MethodPost: "POST question=false", http.MethodPut: "PUT question=false", http.MethodPatch: "PATCH question=false", http.MethodDelete: "DELETE question=false",
		http.MethodGet: "GET question=true", http.MethodOptions: "OPTIONS question=true",
	} {
		var got string
		r := within(patience, func() reply {
			r := s.do(method, e.url("github"), nil, nil)
			got = <-ran
			return r
		})
		if r.status != 202 || r.body != "from the function" {
			t.Errorf("%s = %d %q", method, r.status, r.body)
		}
		if got != want {
			t.Errorf("%s ran %q, want %q", method, got, want)
		}
	}
	n := len(e.eventsOf("github"))
	if r := s.do(http.MethodHead, e.url("github"), nil, nil); r.status != 200 {
		t.Errorf("HEAD = %d", r.status)
	}
	if r := s.do(http.MethodTrace, e.url("github"), nil, nil); r.status != 405 || r.header.Get("Allow") == "" {
		t.Errorf("TRACE = %d, Allow %q", r.status, r.header.Get("Allow"))
	}
	if got := len(e.eventsOf("github")); got != n {
		t.Errorf("HEAD and TRACE stored %d events", got-n)
	}
}

func TestWhatTheSenderGets(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	for name, c := range map[string]struct {
		results []result
		status  int
		body    string
		event   string
	}{
		"the function's response":     {[]result{answers(201, "application/json", `{"ok":true}`)}, 201, `{"ok":true}`, "done"},
		"an error status is a result": {[]result{answers(401, "text/plain", "bad signature")}, 401, "bad signature", "done"},
		"a server error as well":      {[]result{answers(503, "text/plain", "later")}, 503, "later", "done"},
		"no response":                 {nil, 200, "", "done"},
		"no content":                  {[]result{answers(204, "", "")}, 204, "", "done"},
		"it threw":                    {[]result{fails("TypeError: x")}, 200, "", "failed"},
		"a redirect is an error":      {[]result{answers(302, "", "")}, 200, "", "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			d := e.connect()
			defer d.close()
			d.serve(func(*linkv1.InboxEvent) []result { return c.results })
			s := e.sender(e.svc)
			r := within(patience, func() reply { return s.do(http.MethodPost, e.url("github"), nil, strings.NewReader("{}")) })
			if r.status != c.status || r.body != c.body || r.took >= patience {
				t.Errorf("the sender got %d %q after %v, want %d %q at once", r.status, r.body, r.took, c.status, c.body)
			}
			if evs := e.eventsOf("github"); evs[len(evs)-1].Status != c.event {
				t.Errorf("the event is %s, want %s", evs[len(evs)-1].Status, c.event)
			}
		})
	}
}

func TestASenderWaitsTwoSeconds(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	got := make(chan reply, 2)
	s := e.sender(e.svc)
	for range 2 {
		go func() { got <- s.do(http.MethodPost, e.url("github"), nil, strings.NewReader("{}")) }()
	}
	first := d.run()
	for range 2 {
		if r := <-got; r.status != 200 || r.body != "" || r.took < patience {
			t.Errorf("a sender got %d %q after %v, want an empty 200 after 2 seconds", r.status, r.body, r.took)
		}
	}
	d.finish(first, answers(200, "text/plain", "late"), sends("pr-1", "hello", ""))
	d.finish(d.run(), sends("pr-1", "again", ""))
	if got := e.states("github"); got != "1 done, 2 done" {
		t.Errorf("after the senders were gone the events are %q", got)
	}
	d.close()
	if r := within(3*time.Second, func() reply { return s.do(http.MethodPost, e.url("github"), nil, nil) }); r.took > 3*time.Second {
		t.Errorf("a sender whom nobody answers waited %v", r.took)
	}
}

func TestAnAnswerReachesTheInstanceTheSenderWaitsAt(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	other := inbox.New(e.opts)
	d := e.connectTo(other, false)
	d.serve(func(*linkv1.InboxEvent) []result { return []result{answers(200, "text/plain", "hello")} })
	s := e.sender(e.svc)
	for range 5 {
		r := within(patience, func() reply { return s.do(http.MethodPost, e.url("github"), nil, nil) })
		if r.status != 200 || r.body != "hello" {
			t.Fatalf("the sender got %d %q after %v", r.status, r.body, r.took)
		}
	}
}

func TestARequestReachesTheFunctionAsItWasSent(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	s := e.sender(e.svc)
	body := []byte{0, 1, 0xff, '\r', '\n', 0x80}
	go s.do(http.MethodPost, e.url("github")+"//a/%2e%2e/b?q=1&q=%20", http.Header{
		"X-Hub-Signature-256": {"sha256=abc"}, "Authorization": {"Bearer s3cret"}, "X-Many": {"one", "two"}, "X-Latin": {"caf\xe9"},
		"Connection": {"X-Hop"}, "X-Hop": {"1"}, "Te": {"trailers"}, "User-Agent": {"GitHub-Hookshot"},
	}, bytes.NewReader(body))
	req := d.run().GetRequest()
	if req.GetMethod() != "POST" || req.GetUrl() != e.url("github")+"//a/%2e%2e/b?q=1&q=%20" || !bytes.Equal(req.GetBody(), body) {
		t.Fatalf("the function got %s %s %q", req.GetMethod(), req.GetUrl(), req.GetBody())
	}
	var got []string
	for _, h := range req.GetHeaders() {
		got = append(got, h.GetName()+": "+h.GetValue())
	}
	want := []string{"accept-encoding: gzip", "authorization: Bearer s3cret", "content-length: 6", "host: " + strings.TrimPrefix(s.url, "http://"),
		"user-agent: GitHub-Hookshot", "x-hub-signature-256: sha256=abc", "x-latin: café", "x-many: one", "x-many: two"}
	if !slices.Equal(got, want) {
		t.Fatalf("the function got the headers %q, want %q", got, want)
	}
	received := ofType(e.events(), "agent.inbox.received")
	if d := received[0].GetData().GetAgentInboxReceived(); d.GetName() != "github" || d.GetNumber() != 1 || d.GetBytes() != 6 || d.GetKind() != "request" {
		t.Fatalf("received = %v", d)
	}
	for _, ev := range e.events() {
		for _, secret := range []string{"s3cret", "GitHub-Hookshot", strings.TrimPrefix(e.url("github"), publicURL+"/v1/inbox/")} {
			if strings.Contains(storetest.JSON(ev.Data), secret) {
				t.Errorf("%s names %q", ev.Type, secret)
			}
		}
	}
}

func TestARequestOverALimitIsNotedAndRefused(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	s := e.sender(e.svc)
	big := make([]byte, 5<<20+1)
	if r := s.do(http.MethodPost, e.url("github"), nil, bytes.NewReader(big)); r.status != 413 {
		t.Errorf("a body over 5 MiB = %d", r.status)
	}
	if r := s.do(http.MethodPost, e.url("github"), nil, struct{ io.Reader }{bytes.NewReader(big)}); r.status != 413 {
		t.Errorf("a body over 5 MiB of unknown length = %d", r.status)
	}
	if r := s.do(http.MethodPost, e.url("github"), http.Header{"X-Big": {strings.Repeat("x", 64<<10)}}, nil); r.status != 413 {
		t.Errorf("headers over 64 KiB = %d", r.status)
	}
	d.idle()
	if got := e.states("github"); got != "1 dropped, 2 dropped, 3 dropped" {
		t.Errorf("the entry has %q", got)
	}
	rejected := ofType(e.events(), "agent.inbox.rejected")
	if len(rejected) != 3 {
		t.Fatalf("rejected = %v", types(e.events()))
	}
	for i, want := range []string{"body_too_large", "body_too_large", "headers_too_large"} {
		if d := rejected[i].GetData().GetAgentInboxRejected(); d.GetReason() != want || d.GetNumber() != int64(i+1) || d.GetBytes() <= 64<<10 {
			t.Errorf("rejected %d = %v, want %s", i+1, d, want)
		}
	}
	go s.do(http.MethodPost, e.url("github"), http.Header{"X-Big": {strings.Repeat("x", 60<<10)}}, bytes.NewReader(big[:5<<20]))
	if ev := d.run(); len(ev.GetRequest().GetBody()) != 5<<20 || refString(ev.GetRef()) != "github/4/1" {
		t.Errorf("a request at the limits came as %s with %d bytes", refString(ev.GetRef()), len(ev.GetRequest().GetBody()))
	}
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func TestAnInstanceReadsAtMost256MiBAtATime(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	e.connect().serve(func(*linkv1.InboxEvent) []result { return nil })
	address, arrived := e.url("github"), corejson.FormatTime(e.clock.Now())
	const all, size = 60, 5 << 20
	reading, finish := make(chan struct{}, all), make(chan struct{})
	var senders sync.WaitGroup
	for i := range all {
		senders.Go(func() {
			var first sync.Once
			r := httptest.NewRequest(http.MethodPost, address, readFunc(func([]byte) (int, error) {
				first.Do(func() { reading <- struct{}{} })
				<-finish
				return 0, io.EOF
			}))
			if i%2 == 0 {
				r.ContentLength = size
			}
			w := httptest.NewRecorder()
			e.svc.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("a large request = %d %s", w.Code, w.Body)
			}
		})
	}
	<-reading
	n, quiet := 1, time.After(wait)
	for more := true; more; {
		select {
		case <-reading:
			n++
			quiet = time.After(500 * time.Millisecond)
		case <-quiet:
			more = false
		}
	}
	if n*size > 256<<20 || n < 2 {
		t.Errorf("%d requests of 5 MiB are read at a time", n)
	}
	e.post("slack", "{}")
	e.clock.add(time.Second)
	close(finish)
	senders.Wait()
	evs := e.eventsOf("github")
	if len(evs) != all {
		t.Errorf("%d of %d requests are stored", len(evs), all)
	}
	for _, ev := range evs {
		if ev.ReceivedAt != arrived {
			t.Errorf("event %d was received at %s, want %s", ev.Number, ev.ReceivedAt, arrived)
		}
	}
}

func TestASenderThatIsTooFast(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	e.connect().serve(func(*linkv1.InboxEvent) []result { return nil })
	s := e.sender(e.svc)
	post := func(name string) reply { return s.do(http.MethodPost, e.url(name), nil, nil) }
	for i := range 100 {
		if r := post("github"); r.status != 200 {
			t.Fatalf("request %d of a burst = %d", i+1, r.status)
		}
	}
	if r := post("github"); r.status != 429 || r.header.Get("Retry-After") != "1" {
		t.Fatalf("the 101st request at once = %d, Retry-After %q", r.status, r.header.Get("Retry-After"))
	}
	if r := post("slack"); r.status != 200 {
		t.Errorf("another entry's request = %d", r.status)
	}
	e.clock.add(300 * time.Millisecond)
	for i, want := range []int{200, 200, 200, 429} {
		if r := post("github"); r.status != want {
			t.Errorf("request %d after 300 ms = %d, want %d", i+1, r.status, want)
		}
	}
	if got := len(e.eventsOf("github")); got != 103 {
		t.Errorf("%d events are stored, want 103", got)
	}
}

func TestTooManyEventsWait(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	fill := func(count, size int) {
		e.exec(`DELETE FROM gw_inbox_events`)
		e.exec(`UPDATE gw_inbox_entries SET last_number = $1 WHERE name = 'slack'`, count)
		e.exec(`INSERT INTO gw_inbox_events (agent_id, name, number, kind, question, status, received_at, size, changed)
SELECT $1, 'slack', n, 'request', false, 'queued', now(), $3, nextval('gw_inbox_changes') FROM generate_series(1, $2) n`, e.agent, count, size)
	}
	s := e.sender(e.svc)
	head := e.head()
	for _, c := range []struct{ count, size int }{{1000, 1}, {200, 1 << 20}} {
		fill(c.count, c.size)
		if r := s.do(http.MethodPost, e.url("github"), nil, nil); r.status != 429 || r.header.Get("Retry-After") != "60" {
			t.Errorf("with %d events of %d bytes waiting: %d, Retry-After %q", c.count, c.size, r.status, r.header.Get("Retry-After"))
		}
	}
	if evs := e.since(head); len(evs) != 0 {
		t.Errorf("refused requests wrote %v", types(evs))
	}
	fill(999, 1)
	if n := e.post("github", "1"); n != 1 {
		t.Errorf("below the limit the event has the number %d", n)
	}
}

func TestAddressesThatDoNotAnswer(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), scheduled("weekly", "d1", &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "UTC"})))
	s := e.sender(e.svc)
	known := e.url("github")
	ofSchedule := publicURL + "/v1/inbox/" + e.row(`SELECT address FROM gw_inbox_entries WHERE name = 'weekly'`)
	check := func(why, address string) {
		t.Helper()
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodHead, http.MethodTrace} {
			if r := s.do(method, address, nil, nil); r.status != 404 {
				t.Errorf("%s: %s = %d, want 404", why, method, r.status)
			}
		}
	}
	check("a made-up address", publicURL+"/v1/inbox/"+strings.Repeat("a", 26))
	check("no address", publicURL+"/v1/inbox/")
	check("not an address", publicURL+"/v1/inbox/github")
	check("a schedule's address", ofSchedule)
	if _, err := e.ctl.DeleteAgent(e.ctx, e.agent, evt(), user); err != nil {
		t.Fatal(err)
	}
	check("a deleted agent's address", known)
	e.purge()
	check("a purged agent's address", known)
	for _, table := range []string{"gw_inbox_entries", "gw_inbox_events", "gw_inbox_ids"} {
		if n := e.row(`SELECT count(*)::text FROM ` + table); n != "0" {
			t.Errorf("%s rows of %s are left after the purge", n, table)
		}
	}
}

func TestARequestThatCannotBeStored(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	address := e.url("github")
	pool, err := pgxpool.New(e.ctx, e.db.URL)
	if err != nil {
		t.Fatal(err)
	}
	opts := e.opts
	opts.Pool = pool
	s := e.sender(inbox.New(opts))
	pool.Close()
	if r := s.do(http.MethodPost, address, nil, nil); r.status != 503 {
		t.Fatalf("with the database gone a request = %d, want 503", r.status)
	}
}

func TestAResponseCannotActAsAPage(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	var give *linkv1.InboxResponse
	e.connect().serve(func(*linkv1.InboxEvent) []result {
		return []result{func(r *linkv1.FinishInboxRunRequest) { r.Response = give }}
	})
	s := e.sender(e.svc)
	respond := func(headers ...string) reply {
		give = &linkv1.InboxResponse{Status: 200, Body: []byte("<script>")}
		for _, h := range headers {
			name, value, _ := strings.Cut(h, ": ")
			give.Headers = append(give.Headers, &linkv1.HttpHeader{Name: name, Value: value})
		}
		e.clock.add(time.Second)
		return within(patience, func() reply { return s.do(http.MethodPost, e.url("github"), nil, nil) })
	}
	for given, want := range map[string]string{
		"text/html": "text/plain", "TEXT/HTML; charset=utf-8": "text/plain; charset=utf-8", "text/html; charset=\"iso-8859-1\"": "text/plain; charset=iso-8859-1",
		"image/svg+xml": "text/plain", "application/xhtml+xml": "text/plain", "application/xml": "text/plain", "text/xml": "text/plain", "application/pdf": "text/plain",
		"multipart/x-mixed-replace; boundary=x": "text/plain", "not a type": "text/plain", "text/html;;": "text/plain",
		"application/json": "application/json", "text/plain; charset=utf-8": "text/plain; charset=utf-8", "text/css": "text/css", "image/png": "image/png",
	} {
		if r := respond("Content-Type: " + given); r.header.Get("Content-Type") != want || r.body != "<script>" {
			t.Errorf("%s went out as %q with %q, want %q", given, r.header.Get("Content-Type"), r.body, want)
		}
	}
	r := respond()
	if got := r.header.Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("a body without a type went out as %q", got)
	}
	r = respond("content-type: text/plain", "set-cookie: a=1", "x-challenge: abc", "x-many: 1", "x-many: 2", "webhook-allowed-origin: *", "x-latin: café",
		"connection: x-hop", "x-hop: 1", "refresh: 0; url=https://evil.example.com", "clear-site-data: \"*\"", "strict-transport-security: max-age=0", "content-length: 3", "x-content-type-options: sniff")
	for name, want := range map[string][]string{
		"X-Challenge": {"abc"}, "X-Many": {"1", "2"}, "Webhook-Allowed-Origin": {"*"}, "X-Latin": {"caf\xe9"}, "X-Content-Type-Options": {"nosniff"}, "Content-Length": {"8"},
		"Set-Cookie": nil, "X-Hop": nil, "Refresh": nil, "Clear-Site-Data": nil, "Strict-Transport-Security": nil,
	} {
		if got := r.header.Values(name); !slices.Equal(got, want) {
			t.Errorf("%s went out as %q, want %q", name, got, want)
		}
	}
}
