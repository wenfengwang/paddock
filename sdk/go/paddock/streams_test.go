// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

var streams = map[string]func(context.Context, *Client) iter.Seq[error]{
	"session watch": func(ctx context.Context, c *Client) iter.Seq[error] {
		return failures(c.Session("ses_1").Watch(ctx, WatchOptions{}))
	},
	"agent watch": func(ctx context.Context, c *Client) iter.Seq[error] {
		return failures(c.Agent("agt_1").Watch(ctx, AgentWatchOptions{}))
	},
	"session list watch": func(ctx context.Context, c *Client) iter.Seq[error] {
		return failures(c.Agent("agt_1").Sessions.Watch(ctx, AgentSessionWatchOptions{}))
	},
	"file watch": func(ctx context.Context, c *Client) iter.Seq[error] {
		return failures(c.Agent("agt_1").Files.Watch(ctx, ""))
	},
	"event stream": func(ctx context.Context, c *Client) iter.Seq[error] {
		return failures(c.Session("ses_1").Events.Stream(ctx, StreamOptions{}))
	},
}

func failures[U any](updates iter.Seq2[U, error]) iter.Seq[error] {
	return func(yield func(error) bool) {
		for _, err := range updates {
			if !yield(err) {
				return
			}
		}
	}
}

type script struct {
	plays []http.HandlerFunc
	mu    sync.Mutex
	at    []time.Time
	auth  []string
}

func (s *script) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	play := s.plays[min(len(s.at), len(s.plays)-1)]
	s.at, s.auth = append(s.at, time.Now()), append(s.auth, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	s.mu.Unlock()
	play(w, r)
}

func (s *script) connections() (at []time.Time, auth []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.at), slices.Clone(s.auth)
}

func refuse(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeError(w, status, code) }
}

func silent(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func say(w io.Writer) {
	io.WriteString(w, "event: synced\ndata: {\"seq\":1,\"cursor\":\"c1\"}\n\nevent: resync\ndata: {}\n\n")
	w.(http.Flusher).Flush()
}

func dropped(w http.ResponseWriter, _ *http.Request) { say(w) }

func numbered(fail int) func(context.Context) (string, error) {
	n := 0
	return func(context.Context) (string, error) {
		if n++; n == fail {
			return "", errors.New("offline")
		}
		return fmt.Sprintf("tok_%d", n), nil
	}
}

func everyStream(t *testing.T, test func(*testing.T, func(context.Context, *Client) iter.Seq[error])) {
	for name, open := range streams {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, open)
		})
	}
}

func TestEveryStreamGoesOnAfterACredentialFailsOnce(t *testing.T) {
	everyStream(t, func(t *testing.T, open func(context.Context, *Client) iter.Seq[error]) {
		s := &script{plays: []http.HandlerFunc{dropped, refuse(404, "not_found")}}
		for range open(t.Context(), newTestClient(t, s, Options{CredentialFunc: numbered(2)})) {
			continue
		}
		if _, auth := s.connections(); !slices.Equal(auth, []string{"tok_1", "tok_3"}) {
			t.Errorf("connections with %q", auth)
		}
	})
}

func TestEveryStreamGetsANewCredentialOnOne401(t *testing.T) {
	everyStream(t, func(t *testing.T, open func(context.Context, *Client) iter.Seq[error]) {
		s := &script{plays: []http.HandlerFunc{refuse(401, "unauthenticated"), dropped, refuse(401, "unauthenticated")}}
		c := newTestClient(t, s, Options{CredentialFunc: numbered(0)})
		waits := 0
		c.t.backoff = func(int, time.Duration) time.Duration { waits++; return 0 }
		var last error
		for err := range open(t.Context(), c) {
			last = err
		}
		var apiErr *APIError
		if !errors.As(last, &apiErr) || apiErr.Status != 401 {
			t.Errorf("ended with %v", last)
		}
		if _, auth := s.connections(); !slices.Equal(auth, []string{"tok_1", "tok_2", "tok_3", "tok_4"}) || waits != 1 {
			t.Errorf("connections with %q, %d waits", auth, waits)
		}
	})
}

func TestEveryStreamWaitsAsLongAsRetryAfterAsks(t *testing.T) {
	everyStream(t, func(t *testing.T, open func(context.Context, *Client) iter.Seq[error]) {
		s := &script{plays: []http.HandlerFunc{func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "1")
			writeError(w, 503, "unavailable")
		}, refuse(404, "not_found")}}
		for range open(t.Context(), newTestClient(t, s, Options{})) {
			continue
		}
		if at, _ := s.connections(); len(at) != 2 || at[1].Sub(at[0]) < time.Second {
			t.Errorf("connections at %v", at)
		}
	})
}

func TestTheWaitBeginsAnewAfterAStableConnection(t *testing.T) {
	everyStream(t, func(t *testing.T, open func(context.Context, *Client) iter.Seq[error]) {
		busy := refuse(503, "unavailable")
		expires := func(w http.ResponseWriter, _ *http.Request) {
			say(w)
			time.Sleep(300 * time.Millisecond)
			io.WriteString(w, "event: end\ndata: {\"reason\":\"token_expired\"}\n\n")
		}
		c := newTestClient(t, &script{plays: []http.HandlerFunc{busy, busy, expires, dropped, refuse(404, "not_found")}}, Options{})
		c.t.streamStable = 50 * time.Millisecond
		var failures []int
		c.t.backoff = func(n int, _ time.Duration) time.Duration { failures = append(failures, n); return 0 }
		for range open(t.Context(), c) {
			continue
		}
		if !slices.Equal(failures, []int{0, 1, 0}) {
			t.Errorf("waited after %v failures in a row", failures)
		}
	})
}

func TestAWatchSaysWhyTheLastAttemptToConnectFailed(t *testing.T) {
	busy := refuse(503, "unavailable")
	page := func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "a page of another server") }
	c := newTestClient(t, &script{plays: []http.HandlerFunc{busy, silent, page, dropped, busy, dropped, refuse(403, "forbidden")}},
		Options{CredentialFunc: numbered(1)})
	c.t.streamIdle = 200 * time.Millisecond
	var got []string
	for u := range c.Session("ses_1").Watch(t.Context(), WatchOptions{}) {
		if u.Kind != UpdateConnection {
			continue
		}
		var told struct{ State, Error string }
		if b, err := json.Marshal(u); err != nil || json.Unmarshal(b, &told) != nil {
			t.Fatalf("%s %v", b, err)
		}
		got = append(got, told.State+" "+told.Error)
	}
	want := []string{
		"connecting ",
		"reconnecting paddock: credential: offline",
		"reconnecting paddock: 503 unavailable: unavailable",
		"reconnecting paddock: connection: no answer for 200ms: context deadline exceeded",
		"open ", "reconnecting paddock: connection: the stream ended: EOF",
		"open ", "reconnecting ",
		"reconnecting paddock: 503 unavailable: unavailable",
		"open ", "reconnecting ",
	}
	if !slices.Equal(got, want) {
		t.Errorf("updates\n%s", strings.Join(got, "\n"))
	}
}

func attached(then func(context.Context, *websocket.Conn)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"paddock.terminal.v1"}}); err == nil {
			then(r.Context(), ws)
			ws.CloseNow()
		}
	}
}

func TestATerminalGoesOnAfterABreak(t *testing.T) {
	cut := attached(func(context.Context, *websocket.Conn) {})
	exits := attached(func(ctx context.Context, ws *websocket.Conn) {
		ws.Write(ctx, websocket.MessageText, []byte(`{"exit":{"exitCode":3}}`))
		ws.Close(websocket.StatusNormalClosure, "")
	})
	for name, plays := range map[string][]http.HandlerFunc{
		"a credential that fails once": {cut, exits},
		"an opening without an answer": {cut, silent, exits},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestClient(t, &script{plays: plays}, Options{CredentialFunc: numbered(2)})
			c.t.streamIdle = 200 * time.Millisecond
			conn, err := c.Agent("agt_1").Terminals.Attach(t.Context(), "t1")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for err == nil {
				var m TerminalMessage
				m, err = conn.Next(t.Context())
				got = append(got, string(m.Kind)+" "+string(m.State))
			}
			if want := []string{"connection open", "connection reconnecting", "connection open", "exit ", " "}; !slices.Equal(got, want) || !errors.Is(err, io.EOF) {
				t.Errorf("messages %q, then %v", got, err)
			}
		})
	}
}

func TestInputIsDroppedOnceTheTerminalsConnectionIsCut(t *testing.T) {
	c := newTestClient(t, attached(func(context.Context, *websocket.Conn) {}), Options{})
	conn, err := c.Agent("agt_1").Terminals.Attach(t.Context(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if err := conn.Write(t.Context(), []byte("ls\n")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
