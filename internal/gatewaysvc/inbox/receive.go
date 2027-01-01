// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	bodyWithin    = 30 * time.Second
	storeWithin   = 5 * time.Second
	retryWhenFull = time.Minute
	allowed       = "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS"
)

var (
	errNoAddress = apierror.NotFound("no such address")
	errTooFast   = apierror.New(http.StatusTooManyRequests, "rate_limited", "", "more than %d requests a second", requestRate)
	errFull      = &apierror.Error{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: "too many events wait to be handled", After: retryWhenFull}
)

type arrival struct {
	agentID  string
	name     string
	at       time.Time
	request  *linkv1.InboxRequest
	body     []byte
	question bool
	rejected string
	bytes    int64
	number   int64
}

// ServeHTTP serves the addresses of inbox entries: /v1/inbox/{address} and everything under it.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deadline := time.Now().Add(answerWithin)
	address, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, AddressPath), "/")
	a := arrival{at: s.now(), question: r.Method == http.MethodGet || r.Method == http.MethodOptions}
	stored := a.question || slices.Contains([]string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}, r.Method)
	find, cancel := context.WithTimeout(r.Context(), storeWithin)
	defer cancel()
	err := s.admit(find, address, stored, &a)
	switch {
	case err != nil:
	case stored:
		err = s.store(w, r, &a)
	case r.Method == http.MethodHead:
		return
	default:
		w.Header().Set("Allow", allowed)
		err = apierror.New(http.StatusMethodNotAllowed, "invalid_request", "", "the method %s is not accepted here", r.Method)
	}
	if err != nil {
		s.refuse(w, r, err)
		return
	}
	wait, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	writeResponse(w, s.await(wait, a.agentID, a.name, a.number))
}

func (s *Service) refuse(w http.ResponseWriter, r *http.Request, err error) {
	var e *apierror.Error
	switch {
	case gone(err):
		e = errNoAddress
	case !errors.As(err, &e) || e.Status >= http.StatusInternalServerError:
		s.log.ErrorContext(r.Context(), "inbox: store a request", "error", err.Error())
		e = apierror.New(http.StatusServiceUnavailable, "unavailable", "", "the request could not be stored; send it again")
	}
	apierror.Write(w, e)
}

// admit finds the entry of an address. A request that is to be stored takes one of the entry's tokens.
func (s *Service) admit(ctx context.Context, address string, stored bool, a *arrival) error {
	if !validAddress(address) {
		return errNoAddress
	}
	var taken bool
	err := s.opts.Pool.QueryRow(ctx, `WITH found AS (
  SELECT e.agent_id, e.name FROM gw_inbox_entries e JOIN gw_agent_state a USING (agent_id)
  WHERE e.address = $1 AND e.status = 'open' AND e.kind <> 'schedule' AND NOT a.deleted
), taken AS (
  UPDATE gw_inbox_entries e SET tokens_at = greatest(e.tokens_at, $2),
    tokens = least($3, e.tokens + $4 * greatest(0, extract(epoch FROM $2::timestamptz - e.tokens_at)::float8)) - 1
  FROM found f WHERE $5 AND e.agent_id = f.agent_id AND e.name = f.name
    AND least($3, e.tokens + $4 * greatest(0, extract(epoch FROM $2::timestamptz - e.tokens_at)::float8)) >= 1
  RETURNING 1
)
SELECT agent_id, name, EXISTS (SELECT 1 FROM taken) FROM found`, address, a.at, float64(requestBurst), float64(requestRate), stored).Scan(&a.agentID, &a.name, &taken)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errNoAddress
	case err != nil:
		return fmt.Errorf("inbox: find an address: %w", err)
	case stored && !taken:
		return errTooFast
	}
	return nil
}

const (
	bodyTooLarge    = "body_too_large"
	headersTooLarge = "headers_too_large"
)

// store keeps a request as an event of its entry. It reads the body once there is a place for it.
func (s *Service) store(w http.ResponseWriter, r *http.Request, a *arrival) error {
	a.request = &linkv1.InboxRequest{Method: r.Method, Url: s.opts.PublicURL + r.URL.RequestURI(), Headers: headersOf(r)}
	head := int64(len(r.Method) + len(r.URL.RequestURI()))
	for _, h := range a.request.Headers {
		head += int64(len(h.Name) + len(h.Value))
	}
	switch {
	case head > maxHead:
		a.rejected, a.bytes = headersTooLarge, head
		a.request.Headers, a.request.Url = nil, clean(a.request.Url, maxLine)
	case r.ContentLength > maxBody:
		a.rejected, a.bytes = bodyTooLarge, r.ContentLength
	default:
		places := s.large
		if r.ContentLength >= 0 && r.ContentLength <= smallBody {
			places = s.small
		}
		select {
		case places <- struct{}{}:
			defer func() { <-places }()
		case <-r.Context().Done():
			return r.Context().Err()
		case <-time.After(bodyWithin):
			return errors.New("inbox: no place for a body became free")
		}
		if err := a.read(w, r); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), storeWithin)
	defer cancel()
	err := s.receive(ctx, a)
	switch {
	case err != nil:
		return err
	case a.rejected == bodyTooLarge:
		return apierror.TooLarge("the body is over %d MiB", maxBody>>20)
	case a.rejected == headersTooLarge:
		return apierror.TooLarge("the headers are over %d KiB", maxHead>>10)
	}
	return nil
}

func (a *arrival) read(w http.ResponseWriter, r *http.Request) error {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyWithin))
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return apierror.New(http.StatusRequestTimeout, "invalid_request", "", "the body did not arrive within %s", bodyWithin)
	}
	if err != nil {
		return apierror.Invalid("body", "the body cannot be read")
	}
	_ = rc.SetReadDeadline(time.Time{})
	if a.bytes = int64(len(body)); a.bytes > maxBody {
		a.rejected = bodyTooLarge
		return nil
	}
	a.body = body
	return nil
}

var connectionHeaders = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func ofConnection(h http.Header) map[string]bool {
	out := map[string]bool{}
	for _, name := range connectionHeaders {
		out[name] = true
	}
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			out[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	return out
}

func headersOf(r *http.Request) []*linkv1.HttpHeader {
	skip := ofConnection(r.Header)
	values := map[string][]string{"host": {r.Host}}
	for name, list := range r.Header {
		if !skip[name] {
			values[strings.ToLower(name)] = list
		}
	}
	var out []*linkv1.HttpHeader
	for _, name := range slices.Sorted(maps.Keys(values)) {
		for _, v := range values[name] {
			out = append(out, &linkv1.HttpHeader{Name: name, Value: characters(v)})
		}
	}
	return out
}

func characters(raw string) string {
	out := make([]rune, len(raw))
	for i := range len(raw) {
		out[i] = rune(raw[i])
	}
	return string(out)
}

func (s *Service) receive(ctx context.Context, a *arrival) error {
	head, err := proto.Marshal(a.request)
	if err != nil {
		return fmt.Errorf("inbox: encode a request: %w", err)
	}
	size := int64(len(head) + len(a.body))
	return s.change(ctx, a.agentID, func(b *box) error {
		e := b.all(a.name)[a.name]
		if e == nil || e.Status != open || e.Kind == schedule {
			return errNoAddress
		}
		if a.rejected == "" {
			var waiting, waitingBytes int64
			if err := b.q.QueryRow(ctx, `SELECT count(*), coalesce(sum(size), 0)::bigint FROM gw_inbox_events WHERE agent_id = $1 AND status = 'queued'`,
				a.agentID).Scan(&waiting, &waitingBytes); err != nil {
				return fmt.Errorf("inbox: count what waits: %w", err)
			}
			if waiting >= maxWaiting || waitingBytes+size > maxWaitingBytes {
				return errFull
			}
			b.wakes()
		}
		b.receive(e, &event{Kind: requestEvent, ReceivedAt: a.at, Question: a.question, Size: size, Reason: a.rejected}, a.bytes)
		a.number = e.LastNumber
		b.exec(`UPDATE gw_inbox_events SET request = $4, body = $5 WHERE agent_id = $1 AND name = $2 AND number = $3`, a.agentID, a.name, a.number, head, a.body)
		return nil
	})
}

// wakes has the agent's sandbox look at what waits once the change is committed.
func (b *box) wakes() {
	b.tx.Then(func() {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(b.ctx), storeWithin)
			defer cancel()
			b.opts.Lifecycle.EventWaits(ctx, b.agentID)
		}()
	})
}

func (s *Service) await(ctx context.Context, agentID, name string, number int64) *linkv1.InboxResponse {
	told := s.opts.Store.Log(agentID).Signal(ctx)
	for {
		resp, over := s.answered(ctx, agentID, name, number)
		if over {
			return resp
		}
		select {
		case <-ctx.Done():
			return nil
		case <-told:
		}
	}
}

func (s *Service) answered(ctx context.Context, agentID, name string, number int64) (*linkv1.InboxResponse, bool) {
	var status string
	var raw []byte
	err := s.opts.Pool.QueryRow(ctx, `SELECT status, response FROM gw_inbox_events WHERE agent_id = $1 AND name = $2 AND number = $3`, agentID, name, number).Scan(&status, &raw)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("inbox: read an answer", "agent_id", agentID, "error", err)
		}
		return nil, errors.Is(err, pgx.ErrNoRows)
	}
	if status == queuedEvent || status == runningEvent {
		return nil, false
	}
	if raw == nil {
		return nil, true
	}
	resp := &linkv1.InboxResponse{}
	if err := proto.Unmarshal(raw, resp); err != nil {
		s.log.Warn("inbox: decode an answer", "agent_id", agentID, "error", err)
		return nil, true
	}
	return resp, true
}
