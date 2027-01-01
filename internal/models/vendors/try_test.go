// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wenfengwang/paddock/internal/platform/netcause/leaktest"
)

const triedKey = "sk-tried-key-0123456789"

// A triedVendor answers by "METHOD /path?query", and any other request with 404.
type triedVendor struct {
	*Provider
	asked  []string
	bodies []string
	header http.Header
}

type said struct {
	status int
	body   string
}

func newTriedVendor(t *testing.T, kind Kind, answers map[string]said) *triedVendor {
	t.Helper()
	v := &triedVendor{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		v.asked = append(v.asked, r.Method+" "+r.URL.RequestURI())
		v.bodies, v.header = append(v.bodies, string(body)), r.Header
		answer, ok := answers[r.Method+" "+r.URL.RequestURI()]
		if !ok {
			answer = said{http.StatusNotFound, `{"error":{"message":"no such route"}}`}
		}
		w.Header().Set("Location", "/moved")
		w.WriteHeader(answer.status)
		io.WriteString(w, answer.body)
	}))
	t.Cleanup(srv.Close)
	v.Provider = &Provider{Project: "p", Name: "own", Kind: kind, BaseURL: srv.URL, APIKey: triedKey}
	return v
}

// official makes the vendor's address the kind's own.
func (v *triedVendor) official(t *testing.T) *triedVendor {
	was := kinds[v.Kind]
	t.Cleanup(func() { kinds[v.Kind] = was })
	now := was
	now.base, v.BaseURL = v.BaseURL, ""
	kinds[v.Kind] = now
	return v
}

func (v *triedVendor) try(t *testing.T, model string) ([]string, *Fault) {
	return Try(t.Context(), Transport(), v.Provider, model)
}

func TestTryReadsTheListOfModels(t *testing.T) {
	for _, own := range []bool{true, false} {
		openai := newTriedVendor(t, OpenAI, map[string]said{
			"GET /v1/models": {200, `{"data":[{"id":"model-a"},{"id":"model-b"}],"has_more":true,"last_id":"model-b"}`},
		})
		anthropic := newTriedVendor(t, Anthropic, map[string]said{
			"GET /v1/models?limit=1000": {200,
				`{"data":[{"id":"model-a"},{"id":"model/b"}],"has_more":true,"last_id":"model/b"}`},
			"GET /v1/models?limit=1000&after_id=model%2Fb": {200,
				`{"data":[{"id":"model-c"}],"has_more":false,"last_id":"model-c"}`},
		})
		if !own {
			openai.official(t)
			anthropic.official(t)
		}
		ids, fault := openai.try(t, "ignored")
		if fault != nil || !slices.Equal(ids, []string{"model-a", "model-b"}) || len(openai.asked) != 1 {
			t.Errorf("OpenAI: %v, %+v, asked %v", ids, fault, openai.asked)
		}
		if h := openai.header; h.Get("Authorization") != "Bearer "+triedKey || h.Get("Anthropic-Version") != "" {
			t.Errorf("OpenAI's headers: %v", h)
		}
		ids, fault = anthropic.try(t, "")
		if fault != nil || !slices.Equal(ids, []string{"model-a", "model/b", "model-c"}) || len(anthropic.asked) != 2 {
			t.Errorf("Anthropic: %v, %+v, asked %v", ids, fault, anthropic.asked)
		}
		h := anthropic.header
		if h.Get("X-Api-Key") != triedKey || h.Get("Anthropic-Version") != "2023-06-01" || h.Get("Authorization") != "" {
			t.Errorf("Anthropic's headers: %v", h)
		}
	}
	empty := newTriedVendor(t, OpenAI, map[string]said{"GET /v1/models": {200, `{"data":[]}`}})
	if ids, fault := empty.try(t, ""); fault != nil || ids == nil || len(ids) != 0 {
		t.Errorf("an empty list: %#v, %+v; want an empty list, not none", ids, fault)
	}
	endless := newTriedVendor(t, Anthropic, map[string]said{
		"GET /v1/models?limit=1000":            {200, `{"data":[{"id":"m"}],"has_more":true,"last_id":"m"}`},
		"GET /v1/models?limit=1000&after_id=m": {200, `{"data":[{"id":"m"}],"has_more":true,"last_id":"m"}`},
	})
	if ids, fault := endless.try(t, ""); fault != nil || len(ids) != 50 {
		t.Errorf("a list without an end: %d ids, %+v; want 50 pages", len(ids), fault)
	}
}

func TestTryAsksForOneTokenWhereNoListIsServed(t *testing.T) {
	const gemini = "POST /v1beta/models/gemini-4-neon:generateContent"
	for _, c := range []struct {
		kind       Kind
		listStatus int
		models     []string
		model      string
		path, body string
	}{
		{Anthropic, 404, []string{"first", "second"}, "", "POST /v1/messages",
			`{"model":"first","max_tokens":1,"messages":[{"role":"user","content":"x"}]}`},
		{OpenAI, 405, []string{"first"}, "org/named:1", "POST /v1/responses",
			`{"model":"org/named:1","input":"x","max_output_tokens":16}`},
		{Gemini, 0, []string{"gemini-4-neon"}, "", gemini,
			`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"maxOutputTokens":1}}`},
	} {
		list := "GET /v1/models"
		if c.kind == Anthropic {
			list += "?limit=1000"
		}
		v := newTriedVendor(t, c.kind, map[string]said{
			list:   {c.listStatus, ""},
			c.path: {200, "data: not JSON, as some answer\n"},
		})
		v.Models = c.models
		want := []string{list, c.path}
		if c.kind == Gemini {
			v.official(t)
			want = want[1:]
		}
		ids, fault := v.try(t, c.model)
		if ids != nil || fault != nil || !slices.Equal(v.asked, want) || v.bodies[len(v.bodies)-1] != c.body {
			t.Errorf("%s: %v, %+v, asked %v, last with %s", c.kind, ids, fault, v.asked, v.bodies)
		}
		if c.kind == Gemini && (v.header.Get("X-Goog-Api-Key") != triedKey || v.header.Get("Authorization") != "") {
			t.Errorf("Gemini's headers: %v", v.header)
		}
	}
	for kind, asked := range map[Kind]int{Gemini: 0, OpenAI: 1} {
		v := newTriedVendor(t, kind, nil)
		if _, fault := v.try(t, ""); fault != NoModel || len(v.asked) != asked {
			t.Errorf("%s without a list and a model: %+v, asked %v", kind, fault, v.asked)
		}
	}
}

func TestTrySaysWhatTheVendorRefuses(t *testing.T) {
	const (
		list     = "GET /v1/models"
		request  = "POST /v1/responses"
		generate = "POST /v1beta/models/m:generateContent"
		invalid  = `{"error":{"message":"not valid","details":[{"reason":"OTHER"},{"reason":"API_KEY_INVALID"}]}}`
	)
	refusal := func(message string) string { return `{"error":{"type":"x","message":"` + message + `"}}` }
	for _, c := range []struct {
		name     string
		kind     Kind
		official bool
		answers  map[string]said
		want     Fault
	}{
		{"a wrong key", OpenAI, false, map[string]said{list: {401, refusal("no")}},
			Fault{Status: 401, Key: true, Text: "the provider answered 401: no"}},
		{"a forbidden key", OpenAI, true, map[string]said{list: {403, `{"message":"not here"}`}},
			Fault{Status: 403, Key: true, Text: "the provider answered 403: not here"}},
		{"a vendor that fails", OpenAI, false, map[string]said{list: {500, ""}},
			Fault{Status: 500, Text: "the provider answered 500"}},
		{"no list at the official address", OpenAI, true, map[string]said{request: {200, "{}"}},
			Fault{Status: 404, Text: "the provider answered 404: no such route"}},
		{"a list that is refused is not a model", OpenAI, false, map[string]said{list: {400, refusal("bad")}},
			Fault{Status: 400, Text: "the provider answered 400: bad"}},
		{"a page of a website", OpenAI, false, map[string]said{list: {200, "<html>hello</html>"}},
			Fault{Status: 200, Text: "the provider's answer is not a list of models"}},
		{"a bare array", OpenAI, false, map[string]said{list: {200, `[{"id":"m"}]`}},
			Fault{Status: 200, Text: "the provider's answer is not a list of models"}},
		{"another address", OpenAI, false, map[string]said{list: {302, "moved"}, "GET /moved": {200, `{"data":[]}`}},
			Fault{Status: 302, Text: "the provider answered 302: moved"}},
		{"a wrong key for one token", OpenAI, false, map[string]said{request: {401, refusal("no")}},
			Fault{Status: 401, Key: true, Text: "the provider answered 401: no"}},
		{"an unknown model", OpenAI, false, map[string]said{request: {404, refusal("no m")}},
			Fault{Status: 404, Model: true, Text: "model m: the provider answered 404: no m"}},
		{"a model that cannot", OpenAI, false, map[string]said{request: {400, "cannot"}},
			Fault{Status: 400, Model: true, Text: "model m: the provider answered 400: cannot"}},
		{"too many requests", OpenAI, false, map[string]said{request: {429, refusal("later")}},
			Fault{Status: 429, Text: "the provider answered 429: later"}},
		{"a wrong key of Gemini", Gemini, true, map[string]said{generate: {400, invalid}},
			Fault{Status: 400, Key: true, Text: "the provider answered 400: not valid"}},
		{"a forbidden key of Gemini", Gemini, false, map[string]said{generate: {403, refusal("no")}},
			Fault{Status: 403, Key: true, Text: "the provider answered 403: no"}},
		{"an unknown model of Gemini", Gemini, false, map[string]said{generate: {404, refusal("no m")}},
			Fault{Status: 404, Model: true, Text: "model m: the provider answered 404: no m"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newTriedVendor(t, c.kind, c.answers)
			if c.official {
				v.official(t)
			}
			if ids, fault := v.try(t, "m"); ids != nil || fault == nil || *fault != c.want {
				t.Fatalf("%v, %+v; want %+v; asked %v", ids, fault, c.want, v.asked)
			}
		})
	}
}

func TestTryNeverShowsTheKey(t *testing.T) {
	for name, body := range map[string]string{
		"message": `{"error":{"message":"bad key ` + triedKey + ` or ` + triedKey + `"}}`,
		"page":    "<p>" + triedKey + "</p>",
		"cut":     strings.Repeat("x", 390) + triedKey,
		"long":    strings.Repeat("密钥", 1000),
		"broken":  "bad \xff\xfe bytes",
	} {
		_, fault := newTriedVendor(t, OpenAI, map[string]said{"GET /v1/models": {401, body}}).try(t, "")
		if fault == nil || strings.Contains(fault.Text, triedKey[:10]) {
			t.Fatalf("%s: %+v, want it without the key", name, fault)
		}
		if !utf8.ValidString(fault.Text) || utf8.RuneCountInString(fault.Text) > 430 {
			t.Errorf("%s: %q, want at most 400 characters of UTF-8", name, fault.Text)
		}
	}
}

type brokenWay struct{ error }

func (b brokenWay) RoundTrip(*http.Request) (*http.Response, error) { return nil, b.error }

func TestTryWithoutAnAnswer(t *testing.T) {
	defer func(was time.Duration) { tryTimeout = was }(tryTimeout)
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer silent.Close()
	defer close(release)
	closed := httptest.NewServer(nil)
	closed.Close()
	const private = "a connection to a private or link-local address is not allowed"
	for _, c := range []struct {
		base    string
		vendors http.RoundTripper
		limit   time.Duration
		want    string
	}{
		{silent.URL, Transport(), 100 * time.Millisecond, "the provider did not answer within 10 seconds"},
		{closed.URL, Transport(), tryTimeout, "connection refused"},
		{"http://10.255.255.1", Transport(), tryTimeout, private},
		{"http://169.254.169.254", Transport(), tryTimeout, private},
		{"https://llm.example.com", brokenWay{errors.New("proxyconnect tcp: dial tcp 10.0.0.9:3128: odd")}, tryTimeout, "connection failed"},
	} {
		tryTimeout = c.limit
		ids, fault := Try(t.Context(), c.vendors, &Provider{Kind: OpenAI, BaseURL: c.base, APIKey: triedKey}, "m")
		if ids != nil || fault == nil || fault.Cause == nil || strings.Contains(fault.Cause.Error(), triedKey) {
			t.Fatalf("%s: %v, %+v; want a fault with its cause", c.base, ids, fault)
		}
		leaktest.NoForeignAddresses(t, fault.Text)
		if fault.Cause = nil; *fault != (Fault{Text: c.want}) {
			t.Errorf("%s: %+v, want %q", c.base, fault, c.want)
		}
	}
}
