// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

type streamShape struct {
	name    string
	path    string
	headers map[string]string
	body    []byte
	vendor  string
	ctype   string
	events  []string
	cut     int
}

var sseBoundary = regexp.MustCompile(`\r?\n\r?\n`)

func splitEvents(stream string) []string {
	var out []string
	for stream != "" {
		loc := sseBoundary.FindStringIndex(stream)
		if loc == nil {
			return append(out, stream)
		}
		out = append(out, stream[:loc[1]])
		stream = stream[loc[1]:]
	}
	return out
}

func streamShapes(t *testing.T) []streamShape {
	t.Helper()
	var shapes []streamShape
	rs := map[string]recorded{}
	for _, r := range loadReplay(t) {
		rs[r.Name] = r
	}
	for _, s := range []struct {
		name   string
		vendor string
		cut    int
	}{
		{"claude-code-1", vendors.Anthropic, 8},
		{"codex-1", vendors.OpenAI, 12},
	} {
		r := rs[s.name]
		shapes = append(shapes, streamShape{name: s.name, path: r.Path, headers: r.Headers, body: []byte(r.Body),
			vendor: s.vendor, ctype: r.ContentType, events: splitEvents(r.Response), cut: s.cut})
	}
	return shapes
}

func (e *env) cancelWhenQuiet(path string, headers map[string]string, body []byte, pause time.Duration) []byte {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+path, bytesReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+e.token())
	chunks := make(chan []byte)
	go func() {
		defer close(chunks)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		for {
			buf := make([]byte, 4096)
			n, err := resp.Body.Read(buf)
			if n > 0 {
				chunks <- buf[:n]
			}
			if err != nil {
				return
			}
		}
	}()
	var got []byte
	var quiet <-chan time.Time
	for {
		select {
		case b, ok := <-chunks:
			if !ok {
				e.t.Fatalf("the stream ended before the harness cancelled it: %s", got)
			}
			got = append(got, b...)
			quiet = time.After(pause)
		case <-quiet:
			cancel()
			for range chunks {
			}
			return got
		}
	}
}

func TestNativeSpeedReports(t *testing.T) {
	x := newEnv(t)
	const openAIUsage = `"usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15}`
	const created = `data: {"type":"response.created","response":{"service_tier":"priority","usage":null}}` + "\n\n"
	const start = `data: {"type":"message_start","message":{"usage":{"speed":"fast","input_tokens":12,"output_tokens":1}}}` + "\n\n"
	const stop = `data: {"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		name                              string
		vendor                            string
		request, reply, mode, speed, kind string
	}{
		{"alias", vendors.OpenAI, `"service_tier":"fast"`, `{"service_tier":"priority",` + openAIUsage + `}`, "fast", "fast", "final"},
		{"standard", vendors.OpenAI, `"service_tier":"default"`, `{"service_tier":"default",` + openAIUsage + `}`, "", "standard", "final"},
		{"auto", vendors.OpenAI, `"service_tier":"auto"`, `{"service_tier":"auto",` + openAIUsage + `}`, "", "", "final"},
		{"unconfirmed", vendors.OpenAI, `"service_tier":"priority"`, `{` + openAIUsage + `}`, "fast", "", "final"},
		{"contradictory", vendors.OpenAI, `"service_tier":"fast"`, `{"service_tier":"priority","service_tier":"default",` + openAIUsage + `}`, "fast", "", "final"},
		{"speed only", vendors.OpenAI, `"service_tier":"priority"`, `{"service_tier":"fast"}`, "fast", "fast", "missing"},
		{"zero", vendors.OpenAI, `"service_tier":"priority"`, `{"service_tier":"default","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}`, "fast", "standard", "final"},
		{"stream fast", vendors.OpenAI, `"service_tier":"fast"`, created + `data: {"type":"response.completed","response":{"service_tier":"fast",` + openAIUsage + `}}` + "\n\n", "fast", "fast", "final"},
		{"downgrade", vendors.OpenAI, `"service_tier":"priority"`, created + `data: {"type":"response.completed","response":{"service_tier":"default",` + openAIUsage + `}}` + "\n\n", "fast", "standard", "final"},
		{"no terminal tier", vendors.OpenAI, `"service_tier":"priority"`, created + `data: {"type":"response.completed","response":{` + openAIUsage + `}}` + "\n\n", "fast", "", "final"},
		{"terminal tier only", vendors.OpenAI, `"service_tier":"priority"`, created + `data: {"type":"response.completed","response":{"service_tier":"default"}}` + "\n\n", "fast", "standard", "missing"},
		{"stream auto", vendors.OpenAI, `"service_tier":"priority"`, created + `data: {"type":"response.completed","response":{"service_tier":"auto"}}` + "\n\n", "fast", "", "missing"},
		{"early EOF", vendors.OpenAI, `"service_tier":"priority"`, created, "fast", "", "missing"},
		{"truncated terminal", vendors.OpenAI, `"service_tier":"priority"`, created + `data: {"type":"response.completed","response":{"service_tier":"priority"`, "fast", "", "missing"},
		{"prior report only", vendors.OpenAI, `"service_tier":"priority"`, `data: {"type":"response.created","response":{"service_tier":"priority",` + openAIUsage + `}}` + "\n\n" + `data: {"type":"response.completed","response":{}}` + "\n\n", "fast", "", "partial"},
		{"messages", vendors.Anthropic, `"speed":"fast"`, `{"usage":{"input_tokens":12,"output_tokens":3,"speed":"fast"}}`, "fast", "fast", "final"},
		{"capacity", vendors.Anthropic, `"speed":"fast"`, `{"usage":{"input_tokens":12,"output_tokens":3,"service_tier":"priority"}}`, "fast", "", "final"},
		{"capacity only", vendors.Anthropic, `"service_tier":"priority"`, `{"usage":{"speed":"standard"}}`, "", "standard", "missing"},
		{"start only", vendors.Anthropic, `"speed":"fast"`, start + `data: {"type":"message_delta","usage":{"output_tokens":3}}` + "\n\n" + stop, "fast", "fast", "final"},
		{"updated", vendors.Anthropic, `"speed":"fast"`, start + `data: {"type":"message_delta","usage":{"output_tokens":3,"speed":"standard"}}` + "\n\n" + stop, "fast", "standard", "final"},
	} {
		path, model := "/v1/responses", "gpt-5.5"
		if tc.vendor == vendors.Anthropic {
			path, model = "/v1/messages", "claude-opus-5-5"
		}
		stream := strings.HasPrefix(tc.reply, "data:")
		ctype := "application/json"
		if stream {
			ctype = "text/event-stream"
		}
		body := fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, model, stream, tc.request)
		up := x.vendor(tc.vendor)
		up.reply(200, ctype, []byte(tc.reply))
		before := len(x.waitCalls(0))
		resp, got := x.do(http.MethodPost, path, nil, []byte(body))
		if resp.StatusCode != 200 || string(got) != tc.reply || string(up.last(t).Body) != body {
			t.Fatalf("%s: passthrough changed the request or response", tc.name)
		}
		calls := x.waitCalls(before + 1)
		if len(calls) != before+1 || !calls[before].OK || calls[before].Mode != tc.mode || calls[before].ServedSpeed != tc.speed || calls[before].ReportKind != tc.kind {
			t.Errorf("%s: %+v, want requested %q served %q %s", tc.name, calls[before:], tc.mode, tc.speed, tc.kind)
		}
		if asked := x.askedDetails(); len(asked) != before+1 || asked[before]["mode"] != tc.mode {
			t.Errorf("%s: models.use was asked for %v, want mode %q", tc.name, asked[before:], tc.mode)
		}
	}
}

func TestFailedResponsesKeepFinalReports(t *testing.T) {
	x := newEnv(t)
	const failed = `{"status":"failed","service_tier":"default","usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15}}`
	for i, stream := range []bool{false, true} {
		reply, ctype := failed, "application/json"
		if stream {
			reply, ctype = `data: {"type":"response.failed","response":`+failed+"}\n\n", "text/event-stream"
		}
		x.openai.reply(200, ctype, []byte(reply))
		x.do(http.MethodPost, "/v1/responses", nil, []byte(fmt.Sprintf(`{"model":"gpt-5.5","service_tier":"fast","stream":%t}`, stream)))
		calls := x.waitCalls(i + 1)
		if len(calls) != i+1 || calls[i].OK || calls[i].ServedSpeed != "standard" || calls[i].ReportKind != "final" || calls[i].Usage != (usage.Tokens{Input: 12, Output: 3}) {
			t.Errorf("stream=%t: %+v", stream, calls[i:])
		}
	}
}

func TestNativeResponsesSpeedAcrossChunks(t *testing.T) {
	x := newEnv(t)
	const start = `data: {"type":"response.created","response":{"service_tier":"priority"}}` + "\r\n\r\n"
	const request = `{"model":"gpt-5.5","service_tier":"fast","stream":true}`
	for i, tc := range []struct {
		last, speed string
		ok          bool
	}{
		{`data: {"type":"response.completed","response":{"service_tier":"priority"}}` + "\r\n\r\n", "fast", true},
		{`data: {"type":"response.incomplete","response":{"service_tier":"default","incomplete_details":{"reason":"max_output_tokens"}}}` + "\n\n", "standard", true},
		{`data: {"type":"response.failed","response":{"service_tier":"default"}}` + "\n\n", "standard", false},
		{`data: {"type":"response.completed","response":{"service_tier":"priority","service_tier":"default"}}` + "\n\n", "", true},
		{"", "", false},
	} {
		x.openai.mu.Lock()
		x.openai.chunk = 1
		x.openai.mu.Unlock()
		stream := []byte(start + tc.last)
		if tc.last == "" {
			x.openai.replyAndHold("text/event-stream", stream)
			x.cancelWhenQuiet("/v1/responses", nil, []byte(request), 500*time.Millisecond)
		} else {
			x.openai.reply(200, "text/event-stream", stream)
			_, b := x.do(http.MethodPost, "/v1/responses", nil, []byte(request))
			if string(b) != string(stream) {
				t.Fatalf("case %d: stream bytes changed", i)
			}
		}
		calls := x.waitCalls(i + 1)
		if len(calls) != i+1 || calls[i].ServedSpeed != tc.speed || calls[i].OK != tc.ok || calls[i].ReportKind != "missing" {
			t.Errorf("case %d: %+v", i, calls[i:])
		}
	}
}

func TestAnAnswerThatBreaksOffHasFailed(t *testing.T) {
	x := newEnv(t)
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Length", "100")
		}
		_, _ = io.WriteString(w, "data: {}\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer vendor.Close()
	x.projects.put(vendors.Provider{Project: projectID, Name: "acme", Protocols: []string{vendors.Anthropic}, BaseURL: vendor.URL, APIKey: "sk", Models: []string{"m"}, Status: statusOK})
	resp, _ := x.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"acme/m"}`))
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("a whole answer that breaks off reached the harness with %d", resp.StatusCode)
	}
	req, err := http.NewRequest(http.MethodPost, x.srv.URL+"/v1/messages", strings.NewReader(`{"model":"acme/m","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+x.token())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("a stream that breaks off reached the harness as a complete one")
	}
	calls := x.waitCalls(2)
	if len(calls) != 2 || calls[0].OK || calls[1].OK {
		t.Errorf("recorded %+v, want two failed calls", calls)
	}
}

func TestAResponsesStreamEndsWithItsEndingEvent(t *testing.T) {
	x := newEnv(t)
	const stream = `data: {"type":"response.created","response":{}}` + "\n\n" + `data: {"type":"response.completed","response":{}}` + "\n\n"
	x.openai.replyAndHold("text/event-stream", []byte(stream))
	_, got := x.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"gpt-5.5","stream":true}`))
	x.openai.mu.Lock()
	defer x.openai.mu.Unlock()
	if string(got) != stream || x.openai.letGo {
		t.Errorf("the harness got %d of %d bytes; the vendor ended it: %v", len(got), len(stream), x.openai.letGo)
	}
}

func TestSpeedAuthorization(t *testing.T) {
	x := newEnv(t)
	x.refuse = "fast not available"
	for _, tc := range []struct {
		path, body string
		code       int
		kind       string
	}{
		{"/v1/responses", `{"model":"gpt-5.5","service_tier":"fast"}`, 403, "permission_error"},
		{"/v1/responses", `{"model":"gpt-5.5","service_tier":"priority"}`, 403, "permission_error"},
		{"/v1/responses", `{"model":"gpt-5.5","service_tier":"ultrafast"}`, 400, "invalid_request_error"},
		{"/v1/responses", `{"model":"gpt-5.5","service_tier":"new-tier"}`, 400, "invalid_request_error"},
		{"/v1/responses", `{"model":"gpt-5.5","service_tier":"default","service_tier":"fast"}`, 400, "invalid_request_error"},
		{"/v1/messages", `{"model":"claude-opus-5-5","speed":"ultrafast"}`, 400, "invalid_request_error"},
		{"/v1/messages", `{"model":"claude-opus-5-5","speed":true}`, 400, "invalid_request_error"},
	} {
		resp, got := x.do(http.MethodPost, tc.path, nil, []byte(tc.body))
		if resp.StatusCode != tc.code || gjson.GetBytes(got, "error.type").String() != tc.kind {
			t.Errorf("%s: %d %s", tc.body, resp.StatusCode, got)
		}
	}
	if asked := x.askedDetails(); len(asked) != 2 || asked[0]["mode"] != "fast" || asked[1]["mode"] != "fast" || x.openai.count()+x.anthropic.count() != 0 || len(x.waitCalls(0)) != 0 {
		t.Fatalf("rejected call reached the vendor, was counted or asked for the wrong mode: %v", asked)
	}
	x.projects.put(vendors.Provider{Project: projectID, Name: "openai", Protocols: []string{vendors.OpenAI}, BaseURL: x.openai.srv.URL, APIKey: "project-test", Models: []string{"gpt-5.5"}, Status: statusOK})
	x.mu.Lock()
	x.allowErr = errors.New("offline")
	x.mu.Unlock()
	for range 2 {
		resp, _ := x.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"openai/gpt-5.5","service_tier":"fast"}`))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("plugin error blocked the project request: %d", resp.StatusCode)
		}
	}
	if asked := x.askedDetails(); len(asked) != 4 || asked[3]["scope"] != "project" || asked[3]["mode"] != "fast" {
		t.Errorf("project auth: %+v", asked)
	}
	if calls := x.waitCalls(2); len(calls) != 2 || calls[0].Scope != "project" || calls[0].Mode != "fast" || calls[0].ReportKind != "missing" {
		t.Fatalf("unreported generations: %+v", calls)
	}
}

type pausedWriter struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	resume  chan struct{}
}

func (w *pausedWriter) Write(b []byte) (int, error) {
	close(w.writing)
	<-w.resume
	return w.ResponseRecorder.Write(b)
}

func TestRecordAfterResponse(t *testing.T) {
	x := newEnv(t)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.5"}`))
	r.Header.Set("Authorization", "Bearer "+x.token())
	w := &pausedWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); x.h.ServeHTTP(w, r) }()
	<-w.writing
	if calls := x.waitCalls(0); len(calls) != 0 {
		t.Errorf("recorded before the response was written: %+v", calls)
	}
	close(w.resume)
	<-done
	if calls := x.waitCalls(0); len(calls) != 1 {
		t.Errorf("recorded %d times", len(calls))
	}
}

func TestStreamRecordsTheVendorsLastReportedUsage(t *testing.T) {
	e := newEnv(t)
	for _, s := range streamShapes(t) {
		whole := strings.Join(s.events, "")
		prefix := strings.Join(s.events[:s.cut], "")
		if u := vendorUsage(s.vendor, whole); u.Output == 0 {
			t.Fatalf("%s: the recording reports no output: %+v", s.name, u)
		}
		if u := vendorUsage(s.vendor, prefix); s.vendor != vendors.OpenAI && u.Output == 0 {
			t.Fatalf("%s: the vendor reports no usage before the cut: %+v", s.name, u)
		}
		for _, c := range []struct {
			name   string
			stream string
			send   func(pause time.Duration) int
		}{
			{"complete", whole, func(time.Duration) int {
				e.vendor(s.vendor).reply(http.StatusOK, s.ctype, []byte(whole))
				resp, _ := e.do(http.MethodPost, s.path, s.headers, s.body)
				return resp.StatusCode
			}},
			{"ended-by-vendor", prefix, func(time.Duration) int {
				e.vendor(s.vendor).reply(http.StatusOK, s.ctype, []byte(prefix))
				resp, _ := e.do(http.MethodPost, s.path, s.headers, s.body)
				return resp.StatusCode
			}},
			{"cancelled-by-harness", prefix, func(pause time.Duration) int {
				e.vendor(s.vendor).replyAndHold(s.ctype, []byte(prefix))
				if got := e.cancelWhenQuiet(s.path, s.headers, s.body, pause); len(got) == 0 {
					return 0
				}
				return http.StatusOK
			}},
		} {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				want := vendorUsage(s.vendor, c.stream)
				for pause := 500 * time.Millisecond; ; pause *= 2 {
					before := len(e.waitCalls(0))
					if code := c.send(pause); code != http.StatusOK {
						t.Fatalf("the harness got %d", code)
					}
					calls := e.waitCalls(before + 1)
					if len(calls) != before+1 {
						t.Fatalf("%d calls recorded, want %d", len(calls)-before, 1)
					}
					got := calls[before].Usage
					if got == want {
						return
					}
					// A harness that cancels may have taken a pause of the machine for the end.
					if c.name != "cancelled-by-harness" || pause > 8*time.Second {
						t.Fatalf("recorded %+v, the vendor reported %+v", got, want)
					}
				}
			})
		}
	}
}

func TestAReportThatCannotBeWrittenIsTriedAgainAndThenLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log strings.Builder
		var attempts []usage.ModelCall
		h := &Handler{Config: Config{Log: slog.New(slog.NewTextHandler(&log, nil)), Record: func(_ context.Context, c usage.ModelCall) error {
			attempts = append(attempts, c)
			return errors.New("no receipt")
		}}, life: t.Context()}
		c := &call{ModelCall: usage.ModelCall{ID: "mcall_1", Mode: "fast"}, ctx: t.Context(), start: time.Now(), status: http.StatusOK, provider: &vendors.Provider{},
			answer: vendors.Answer{Protocol: vendors.Anthropic}}
		c.answer.Whole([]byte(`{"type":"message","usage":{"input_tokens":5,"output_tokens":1,"speed":"standard"}}`))
		h.finish(httptest.NewRecorder(), c)
		if len(attempts) != 5 || !strings.Contains(log.String(), "usage not recorded") || !strings.Contains(log.String(), "mcall_1") {
			t.Fatalf("%d writes, log %q", len(attempts), log.String())
		}
		for _, a := range attempts {
			if a != attempts[0] || a.ID != "mcall_1" || a.Usage.Input != 5 || a.ServedSpeed != "standard" || !a.OK {
				t.Fatalf("a later attempt wrote something else: %+v", a)
			}
		}
	})
}

// vendorUsage is the last counts of a stream, each as its event has it.
func vendorUsage(vendor, stream string) usage.Tokens {
	var u usage.Tokens
	for line := range strings.Lines(stream) {
		data, _ := strings.CutPrefix(line, "data:")
		at, read := "response.usage", "input_tokens_details.cached_tokens"
		if vendor == vendors.Anthropic {
			if at, read = "usage", "cache_read_input_tokens"; gjson.Get(data, "message").Exists() {
				at = "message.usage"
			}
		}
		counts := gjson.Get(data, at)
		if in := counts.Get("input_tokens"); in.Exists() {
			u.Input, u.CacheRead, u.CacheWrite = in.Int(), counts.Get(read).Int(), counts.Get("cache_creation_input_tokens").Int()
			if vendor == vendors.OpenAI {
				u.Input -= u.CacheRead
			}
		}
		if out := counts.Get("output_tokens"); out.Exists() {
			u.Output = out.Int()
		}
	}
	return u
}
