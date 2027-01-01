// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

var (
	errDeleted = errors.New("what the stream follows was deleted")
	errExpired = errors.New("the stream's credential expired")
)

type signal struct {
	event      *sseEvent
	connection *Connection
	end        EndReason
	err        error
}

func (t *transport) follow(ctx context.Context, path route, query func() url.Values, kick <-chan struct{}, tell func(signal) bool) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	over := make(chan struct{})
	defer close(over)
	var mu sync.Mutex
	phase, cut := context.WithCancel(ctx)
	go func() {
		for {
			select {
			case _, ok := <-kick:
				if !ok {
					return
				}
				mu.Lock()
				cut()
				mu.Unlock()
			case <-over:
				return
			}
		}
	}()
	kicked := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil || phase.Err() == nil {
			return false
		}
		phase, cut = context.WithCancel(ctx)
		return true
	}
	again := &retries{t: t}
	report := func(state ConnectionState, wait time.Duration) bool {
		return tell(signal{connection: &Connection{State: state, RetryIn: wait, Err: again.reason}})
	}
	if ctx.Err() == nil && !report(ConnectionConnecting, 0) {
		return
	}
	for ctx.Err() == nil {
		err := t.connection(phase, path, query(), again, tell)
		cutShort, wait := kicked(), time.Duration(0)
		switch {
		case err == nil:
			return
		case errors.Is(err, errDeleted):
			tell(signal{end: EndDeleted})
			return
		case ctx.Err() != nil, again.renews(err):
			continue
		case !streamRetryable(err):
			tell(signal{err: err})
			return
		case !cutShort:
			wait = again.wait(err)
		}
		if !report(ConnectionReconnecting, wait) {
			return
		}
		if !cutShort && !sleep(phase, wait) && kicked() && !report(ConnectionReconnecting, 0) {
			return
		}
	}
	tell(signal{end: EndClosed})
}

func (t *transport) connection(ctx context.Context, path route, q url.Values, again *retries, tell func(signal) bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	again.served = false
	opening := time.AfterFunc(t.streamIdle, cancel)
	resp, err := t.open(ctx, request{method: http.MethodGet, path: path, query: q, header: http.Header{"Accept": {"text/event-stream"}}})
	if !opening.Stop() && err != nil {
		return &ConnectionError{Err: fmt.Errorf("no answer for %s: %w", t.streamIdle, context.DeadlineExceeded)}
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	again.refused, again.reason = false, nil
	defer again.closed(time.Now())
	frames := newSSEReader(&liveReader{resp.Body, t.streamIdle, cancel})
	next := signal{connection: &Connection{State: ConnectionOpen}}
	for {
		if !tell(next) {
			return nil
		}
		ev, err := frames.next()
		if err != nil {
			return &ConnectionError{Err: fmt.Errorf("the stream ended: %w", err)}
		}
		if ev.event == "end" {
			var e StreamEnd
			_ = json.Unmarshal(ev.data, &e)
			switch e.Reason {
			case "deleted":
				return errDeleted
			case "token_expired":
				return errExpired
			}
			return &ConnectionError{Err: errors.New("the stream ended with " + string(e.Reason))}
		}
		again.served = true
		next = signal{event: &ev}
	}
}

// liveReader reads an event stream. The server sends a comment every 15
// seconds, so one that stays silent has lost its connection.
type liveReader struct {
	r      io.Reader
	limit  time.Duration
	cancel context.CancelFunc
}

func (l *liveReader) Read(p []byte) (int, error) {
	silence := time.AfterFunc(l.limit, l.cancel)
	n, err := l.r.Read(p)
	if !silence.Stop() {
		err = fmt.Errorf("no data for %s: %w", l.limit, context.DeadlineExceeded)
	}
	return n, err
}

type retries struct {
	t       *transport
	failed  int
	refused bool
	served  bool
	reason  error
}

func (r *retries) closed(opened time.Time) {
	if time.Since(opened) >= r.t.streamStable {
		r.failed = 0
	}
}

func (r *retries) renews(err error) bool {
	if errors.Is(err, errExpired) {
		return true
	}
	var apiErr *APIError
	if r.refused || !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		return false
	}
	r.refused = true
	return true
}

func (r *retries) wait(err error) time.Duration {
	if !r.served {
		r.reason = err
	}
	wait := r.t.backoff(r.failed, streamBackoffCap)
	r.failed++
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		wait = max(wait, min(apiErr.RetryAfter, streamBackoffCap))
	}
	return wait
}

func streamRetryable(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable
	}
	return true
}
