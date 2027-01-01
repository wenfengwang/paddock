// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

const (
	legHarness = "harness"
	legVendor  = "vendor"

	injectedBreaker     = "breaker"
	injectedUnreachable = "unreachable"
)

type relay struct {
	out      string
	endpoint *url.URL
	vendors  map[string]*url.URL

	mu        sync.Mutex
	label     string
	seq       int
	exchanges []*exchange
	faults    []*fault
	tripped   map[string]*fault
}

type exchange struct {
	Seq             int               `json:"seq"`
	Leg             string            `json:"leg"`
	Vendor          string            `json:"vendor,omitempty"`
	Label           string            `json:"label"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Model           string            `json:"model,omitempty"`
	Session         string            `json:"session,omitempty"`
	Status          int               `json:"status"`
	Injected        string            `json:"injected,omitempty"`
	Cancelled       bool              `json:"cancelled,omitempty"`
	RequestHeaders  map[string]string `json:"requestHeaders"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
	Start           time.Time         `json:"start"`
	End             time.Time         `json:"end"`
	File            string            `json:"-"`
	reqBody         []byte
	respBody        bytes.Buffer
}

func availabilityError(e *exchange) bool {
	if (e.Status != http.StatusServiceUnavailable && e.Status != 529) || !json.Valid(e.respBody.Bytes()) {
		return false
	}
	a := e.answer()
	code := gjson.GetBytes(e.respBody.Bytes(), "error.code").String()
	switch e.Vendor {
	case "gemini":
		return e.Status == 503 && code == "503" && a.errType == "UNAVAILABLE"
	case "anthropic", "openai":
		unavailable := code == "server_overloaded" || code == "service_unavailable"
		switch a.errType {
		case "overloaded_error", "service_unavailable":
			return code == "" || unavailable
		case "api_error", "server_error":
			return e.Status == http.StatusServiceUnavailable && unavailable
		}
	}
	return false
}

type fault struct {
	name   string
	vendor string
	model  string
	status int
	header http.Header
	body   string
	left   int
}

func startRelay(addr, out string, endpoint *url.URL, vendors map[string]*url.URL) (*relay, error) {
	r := &relay{out: out, endpoint: endpoint, vendors: vendors, tripped: map[string]*fault{}}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("the matrix relay: %w", err)
	}
	go (&http.Server{Handler: r, ReadHeaderTimeout: 30 * time.Second}).Serve(ln)
	return r, nil
}

func (r *relay) position() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq
}

func (r *relay) setLabel(label string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.label = label
	return r.seq
}

func (r *relay) arm(f *fault) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.faults = append(r.faults, f)
}

func (r *relay) disarm(f *fault) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.faults = removeFault(r.faults, f)
	return f.left
}

func removeFault(fs []*fault, f *fault) []*fault {
	out := fs[:0]
	for _, x := range fs {
		if x != f {
			out = append(out, x)
		}
	}
	return out
}

func (r *relay) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.tripped)
}

func (r *relay) since(mark int, leg string) []*exchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*exchange
	for _, e := range r.exchanges {
		if e.Seq > mark && e.Leg == leg {
			out = append(out, e)
		}
	}
	return out
}

// recorded waits until the relay has recorded every call it has begun, and
// reports whether it did within the timeout.
func (r *relay) recorded(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		r.mu.Lock()
		done := len(r.exchanges) == r.seq
		r.mu.Unlock()
		if done {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *relay) quietFor(d time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := time.Time{}
	for _, e := range r.exchanges {
		if e.End.After(last) {
			last = e.End
		}
	}
	return time.Since(last) >= d && len(r.exchanges) == r.seq
}

func (r *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch {
	case strings.HasPrefix(req.URL.Path, "/harness/"):
		r.forward(w, req, legHarness, "", r.endpoint, "/harness")
	case strings.HasPrefix(req.URL.Path, "/vendor/"):
		vendor, _, _ := strings.Cut(strings.TrimPrefix(req.URL.Path, "/vendor/"), "/")
		up := r.vendors[vendor]
		if up == nil {
			http.NotFound(w, req)
			return
		}
		r.forward(w, req, legVendor, vendor, up, "/vendor/"+vendor)
	default:
		http.NotFound(w, req)
	}
}

func (r *relay) forward(w http.ResponseWriter, req *http.Request, leg, vendor string, up *url.URL, prefix string) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	path := strings.TrimPrefix(req.URL.Path, prefix)
	ex := &exchange{Leg: leg, Vendor: vendor, Method: req.Method, Path: cleanPath(path, req.URL.Query()),
		Model: requestModel(vendor, path, body), Session: req.Header.Get("Paddock-Session"),
		RequestHeaders: cleanHeaders(req.Header), Start: time.Now(), reqBody: body}
	r.mu.Lock()
	r.seq++
	ex.Seq, ex.Label = r.seq, r.label
	var f *fault
	if leg == legVendor && !countsTokens(path) {
		f = r.take(vendor, ex.Model, body)
	}
	tripped := r.tripped[ex.Model]
	r.mu.Unlock()

	switch {
	case leg == legVendor && tripped != nil:
		ex.Injected = injectedBreaker
		r.answer(w, ex, tripped.status, tripped.header, tripped.body)
		return
	case f != nil:
		ex.Injected = f.name
		r.answer(w, ex, f.status, f.header, f.body)
		return
	}

	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(up)
			pr.Out.URL.Path = strings.TrimRight(up.Path, "/") + path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = up.Host
			pr.Out.Header.Del("Accept-Encoding")
		},
		ModifyResponse: func(resp *http.Response) error {
			ex.Status = resp.StatusCode
			ex.ResponseHeaders = cleanHeaders(resp.Header)
			if leg == legVendor && (resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == 529) {
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				resp.Body = io.NopCloser(bytes.NewReader(b))
				r.mu.Lock()
				r.tripped[ex.Model] = &fault{status: resp.StatusCode, header: resp.Header.Clone(), body: string(b)}
				r.mu.Unlock()
				fmt.Fprintf(os.Stderr, "e2e relay: replaying %s/%s HTTP %d for the rest of this attempt\n", vendor, ex.Model, resp.StatusCode)
			}
			resp.Body = &tee{rc: resp.Body, buf: &ex.respBody, done: func() {
				ex.Cancelled = req.Context().Err() != nil
				r.finish(ex)
			}}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			ex.Status = http.StatusBadGateway
			ex.Cancelled = req.Context().Err() != nil
			if !ex.Cancelled && leg == legVendor {
				ex.Injected = injectedUnreachable
			}
			ex.respBody.WriteString(err.Error())
			w.WriteHeader(http.StatusBadGateway)
			r.finish(ex)
		},
	}
	proxy.ServeHTTP(w, req)
}

func (r *relay) take(vendor, model string, body []byte) *fault {
	for _, f := range r.faults {
		if f.left > 0 && f.vendor == vendor && (f.model == "" || f.model == model) && len(gjson.GetBytes(body, "tools").Array()) > 0 {
			f.left--
			return f
		}
	}
	return nil
}

func (r *relay) answer(w http.ResponseWriter, ex *exchange, status int, header http.Header, body string) {
	for k, vs := range header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	io.WriteString(w, body)
	ex.Status = status
	ex.ResponseHeaders = cleanHeaders(header)
	ex.respBody.WriteString(body)
	r.finish(ex)
}

func (r *relay) finish(ex *exchange) {
	ex.End = time.Now()
	dir := filepath.Join(r.out, fileSafe(ex.Label))
	name := fmt.Sprintf("%04d-%s", ex.Seq, ex.Leg)
	if ex.Vendor != "" {
		name += "-" + ex.Vendor
	}
	ex.File = filepath.Join(dir, name+".json")
	rec := struct {
		*exchange
		RequestBody  json.RawMessage `json:"requestBody,omitempty"`
		RequestText  string          `json:"requestText,omitempty"`
		ResponseBody json.RawMessage `json:"responseBody,omitempty"`
		ResponseText string          `json:"responseText,omitempty"`
	}{exchange: ex}
	if json.Valid(ex.reqBody) {
		rec.RequestBody = ex.reqBody
	} else {
		rec.RequestText = string(ex.reqBody)
	}
	if b := ex.respBody.Bytes(); json.Valid(b) {
		rec.ResponseBody = b
	} else {
		rec.ResponseText = string(b)
	}
	if b, err := json.MarshalIndent(rec, "", "  "); err == nil {
		os.MkdirAll(dir, 0o755)
		os.WriteFile(ex.File, b, 0o644)
	}
	r.mu.Lock()
	r.exchanges = append(r.exchanges, ex)
	r.mu.Unlock()
}

type tee struct {
	rc   io.ReadCloser
	buf  *bytes.Buffer
	done func()
	once sync.Once
}

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	t.buf.Write(p[:n])
	return n, err
}

func (t *tee) Close() error {
	err := t.rc.Close()
	t.once.Do(t.done)
	return err
}

var secretHeader = regexp.MustCompile(`(?i)auth|key|token|cookie|secret`)

func cleanHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, vs := range h {
		if secretHeader.MatchString(k) {
			continue
		}
		out[k] = strings.Join(vs, ", ")
	}
	return out
}

func cleanPath(path string, q url.Values) string {
	q.Del("key")
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

func fileSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == ' ' || r == ':' || r == '>' {
			return '_'
		}
		return r
	}, s)
}

func requestModel(vendor, path string, body []byte) string {
	if vendor == "gemini" {
		_, rest, ok := strings.Cut(path, "/models/")
		if !ok {
			return ""
		}
		m, _, _ := strings.Cut(rest, ":")
		return m
	}
	return gjson.GetBytes(body, "model").String()
}

func countsTokens(path string) bool {
	path, _, _ = strings.Cut(path, "?")
	return strings.HasSuffix(path, "/count_tokens") || strings.HasSuffix(path, "/input_tokens") || strings.HasSuffix(path, ":countTokens")
}

type sseEvent struct {
	name string
	data string
}

func sseEvents(b []byte) []sseEvent {
	var out []sseEvent
	var cur sseEvent
	var data []string
	flush := func() {
		if len(data) > 0 || cur.name != "" {
			cur.data = strings.Join(data, "\n")
			out = append(out, cur)
		}
		cur, data = sseEvent{}, nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "event:"):
			cur.name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	return out
}

func (e *exchange) streamed() bool {
	return strings.Contains(e.ResponseHeaders["Content-Type"], "event-stream")
}

func (e *exchange) payloads() []gjson.Result {
	if !e.streamed() {
		return []gjson.Result{gjson.ParseBytes(e.respBody.Bytes())}
	}
	var out []gjson.Result
	for _, ev := range sseEvents(e.respBody.Bytes()) {
		if gjson.Valid(ev.data) {
			out = append(out, gjson.Parse(ev.data))
		}
	}
	return out
}

type tokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
}

func (t *tokens) add(o tokens) {
	t.Input += o.Input
	t.Output += o.Output
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
}

func setIf(dst *int64, v gjson.Result) {
	if v.Exists() && v.Type == gjson.Number {
		*dst = v.Int()
	}
}

func (e *exchange) stopReason() string {
	reason := ""
	for _, p := range e.payloads() {
		if r := p.Get("delta.stop_reason"); r.Exists() && r.String() != "" {
			reason = r.String()
		}
		if r := p.Get("stop_reason"); r.Exists() && r.String() != "" {
			reason = r.String()
		}
	}
	return reason
}

func TestCrossProtocolBreaker(t *testing.T) {
	var calls atomic.Int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"code":503,"message":"The model is overloaded.","status":"UNAVAILABLE"}}`)
			return
		}
		io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"pong"}]},"finishReason":"STOP"}]}`)
	}))
	defer vendor.Close()
	up, _ := url.Parse(vendor.URL)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	r, err := startRelay(addr, t.TempDir(), up, map[string]*url.URL{"gemini": up})
	if err != nil {
		t.Fatal(err)
	}
	call := func(model string) (int, string) {
		resp, err := http.Post("http://"+addr+"/vendor/gemini/v1beta/models/"+model+":generateContent", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	first, body := call("gemini-4-hydrogen")
	again, replayed := call("gemini-4-hydrogen")
	if first != 503 || again != 503 || replayed != body || calls.Load() != 1 {
		t.Fatalf("after the vendor's 503 the relay answered %d %q, the vendor was called %d times", again, replayed, calls.Load())
	}
	if status, _ := call("gemini-4-carbon"); status != 200 || calls.Load() != 2 {
		t.Fatalf("another model on the same vendor got %d after %d vendor calls", status, calls.Load())
	}
	r.reset()
	if status, _ := call("gemini-4-hydrogen"); status != 200 || calls.Load() != 3 {
		t.Fatalf("after the reset the relay answered %d, the vendor was called %d times", status, calls.Load())
	}
	if !r.recorded(time.Minute) {
		t.Fatal("relay has pending calls")
	}
	exs := r.since(0, legVendor)
	slices.SortFunc(exs, func(a, b *exchange) int { return a.Seq - b.Seq })
	if len(exs) != 4 || exs[1].Injected != injectedBreaker || exs[0].Injected != "" || !availabilityError(exs[0]) {
		t.Fatalf("the relay recorded %d calls", len(exs))
	}
}

func TestCrossProtocolRecorded(t *testing.T) {
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"po\"}]}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ng\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer vendor.Close()
	up, _ := url.Parse(vendor.URL)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	r, err := startRelay(addr, t.TempDir(), up, map[string]*url.URL{"gemini": up})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		resp, err := http.Post("http://"+addr+"/vendor/gemini/v1beta/models/gemini-4-hydrogen:streamGenerateContent?alt=sse", "application/json", strings.NewReader(`{}`))
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		r.mu.Lock()
		begun := r.seq
		r.mu.Unlock()
		if begun == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the call never reached the relay")
		}
	}
	if !r.recorded(time.Minute) {
		t.Fatal("the relay never recorded the call")
	}
	exs := r.since(0, legVendor)
	if len(exs) != 1 || exs[0].answer().text != "pong" {
		t.Fatalf("once recorded, the relay holds %d calls", len(exs))
	}
}
