// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	defaultTimeout     = 60 * time.Second
	longTimeout        = 10 * time.Minute
	connectTimeout     = 10 * time.Second
	defaultMaxRetries  = 2
	requestBackoffBase = time.Second
	requestBackoffCap  = 8 * time.Second
	streamBackoffCap   = 30 * time.Second
	streamIdleTimeout  = 45 * time.Second
	streamStableAfter  = 30 * time.Second
)

var originURL = regexp.MustCompile(`(?i)^https?://[^/?#@\\\s]+(/[^?#\\\s]*)?$`)

// Options configures a Client. A zero Options reads the credential and the
// base URL from the environment.
type Options struct {
	// Credential is the deployment credential or client token every request
	// carries. PADDOCK_CREDENTIAL when empty. With none, requests carry no
	// Authorization.
	Credential string
	// CredentialFunc, when set, returns the credential of each request and
	// of each connection of a watch in place of Credential.
	CredentialFunc func(ctx context.Context) (string, error)
	// BaseURL is the API's origin, such as https://api.paddockai.dev,
	// without /v1; the client adds the API version. PADDOCK_BASE_URL when
	// empty; NewClient fails when both are empty, when it is not an absolute
	// http or https URL, or when it ends in /v1.
	BaseURL string
	// MaxRetries is how many times a request is retried; 2 when nil. A
	// pointer, so that 0 is expressible.
	MaxRetries *int
	// Timeout bounds each attempt of a request; 60 seconds when zero, and
	// at least 10 minutes for files, commits, bundles, attachments and exec.
	// Watches and streams have none.
	Timeout time.Duration
	// HTTPClient sends every request; a client with a 10-second connect
	// timeout when nil. Its own Timeout must be zero, or it ends watches.
	HTTPClient *http.Client
	// Client is the Paddock-Client header of every request, NAME/VERSION,
	// which the server logs; "go/" + Version when empty.
	Client string
}

// Client is a client of the paddock API, safe for concurrent use. Its
// handles, Project, Agent and Session, are local: making one sends no
// request and checks nothing; the first call on it does.
type Client struct {
	Projects *Projects

	t *transport
}

// NewClient returns a client. It fails on a missing base URL, one that is
// not an absolute http or https URL of a host and an optional path, or one
// ending in /v1; finding no credential is not an error.
func NewClient(opts Options) (*Client, error) {
	credential, base := lookup(opts)
	if base == "" {
		return nil, errors.New("paddock: no base URL: set Options.BaseURL or PADDOCK_BASE_URL")
	}
	if !originURL.MatchString(base) {
		return nil, fmt.Errorf("paddock: base URL %s is not an absolute http or https URL of a host and an optional path, such as https://api.paddockai.dev", base)
	}
	origin := strings.TrimRight(base, "/")
	if strings.HasSuffix(origin, "/v1") {
		return nil, fmt.Errorf("paddock: base URL %s ends in /v1; pass the API's origin, such as https://api.paddockai.dev", base)
	}
	t := &transport{
		baseURL:      origin + "/v1",
		credential:   credential,
		credentialFn: opts.CredentialFunc,
		client:       opts.Client,
		http:         opts.HTTPClient,
		maxRetries:   defaultMaxRetries,
		timeout:      opts.Timeout,
		backoff:      backoff,
		streamIdle:   streamIdleTimeout,
		streamStable: streamStableAfter,
	}
	if opts.MaxRetries != nil {
		t.maxRetries = max(*opts.MaxRetries, 0)
	}
	if t.timeout <= 0 {
		t.timeout = defaultTimeout
	}
	if t.client == "" {
		t.client = "go/" + Version
	}
	if t.http == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
		t.http = &http.Client{Transport: tr}
	}
	return &Client{Projects: &Projects{handle{t: t}.below("projects")}, t: t}, nil
}

func lookup(opts Options) (credential, base string) {
	credential, base = opts.Credential, opts.BaseURL
	if credential == "" {
		credential = os.Getenv("PADDOCK_CREDENTIAL")
	}
	if base == "" {
		base = os.Getenv("PADDOCK_BASE_URL")
	}
	return credential, base
}

// Ptr returns a pointer to v, for the optional fields of requests.
func Ptr[T any](v T) *T { return &v }

// WriteOption is an option of one write.
type WriteOption interface {
	applyWrite(*writeOptions)
}

// MessageOption is an option of a write that carries a message: send,
// stop, compact and answer. Its message id makes a retry safe, so it takes
// no Idempotency-Key.
type MessageOption interface {
	WriteOption
	applyMessage(*writeOptions)
}

type writeOptions struct {
	key    string
	author *Author
}

type keyOption string

func (k keyOption) applyWrite(o *writeOptions) { o.key = string(k) }

type authorOption Author

func (a authorOption) applyWrite(o *writeOptions) {
	author := Author(a)
	o.author = &author
}

func (a authorOption) applyMessage(o *writeOptions) { a.applyWrite(o) }

// WithIdempotencyKey sends the write with this Idempotency-Key in place of
// one minted for the call, so that a retry from another process replays the
// same receipt.
func WithIdempotencyKey(key string) WriteOption {
	return keyOption(key)
}

// WithAuthor sends the write with a Paddock-Author header naming the person it
// is made for. Only a deployment credential may name one; a write without one
// is recorded as the credential's own.
func WithAuthor(a Author) MessageOption {
	return authorOption(a)
}

func collectWrite(opts []WriteOption) writeOptions {
	var o writeOptions
	for _, f := range opts {
		f.applyWrite(&o)
	}
	return o
}

func collectMessage(opts []MessageOption) writeOptions {
	var o writeOptions
	for _, f := range opts {
		f.applyMessage(&o)
	}
	return o
}

type transport struct {
	baseURL      string
	credential   string
	credentialFn func(ctx context.Context) (string, error)
	client       string
	http         *http.Client
	maxRetries   int
	timeout      time.Duration
	backoff      func(attempt int, limit time.Duration) time.Duration
	streamIdle   time.Duration
	streamStable time.Duration
}

func backoff(attempt int, limit time.Duration) time.Duration {
	d := limit
	if attempt < 30 {
		d = min(requestBackoffBase<<attempt, limit)
	}
	return d/2 + mrand.N(d/2+1)
}

type retryMode int

const (
	retryReplay retryMode = iota
	retryMessage
	retryDelete
	retryNever
)

type request struct {
	method      string
	path        route
	query       url.Values
	body        []byte
	stream      io.Reader
	contentType string
	header      http.Header
	long        bool
	retry       retryMode
	write       writeOptions
}

type response struct {
	status int
	body   []byte
	header http.Header
}

func isWrite(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

func newIdempotencyKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (t *transport) bearer(ctx context.Context) (string, error) {
	if t.credentialFn != nil {
		c, err := t.credentialFn(ctx)
		if err != nil {
			return "", fmt.Errorf("paddock: credential: %w", err)
		}
		return c, nil
	}
	return t.credential, nil
}

func (t *transport) newHTTPRequest(ctx context.Context, r request) (*http.Request, error) {
	if r.path.err != nil {
		return nil, r.path.err
	}
	u := t.baseURL + r.path.text
	if len(r.query) > 0 {
		u += "?" + r.query.Encode()
	}
	var body io.Reader
	switch {
	case r.stream != nil:
		switch r.stream.(type) {
		case *bytes.Reader, *bytes.Buffer, *strings.Reader:
			body = r.stream
		default:
			body = io.NopCloser(r.stream)
		}
	case r.body != nil:
		body = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, u, body)
	if err != nil {
		return nil, fmt.Errorf("paddock: build request %s %s: %w", r.method, r.path.text, err)
	}
	cred, err := t.bearer(ctx)
	if err != nil {
		return nil, err
	}
	if cred != "" {
		req.Header.Set("Authorization", "Bearer "+cred)
	}
	req.Header.Set("Paddock-Client", t.client)
	if r.contentType != "" {
		req.Header.Set("Content-Type", r.contentType)
	}
	for k, v := range r.header {
		req.Header[k] = v
	}
	return req, nil
}

func shouldRetry(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable
	}
	var connErr *ConnectionError
	return errors.As(err, &connErr)
}

func (t *transport) do(ctx context.Context, r request) (*response, error) {
	if isWrite(r.method) && r.retry != retryNever && r.retry != retryMessage && r.header.Get("Idempotency-Key") == "" {
		if r.header == nil {
			r.header = http.Header{}
		}
		key := r.write.key
		if key == "" {
			key = newIdempotencyKey()
		}
		r.header.Set("Idempotency-Key", key)
	}
	if isWrite(r.method) && r.write.author != nil {
		if r.header == nil {
			r.header = http.Header{}
		}
		v, err := authorHeader(*r.write.author)
		if err != nil {
			return nil, fmt.Errorf("paddock: encode the author of %s %s: %w", r.method, r.path.text, err)
		}
		r.header.Set("Paddock-Author", v)
	}
	retries := t.maxRetries
	seeker, seekable := r.stream.(io.Seeker)
	var start int64
	if seekable {
		var err error
		if start, err = seeker.Seek(0, io.SeekCurrent); err != nil {
			seekable = false
		}
	}
	if r.retry == retryNever || (r.stream != nil && !seekable) {
		retries = 0
	}
	unanswered := false
	for attempt := 0; ; attempt++ {
		if attempt > 0 && r.stream != nil {
			if _, err := seeker.Seek(start, io.SeekStart); err != nil {
				return nil, fmt.Errorf("paddock: rewind the body of %s %s: %w", r.method, r.path.text, err)
			}
		}
		resp, err := t.attempt(ctx, r)
		if err == nil {
			return resp, nil
		}
		var apiErr *APIError
		isAPI := errors.As(err, &apiErr)
		if r.retry == retryDelete && unanswered && isAPI && apiErr.Status == http.StatusNotFound {
			return &response{status: http.StatusNoContent}, nil
		}
		if !shouldRetry(err) || attempt >= retries || ctx.Err() != nil {
			return nil, err
		}
		if !isAPI || apiErr.Status >= 500 {
			unanswered = true
		}
		wait := t.backoff(attempt, requestBackoffCap)
		if isAPI && apiErr.RetryAfter > 0 {
			wait = apiErr.RetryAfter
		}
		if !sleep(ctx, wait) {
			return nil, err
		}
	}
}

func (t *transport) attempt(ctx context.Context, r request) (*response, error) {
	timeout := t.timeout
	if r.long {
		timeout = max(timeout, longTimeout)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := t.newHTTPRequest(ctx, r)
	if err != nil {
		return nil, err
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, &ConnectionError{Err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &ConnectionError{Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, parseError(resp, body)
	}
	return &response{status: resp.StatusCode, body: body, header: resp.Header}, nil
}

func (t *transport) open(ctx context.Context, r request) (*http.Response, error) {
	req, err := t.newHTTPRequest(ctx, r)
	if err != nil {
		return nil, err
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, &ConnectionError{Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, parseError(resp, body)
	}
	return resp, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type handle struct {
	t *transport
	route
}

func (h handle) below(rest string, values ...any) handle { return handle{h.t, h.at(rest, values...)} }

// route is a path of the API. A request to one with an err is not sent.
type route struct {
	text string
	err  error
}

// at is the route below, such as "turns/{turnId}", with its values. An empty
// one, "." and ".." are refused: a server on the way may resolve them, and a
// delete would reach what is above.
func (r route) at(rest string, values ...any) route {
	for _, v := range values {
		before, named, _ := strings.Cut(rest, "{")
		field, after, _ := strings.Cut(named, "}")
		s := fmt.Sprint(v)
		if s == "" || s == "." || s == ".." {
			r.err = inputError(field, field+` must be a non-empty string, not "." or ".."`)
		}
		rest = before + url.PathEscape(s) + after
	}
	r.text += "/" + rest
	return r
}

func call[T any](ctx context.Context, t *transport, r request, in any) (*T, error) {
	out := new(T)
	if in != nil {
		b, err := marshal(in)
		if err != nil {
			return out, fmt.Errorf("paddock: encode %s %s: %w", r.method, r.path.text, err)
		}
		r.body, r.contentType = b, "application/json"
	}
	resp, err := t.do(ctx, r)
	if err != nil || resp.status == http.StatusNoContent || len(resp.body) == 0 {
		return out, err
	}
	if err := json.Unmarshal(resp.body, out); err != nil {
		return out, fmt.Errorf("paddock: decode %s %s: %w", r.method, r.path.text, err)
	}
	return out, nil
}

func authorHeader(a Author) (string, error) {
	b, err := marshal(a)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, r := range string(b) {
		switch {
		case r < 0x80:
			out.WriteRune(r)
		case r > 0xffff:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&out, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return out.String(), nil
}

func retryAfter(h http.Header) time.Duration {
	s := h.Get("Retry-After")
	if s == "" {
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}
