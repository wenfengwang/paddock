// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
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
)

type heldServer struct {
	mu      sync.Mutex
	queries []string
	drop    bool
}

func (s *heldServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.queries = append(s.queries, r.URL.Query().Get("since"))
	n := len(s.queries)
	drop := s.drop && n == 1
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "event: synced\nid: c%d\ndata: {\"cursor\":\"c%d\"}\n\n", n, n)
	w.(http.Flusher).Flush()
	if drop {
		return
	}
	<-r.Context().Done()
}

func (s *heldServer) since() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.queries)
}

type watchStep struct {
	kind    UpdateKind
	state   ConnectionState
	retryIn time.Duration
	cursor  Cursor
}

func watches() map[string]func(*Client, context.Context, <-chan struct{}) iter.Seq2[watchStep, error] {
	return map[string]func(*Client, context.Context, <-chan struct{}) iter.Seq2[watchStep, error]{
		"session": func(c *Client, ctx context.Context, kick <-chan struct{}) iter.Seq2[watchStep, error] {
			return steps(c.Session("ses_1").Watch(ctx, WatchOptions{Reconnect: kick}), func(u ViewUpdate) watchStep {
				return step(u.Kind, u.Connection, u.Cursor())
			})
		},
		"agent": func(c *Client, ctx context.Context, kick <-chan struct{}) iter.Seq2[watchStep, error] {
			return steps(c.Agent("agt_1").Watch(ctx, AgentWatchOptions{Reconnect: kick}), func(u AgentUpdate) watchStep {
				return step(u.Kind, u.Connection, u.Cursor())
			})
		},
		"agent sessions": func(c *Client, ctx context.Context, kick <-chan struct{}) iter.Seq2[watchStep, error] {
			return steps(c.Agent("agt_1").Sessions.Watch(ctx, AgentSessionWatchOptions{Reconnect: kick}), func(u SessionsUpdate) watchStep {
				return step(u.Kind, u.Connection, u.Cursor())
			})
		},
	}
}

func step(kind UpdateKind, c *Connection, cursor Cursor) watchStep {
	s := watchStep{kind: kind, cursor: cursor}
	if c != nil {
		s.state, s.retryIn = c.State, c.RetryIn
	}
	return s
}

func steps[U any](seq iter.Seq2[U, error], f func(U) watchStep) iter.Seq2[watchStep, error] {
	return func(yield func(watchStep, error) bool) {
		for u, err := range seq {
			if !yield(f(u), err) {
				return
			}
		}
	}
}

func TestReconnectDropsAnOpenConnectionAndResumesAtOnce(t *testing.T) {
	for name, watch := range watches() {
		t.Run(name, func(t *testing.T) {
			s := &heldServer{}
			c := newTestClient(t, s, Options{})
			c.t.backoff = func(int, time.Duration) time.Duration { return time.Hour }
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			kick := make(chan struct{}, 1)
			var got []watchStep
			for u, err := range watch(c, ctx, kick) {
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, u)
				if u.kind == UpdateSynced && u.cursor == "c1" {
					kick <- struct{}{}
				}
				if u.kind == UpdateSynced && u.cursor == "c2" {
					cancel()
				}
			}
			want := []watchStep{
				{kind: UpdateConnection, state: ConnectionConnecting},
				{kind: UpdateConnection, state: ConnectionOpen},
				{kind: UpdateSynced, cursor: "c1"},
				{kind: UpdateConnection, state: ConnectionReconnecting, cursor: "c1"},
				{kind: UpdateConnection, state: ConnectionOpen, cursor: "c1"},
				{kind: UpdateSynced, cursor: "c2"},
				{kind: UpdateEnd, cursor: "c2"},
			}
			if !slices.Equal(got, want) {
				t.Errorf("updates %+v", got)
			}
			if q := s.since(); !slices.Equal(q, []string{"", "c1"}) {
				t.Errorf("since %q", q)
			}
		})
	}
}

func TestReconnectEndsABackoffWait(t *testing.T) {
	for name, watch := range watches() {
		for _, size := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s buffer %d", name, size), func(t *testing.T) {
				s := &heldServer{drop: true}
				c := newTestClient(t, s, Options{})
				c.t.backoff = func(int, time.Duration) time.Duration { return time.Hour }
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				kick := make(chan struct{}, size)
				var waits []time.Duration
				for u, err := range watch(c, ctx, kick) {
					if err != nil {
						t.Fatal(err)
					}
					if u.state == ConnectionReconnecting {
						waits = append(waits, u.retryIn)
						if u.retryIn > 0 {
							select {
							case kick <- struct{}{}:
							case <-time.After(time.Minute):
								t.Fatal("the send on Reconnect blocked")
							}
						}
					}
					if u.kind == UpdateSynced && u.cursor == "c2" {
						cancel()
					}
				}
				if ctx.Err() != context.Canceled || !slices.Equal(waits, []time.Duration{time.Hour, 0}) {
					t.Errorf("ctx %v, waits %v", ctx.Err(), waits)
				}
				if q := s.since(); !slices.Equal(q, []string{"", "c1"}) {
					t.Errorf("since %q", q)
				}
			})
		}
	}
}

type kickedRefusal struct {
	kick     chan struct{}
	mu       sync.Mutex
	requests int
}

func (k *kickedRefusal) RoundTrip(r *http.Request) (*http.Response, error) {
	k.mu.Lock()
	k.requests++
	first := k.requests == 1
	k.mu.Unlock()
	if first {
		k.kick <- struct{}{}
		<-r.Context().Done()
	}
	return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":{"code":"forbidden","message":"forbidden","retryable":false,"details":{}}}`)), Request: r}, nil
}

func TestReconnectKeepsARefusalThatArrivesWithIt(t *testing.T) {
	for name, watch := range watches() {
		t.Run(name, func(t *testing.T) {
			kick := make(chan struct{})
			rt := &kickedRefusal{kick: kick}
			c := newTestClient(t, http.NotFoundHandler(), Options{HTTPClient: &http.Client{Transport: rt}})
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			var got error
			for _, err := range watch(c, ctx, kick) {
				if err != nil {
					got = err
				}
			}
			var apiErr *APIError
			if !errors.As(got, &apiErr) || apiErr.Status != http.StatusForbidden {
				t.Errorf("error %v", got)
			}
			if rt.requests != 1 {
				t.Errorf("requests %d", rt.requests)
			}
		})
	}
}

func TestClosedReconnectChannelTriggersNoReconnect(t *testing.T) {
	for name, watch := range watches() {
		t.Run(name, func(t *testing.T) {
			s := &heldServer{drop: true}
			c := newTestClient(t, s, Options{})
			c.t.backoff = func(int, time.Duration) time.Duration { return 200 * time.Millisecond }
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			kick := make(chan struct{})
			close(kick)
			var got []watchStep
			for u, err := range watch(c, ctx, kick) {
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, u)
				if u.kind == UpdateSynced && u.cursor == "c2" {
					time.AfterFunc(200*time.Millisecond, cancel)
				}
			}
			want := []watchStep{
				{kind: UpdateConnection, state: ConnectionConnecting},
				{kind: UpdateConnection, state: ConnectionOpen},
				{kind: UpdateSynced, cursor: "c1"},
				{kind: UpdateConnection, state: ConnectionReconnecting, retryIn: 200 * time.Millisecond, cursor: "c1"},
				{kind: UpdateConnection, state: ConnectionOpen, cursor: "c1"},
				{kind: UpdateSynced, cursor: "c2"},
				{kind: UpdateEnd, cursor: "c2"},
			}
			if !slices.Equal(got, want) {
				t.Errorf("updates %+v", got)
			}
			if q := s.since(); !slices.Equal(q, []string{"", "c1"}) {
				t.Errorf("since %q", q)
			}
		})
	}
}
