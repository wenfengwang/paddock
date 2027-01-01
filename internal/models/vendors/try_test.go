// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/models/vendors/vendortest"
	"github.com/wenfengwang/paddock/internal/platform/netcause/leaktest"
)

const triedKey = "sk-tried-key-0123456789"

type said struct {
	status int
	body   string
}

// A triedVendor answers by "METHOD /path?query" and turn, and any other request with 404.
type triedVendor struct {
	*Provider
	mu     sync.Mutex
	asked  []string
	bodies map[string][]string
	header map[string]http.Header
}

func newTriedVendor(t *testing.T, protocols []string, answers map[string][]said) *triedVendor {
	t.Helper()
	v := &triedVendor{bodies: map[string][]string{}, header: map[string]http.Header{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		at := r.Method + " " + r.URL.RequestURI()
		v.mu.Lock()
		v.asked = append(v.asked, at)
		v.bodies[at], v.header[at] = append(v.bodies[at], string(body)), r.Header
		answer := said{http.StatusNotFound, `{"error":{"message":"no such route"}}`}
		if all := answers[at]; len(all) > 0 {
			answer = all[min(len(v.bodies[at]), len(all))-1]
		}
		v.mu.Unlock()
		w.Header().Set("Location", "/moved")
		w.WriteHeader(answer.status)
		io.WriteString(w, answer.body)
	}))
	t.Cleanup(srv.Close)
	v.Provider = &Provider{Project: "p", Name: "own", Protocols: protocols, BaseURL: srv.URL, APIKey: triedKey}
	return v
}

const (
	askMessages  = "POST /v1/messages"
	askResponses = "POST /v1/responses"
)

func calls(protocol string) said {
	return said{200, vendortest.Calls(protocol, tool, "call_own", `{"word":"steady"}`)}
}

func says(protocol string) said { return said{200, vendortest.Says(protocol)} }

func TestTryHoldsAConversationInEachProtocol(t *testing.T) {
	v := newTriedVendor(t, []string{OpenAI, Anthropic}, map[string][]said{
		askMessages:  {calls(Anthropic), says(Anthropic)},
		askResponses: {calls(OpenAI), says(OpenAI)},
	})
	results := Try(t.Context(), ProjectTransport(), v.Provider, "org/m")
	if !slices.Equal(results, []Result{{Protocol: OpenAI}, {Protocol: Anthropic}}) {
		t.Fatalf("results %v", results)
	}
	if h := v.header[askResponses]; h.Get("Authorization") != "Bearer "+triedKey || h.Get("Anthropic-Version") != "" || h.Get("X-Api-Key") != "" {
		t.Errorf("OpenAI's headers: %v", h)
	}
	if h := v.header[askMessages]; h.Get("X-Api-Key") != triedKey || h.Get("Anthropic-Version") != "2023-06-01" || h.Get("Authorization") != "" {
		t.Errorf("Anthropic's headers: %v", h)
	}
	for at, want := range map[string][2]map[string]string{
		askMessages: {
			{"model": "org/m", "stream": "true", "tools.0.name": tool, "messages.#": "1"},
			{"tools.0.name": tool, "messages.#": "3", "messages.1.content.0.id": "call_own", "messages.1.content.0.input": `{"word":"steady"}`,
				"messages.2.content.0.tool_use_id": "call_own", "messages.2.content.0.cache_control.type": "ephemeral"},
		},
		askResponses: {
			{"model": "org/m", "stream": "true", "store": "false", "tools.0.name": tool, "input.#": "1"},
			{"tools.0.name": tool, "input.#": "3", "input.1.call_id": "call_own", "input.1.arguments": `{"word":"steady"}`, "input.2.call_id": "call_own"},
		},
	} {
		if len(v.bodies[at]) != 2 {
			t.Fatalf("%s: %d requests", at, len(v.bodies[at]))
		}
		for i, fields := range want {
			if !gjson.Valid(v.bodies[at][i]) {
				t.Fatalf("%s: %s", at, v.bodies[at][i])
			}
			for path, value := range fields {
				if got := gjson.Get(v.bodies[at][i], path).String(); got != value {
					t.Errorf("%s, request %d: %s = %q, want %q", at, i+1, path, got, value)
				}
			}
		}
	}
}

func TestTryMakesTheCallThatAModelDoesNot(t *testing.T) {
	for protocol, at := range map[string]string{Anthropic: askMessages, OpenAI: askResponses} {
		for name, first := range map[string]said{
			"only text": says(protocol),
			"no input":  {200, vendortest.Calls(protocol, tool, "call_own", `{"word":`)},
			"another":   {200, vendortest.Calls(protocol, "other", "call_own", `{}`)},
		} {
			v := newTriedVendor(t, []string{protocol}, map[string][]said{at: {first, says(protocol)}})
			if r := Try(t.Context(), ProjectTransport(), v.Provider, "m"); r[0].Fault != nil {
				t.Errorf("%s, %s: %s", protocol, name, r[0])
			}
			second := v.bodies[at][1]
			if strings.Contains(second, "call_own") || strings.Count(second, `"call_paddock_check"`) != 2 {
				t.Errorf("%s, %s: the second request is %s", protocol, name, second)
			}
		}
	}
}

func TestTrySaysWhatFails(t *testing.T) {
	refusal := func(message string) string { return `{"error":{"type":"x","message":"` + message + `"}}` }
	zero := strings.NewReplacer(`"output_tokens":5`, `"output_tokens":0`)
	type faults map[string]string
	for _, c := range []struct {
		name    string
		answers map[string][]said
		want    faults
	}{
		{"a wrong key", map[string][]said{askMessages: {{401, refusal("no")}}, askResponses: {{403, `{"message":"not here"}`}}},
			faults{Anthropic: "anthropic, tool call: the provider answered 401: no", OpenAI: "openai, tool call: the provider answered 403: not here"}},
		{"one protocol is not served", map[string][]said{askMessages: {calls(Anthropic), says(Anthropic)}},
			faults{OpenAI: "openai, tool call: the provider answered 404: no such route"}},
		{"a tool result is refused", map[string][]said{askMessages: {calls(Anthropic), {400, refusal("cache_control: extra input")}}, askResponses: {calls(OpenAI), says(OpenAI)}},
			faults{Anthropic: "anthropic, tool result: the provider answered 400: cache_control: extra input"}},
		{"another address", map[string][]said{askMessages: {{302, "moved"}}, askResponses: {{307, ""}}, "GET /moved": {says(Anthropic)}, "POST /moved": {says(OpenAI)}},
			faults{Anthropic: "anthropic, tool call: the provider answered 302: moved", OpenAI: "openai, tool call: the provider answered 307"}},
		{"an error within the stream", map[string][]said{
			askMessages:  {{200, "event: error\ndata: " + `{"type":"error","error":{"message":"overloaded"}}` + "\n\n"}},
			askResponses: {{200, "data: " + `{"type":"response.failed","response":{"status":"failed","error":{"message":"out of quota"}}}` + "\n\n"}}},
			faults{Anthropic: "anthropic, tool call: the provider's stream ended with an error: overloaded", OpenAI: "openai, tool call: the provider's stream ended with an error: out of quota"}},
		{"a stream that is cut", map[string][]said{askMessages: {{200, strings.Split(says(Anthropic).body, "event: message_delta")[0]}}, askResponses: {{200, "{}"}}},
			faults{Anthropic: "anthropic, tool call: the provider's answer is not a complete event stream", OpenAI: "openai, tool call: the provider's answer is not a complete event stream"}},
		{"no usage", map[string][]said{
			askMessages:  {{200, zero.Replace(says(Anthropic).body)}},
			askResponses: {calls(OpenAI), {200, strings.ReplaceAll(says(OpenAI).body, `"usage"`, `"used"`)}}},
			faults{Anthropic: "anthropic, tool call: the provider's answer does not say how many tokens it used", OpenAI: "openai, tool result: the provider's answer does not say how many tokens it used"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newTriedVendor(t, []string{Anthropic, OpenAI}, c.answers)
			for _, r := range Try(t.Context(), ProjectTransport(), v.Provider, "m") {
				got := ""
				if r.Fault != nil {
					got = r.String()
				}
				if got != c.want[r.Protocol] {
					t.Errorf("%s: %q, want %q", r.Protocol, got, c.want[r.Protocol])
				}
			}
			if slices.ContainsFunc(v.asked, func(at string) bool { return strings.HasSuffix(at, "/moved") }) {
				t.Errorf("a redirect was followed: %v", v.asked)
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
		v := newTriedVendor(t, []string{OpenAI}, map[string][]said{askResponses: {{401, body}}})
		fault := Try(t.Context(), ProjectTransport(), v.Provider, "m")[0].Fault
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
	for _, c := range []struct {
		base    string
		vendors http.RoundTripper
		limit   time.Duration
		want    string
	}{
		{silent.URL, ProjectTransport(), 100 * time.Millisecond, "the provider did not answer within 0 seconds"},
		{closed.URL, ProjectTransport(), tryTimeout, "connection refused"},
		{"http://10.255.255.1", ProjectTransport(), tryTimeout, ErrPrivate.Error()},
		{"http://169.254.169.254", ProjectTransport(), tryTimeout, ErrPrivate.Error()},
		{"http://169.254.169.254", DeploymentTransport(), tryTimeout, ErrBlocked.Error()},
		{"https://llm.example.com", brokenWay{errors.New("proxyconnect tcp: dial tcp 10.0.0.9:3128: odd")}, tryTimeout, "connection failed"},
	} {
		tryTimeout = c.limit
		fault := Try(t.Context(), c.vendors, &Provider{Protocols: []string{OpenAI}, BaseURL: c.base, APIKey: triedKey}, "m")[0].Fault
		if fault == nil || fault.Cause == nil || strings.Contains(fault.Cause.Error(), triedKey) {
			t.Fatalf("%s: %+v; want a fault with its cause", c.base, fault)
		}
		leaktest.NoForeignAddresses(t, fault.Text)
		if fault.Cause = nil; *fault != (Fault{Step: StepToolCall, Text: c.want}) {
			t.Errorf("%s: %+v, want %q", c.base, fault, c.want)
		}
	}
}

func TestListed(t *testing.T) {
	openai := map[string][]said{"GET /v1/models": {{200, `{"data":[{"id":"model-a"},{"id":"model-b"}],"has_more":true,"last_id":"model-b"}`}}}
	for _, c := range []struct {
		name      string
		protocols []string
		answers   map[string][]said
		want      []string
	}{
		{"OpenAI", []string{OpenAI, Anthropic}, openai, []string{"model-a", "model-b"}},
		{"Anthropic", []string{Anthropic}, map[string][]said{
			"GET /v1/models?limit=1000":                    {{200, `{"data":[{"id":"model/b"}],"has_more":true,"last_id":"model/b"}`}},
			"GET /v1/models?limit=1000&after_id=model%2Fb": {{200, `{"data":[{"id":"model-c"}],"has_more":false,"last_id":"model-c"}`}},
		}, []string{"model/b", "model-c"}},
		{"no list", []string{OpenAI}, nil, nil},
		{"a page of a website", []string{OpenAI}, map[string][]said{"GET /v1/models": {{200, "<html>hello</html>"}}}, nil},
		{"an empty list", []string{OpenAI}, map[string][]said{"GET /v1/models": {{200, `{"data":[]}`}}}, []string{}},
		{"a list without an end", []string{Anthropic}, map[string][]said{
			"GET /v1/models?limit=1000":            {{200, `{"data":[{"id":"m"}],"has_more":true,"last_id":"m"}`}},
			"GET /v1/models?limit=1000&after_id=m": {{200, `{"data":[{"id":"m"}],"has_more":true,"last_id":"m"}`}},
		}, slices.Repeat([]string{"m"}, 50)},
	} {
		got := Listed(t.Context(), ProjectTransport(), newTriedVendor(t, c.protocols, c.answers).Provider)
		if !slices.Equal(got, c.want) || (got == nil) != (c.want == nil) {
			t.Errorf("%s: %#v, want %#v", c.name, got, c.want)
		}
	}
}
