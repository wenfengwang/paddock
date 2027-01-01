// SPDX-License-Identifier: Apache-2.0

//go:build go1.25

package paddock

import (
	"context"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// inside answers requests in the bubble of the test, without a socket, so that its clock is the only one.
type inside struct{ http.Handler }

func (i inside) RoundTrip(r *http.Request) (*http.Response, error) {
	body, w := io.Pipe()
	resp := &http.Response{Header: http.Header{}, Body: body, Request: r}
	a := &answer{PipeWriter: w, Response: resp, begun: make(chan struct{})}
	context.AfterFunc(r.Context(), func() { w.CloseWithError(r.Context().Err()) })
	go func() {
		defer w.Close()
		i.ServeHTTP(a, r)
	}()
	select {
	case <-a.begun:
		return a.Response, nil
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
}

type answer struct {
	*io.PipeWriter
	*http.Response
	begun chan struct{}
	begin sync.Once
}

func (a *answer) Header() http.Header { return a.Response.Header }
func (a *answer) Flush()              { a.WriteHeader(http.StatusOK) }

func (a *answer) WriteHeader(code int) {
	a.begin.Do(func() {
		a.StatusCode = code
		close(a.begun)
	})
}

func (a *answer) Write(p []byte) (int, error) {
	a.Flush()
	return a.PipeWriter.Write(p)
}

func (s *script) client(t *testing.T) *Client {
	bubble := &http.Client{Transport: inside{s}}
	c, err := NewClient(Options{BaseURL: "http://paddock.test", Credential: "cred_test", HTTPClient: bubble})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// beats sends the comments of a quiet stream as often as the server does.
func beats(w http.ResponseWriter, r *http.Request, n int) {
	for i := 0; i != n; i++ {
		io.WriteString(w, ": keepalive\n\n")
		if !sleep(r.Context(), 15*time.Second) {
			return
		}
	}
}

func beating(w http.ResponseWriter, r *http.Request) {
	say(w)
	beats(w, r, -1)
}

func TestEveryStreamGivesUpASilentConnection(t *testing.T) {
	everyStream(t, func(t *testing.T, open func(context.Context, *Client) iter.Seq[error]) {
		synctest.Test(t, func(t *testing.T) {
			thenSilent := func(w http.ResponseWriter, r *http.Request) {
				say(w)
				silent(w, r)
			}
			s := &script{plays: []http.HandlerFunc{silent, thenSilent, beating}}
			ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
			defer cancel()
			for err := range open(ctx, s.client(t)) {
				if err != nil {
					t.Fatal(err)
				}
			}
			at, _ := s.connections()
			if len(at) != 3 {
				t.Fatalf("%d connections, want the two silent ones and the one that beats", len(at))
			}
			for i, after := range []time.Duration{at[1].Sub(at[0]), at[2].Sub(at[1])} {
				if after < streamIdleTimeout || after > 2*streamIdleTimeout {
					t.Errorf("silent connection %d was given up after %s", i+1, after)
				}
			}
		})
	})
}

func TestNoStreamIsCutWhileItsReaderWorks(t *testing.T) {
	everyStream(t, func(t *testing.T, open func(context.Context, *Client) iter.Seq[error]) {
		synctest.Test(t, func(t *testing.T) {
			s := &script{plays: []http.HandlerFunc{beating}}
			ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
			defer cancel()
			for err := range open(ctx, s.client(t)) {
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * streamIdleTimeout)
			}
			if at, _ := s.connections(); len(at) != 1 {
				t.Errorf("%d connections", len(at))
			}
		})
	})
}

func TestASilentExecEndsWithAnErrorAndDoesNotRunAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &script{plays: []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "event: stdout\ndata: {\"data\":\"a\"}\n\n")
			beats(w, r, 20)
			silent(w, r)
		}}}
		start := time.Now()
		var got []string
		for f, err := range s.client(t).Agent("agt_1").Exec.Stream(t.Context(), ExecRequest{Command: []string{"make"}}) {
			got = append(got, fmt.Sprintf("%s %s %v", f.Kind, f.Data, err))
		}
		cut := "paddock: connection: the exec stream ended before its exit: no data for 45s: context deadline exceeded"
		if !slices.Equal(got, []string{"stdout a <nil>", "  " + cut}) {
			t.Errorf("got %q", got)
		}
		at, _ := s.connections()
		if want := 19*15*time.Second + streamIdleTimeout; len(at) != 1 || time.Since(start) != want {
			t.Errorf("%d connections, cut after %s, want %s", len(at), time.Since(start), want)
		}
	})
}
