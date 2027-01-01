// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

func errorMessage(t *testing.T, body []byte) string {
	t.Helper()
	var doc struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("error body %q: %v", body, err)
	}
	return doc.Error.Type + ": " + doc.Error.Message
}

const messages = `{"model":"claude-haiku-5-5","max_tokens":1,"messages":[]}`

func TestRefusesABareIDOfTwoProviders(t *testing.T) {
	_, ps := config.Parse([]byte(`models:
  providers: [{name: a, protocols: [anthropic], api_key: k}, {name: b, protocols: [anthropic], api_key: k}]
  catalog: {m: {provider: a}, m: {provider: b}}`), 0)
	if !strings.Contains(ps.Error(), "models.catalog.m: appears more than once") {
		t.Fatalf("problems %v, want the second provider refused", ps)
	}
}

func TestNewRefusesAnUnknownProtocol(t *testing.T) {
	m := config.Models{Providers: []config.ModelProvider{{Name: "c", Protocols: []string{"vertex"}}}, Catalog: []config.Model{{ID: "m", Provider: "c"}}}
	_, err := newHandler(context.Background(), Config{
		Models:     m,
		AgentLive:  func(context.Context, string) (bool, error) { return true, nil },
		AllowModel: func(context.Context, string, map[string]string) (bool, string, error) { return true, "", nil },
		Projects:   &fakeProjects{},
		Record:     func(context.Context, usage.ModelCall) error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), `unknown protocol "vertex"`) {
		t.Fatalf("err %v", err)
	}
}

func TestCredential(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"none", map[string]string{"Authorization": ""}, http.StatusUnauthorized},
		{"garbage", map[string]string{"Authorization": "Bearer pdk_at_nope"}, http.StatusUnauthorized},
		{"x-api-key", map[string]string{"Authorization": "", "X-Api-Key": e.token()}, http.StatusOK},
	} {
		resp, body := e.do(http.MethodPost, "/v1/messages", tc.headers, []byte(messages))
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, resp.StatusCode, body, tc.want)
		}
		if tc.want == http.StatusUnauthorized && resp.Header.Get("X-Should-Retry") != "false" {
			t.Errorf("%s: no X-Should-Retry: false", tc.name)
		}
	}
	other, err := e.keys.Issue("gateway", agentID, projectID, time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.do(http.MethodPost, "/v1/messages", map[string]string{"Authorization": "Bearer " + other}, []byte(messages)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a gateway credential got %d", resp.StatusCode)
	}
	noProject, err := e.keys.Issue(signedtoken.AudienceModels, agentID, "", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"claude-haiku-5-5", "own/claude-haiku-5-5"} {
		resp, body := e.do(http.MethodPost, "/v1/messages", map[string]string{"Authorization": "Bearer " + noProject}, []byte(`{"model":"`+model+`"}`))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("a model credential without a project, model %s: %d %s", model, resp.StatusCode, body)
		}
	}
	if n := e.anthropic.count(); n != 1 {
		t.Errorf("the vendor got %d requests, want only the x-api-key one", n)
	}
	e.mu.Lock()
	e.deleted = true
	e.mu.Unlock()
	if resp, _ := e.do(http.MethodPost, "/v1/messages", nil, []byte(messages)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a deleted agent's credential got %d", resp.StatusCode)
	}
}

func TestRoutesAndRefusals(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		message                  string
	}{
		{"unknown route", http.MethodPost, "/v1/chat/completions", `{"model":"gpt-5.5"}`, http.StatusNotFound, "serves no POST /v1/chat/completions"},
		{"no provider", http.MethodPost, "/v1/messages", `{"model":"claude-unknown"}`, http.StatusBadRequest, "no model provider offers claude-unknown"},
		{"no project provider", http.MethodPost, "/v1/messages", `{"model":"nope/claude-haiku-5-5"}`, http.StatusBadRequest, "no model provider offers nope/claude-haiku-5-5"},
		{"no model", http.MethodPost, "/v1/responses", `{"input":"hi"}`, http.StatusBadRequest, "names no model"},
	} {
		resp, body := e.do(tc.method, tc.path, nil, []byte(tc.body))
		if resp.StatusCode != tc.status || !strings.Contains(errorMessage(t, body), tc.message) {
			t.Errorf("%s: %d %s, want %d %q", tc.name, resp.StatusCode, body, tc.status, tc.message)
		}
	}
	if n := e.anthropic.count() + e.openai.count(); n != 0 {
		t.Fatalf("%d refused requests reached a vendor", n)
	}
	resp, body := e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"claude-unknown"}`))
	var doc map[string]map[string]any
	_ = json.Unmarshal(body, &doc)
	if resp.StatusCode != http.StatusBadRequest || doc["error"]["code"] == nil {
		t.Errorf("an OpenAI route answered %s, want the OpenAI error shape", body)
	}
}

func TestModelsUse(t *testing.T) {
	e := newEnv(t)
	e.projects.put(vendors.Provider{Project: projectID, Name: "acme", Protocols: []string{vendors.Anthropic}, BaseURL: e.anthropic.srv.URL,
		APIKey: "sk-ant-project", Models: []string{"claude-haiku-5-5"}, Status: statusOK})
	e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"claude-haiku-5-5","speed":"fast"}`))
	e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"acme/claude-haiku-5-5"}`))
	e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"claude-haiku-5-5","speed":"fast"}`))
	asked := e.askedDetails()
	want := []map[string]string{
		{"provider": "anthropic", "scope": "deployment", "model": "claude-haiku-5-5", "mode": "fast"},
		{"provider": "acme", "scope": "project", "model": "claude-haiku-5-5", "mode": ""},
		{"provider": "anthropic", "scope": "deployment", "model": "claude-haiku-5-5", "mode": "fast"},
	}
	if len(asked) != len(want) {
		t.Fatalf("asked %v, want %v", asked, want)
	}
	for i := range want {
		for k, v := range want[i] {
			if asked[i][k] != v {
				t.Errorf("question %d: %s = %q, want %q", i, k, asked[i][k], v)
			}
		}
	}

	e.mu.Lock()
	e.refuse = "over budget"
	e.mu.Unlock()
	resp, body := e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"claude-opus-5-5"}`))
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("X-Should-Retry") != "false" || errorMessage(t, body) != "permission_error: over budget" {
		t.Fatalf("refused: %d %s", resp.StatusCode, body)
	}
	if e.anthropic.count() != 3 {
		t.Fatalf("the refused request reached the vendor")
	}
}

func TestProjectProvider(t *testing.T) {
	e := newEnv(t)
	e.projects.put(vendors.Provider{Project: projectID, Name: "acme", Protocols: []string{vendors.OpenAI}, BaseURL: e.openai.srv.URL,
		APIKey: "sk-one", Models: []string{"gpt-5.5"}, Status: statusOK})
	resp, body := e.do(http.MethodPost, "/v1/responses", map[string]string{"Paddock-Session": "ses_1"},
		[]byte(`{"model":"acme/gpt-5.5","input":"hi"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	got := e.openai.last(t)
	if string(got.Body) != `{"model":"gpt-5.5","input":"hi"}` || got.Headers.Get("Authorization") != "Bearer sk-one" || got.Headers.Get("Paddock-Session") != "" {
		t.Fatalf("the vendor got %s with %v", got.Body, got.Headers)
	}
	calls := e.waitCalls(1)
	if len(calls) != 1 || calls[0].Provider != "acme" || calls[0].Scope != usage.ScopeProject || calls[0].Model != "gpt-5.5" || calls[0].Session != "ses_1" {
		t.Fatalf("calls %+v", calls)
	}

	e.projects.put(vendors.Provider{Project: projectID, Name: "acme", Protocols: []string{vendors.OpenAI}, BaseURL: e.openai.srv.URL,
		APIKey: "sk-two", Models: []string{"gpt-5.5"}, Status: statusOK})
	e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"acme/gpt-5.5"}`))
	if got := e.openai.last(t).Headers.Get("Authorization"); got != "Bearer sk-two" {
		t.Fatalf("after the key changed the vendor got %q", got)
	}

	e.openai.reply(http.StatusUnauthorized, "application/json", []byte(`{"error":{"message":"bad key"}}`))
	resp, body = e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"acme/gpt-5.5"}`))
	if resp.StatusCode != http.StatusUnauthorized || string(body) != `{"error":{"message":"bad key"}}` {
		t.Fatalf("%d %s, want the vendor's 401", resp.StatusCode, body)
	}
	waitFor(t, func() bool { return slices.Contains(e.projects.statusWrites(), projectID+"/acme=failing") })

	e.openai.reply(http.StatusOK, "application/json", []byte(`{}`))
	e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"acme/gpt-5.5"}`))
	waitFor(t, func() bool { return slices.Contains(e.projects.statusWrites(), projectID+"/acme=ok") })

	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		e.openai.reply(code, "application/json", []byte(`{}`))
		e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"acme/gpt-5.5"}`))
	}
	e.waitCalls(7)
	e.running.Wait()
	if w := e.projects.statusWrites(); len(w) != 2 {
		t.Fatalf("status writes after 429 and 5xx answers: %v", w)
	}

	e.openai.reply(http.StatusForbidden, "application/json", []byte(`{}`))
	e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"acme/gpt-5.5"}`))
	waitFor(t, func() bool { return len(e.projects.statusWrites()) == 3 })
	if w := e.projects.statusWrites(); w[2] != projectID+"/acme=failing" {
		t.Fatalf("status writes after a 403: %v", w)
	}
	e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"acme/gpt-5.5"}`))
	e.waitCalls(9)
	e.running.Wait()
	if w := e.projects.statusWrites(); len(w) != 3 {
		t.Fatalf("a second 403 while failing wrote again: %v", w)
	}

	e.openai.reply(http.StatusOK, "text/event-stream", []byte(`data: {"type":"response.failed","response":{"status":"failed"}}`+"\n\n"))
	e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"acme/gpt-5.5","stream":true}`))
	e.running.Wait()
	if w := e.projects.statusWrites(); len(w) != 4 || w[3] != projectID+"/acme=ok" {
		t.Fatalf("status writes after the key was accepted for an answer that failed: %v", w)
	}
}

func TestAddressOfAProvider(t *testing.T) {
	for protocol, want := range map[string]string{vendors.Anthropic: "https://api.anthropic.com", vendors.OpenAI: "https://api.openai.com"} {
		if u, err := (&vendors.Provider{Protocols: []string{protocol}}).Base(); err != nil || u.String() != want {
			t.Errorf("%s without an address: %v, %v", protocol, u, err)
		}
	}
	if u, err := (&vendors.Provider{Protocols: []string{vendors.OpenAI, vendors.Anthropic}}).Base(); err == nil {
		t.Errorf("two protocols without an address: %v", u)
	}
	e := newEnv(t)
	e.projects.put(vendors.Provider{Project: projectID, Name: "relay", Protocols: []string{vendors.OpenAI, vendors.Anthropic}, BaseURL: e.openai.srv.URL + "/proxy/", APIKey: "k", Models: []string{"m"}, Status: statusOK})
	for _, tc := range []struct{ path, key string }{
		{"/v1/messages?beta=true", "X-Api-Key"}, {"/v1/messages/count_tokens", "X-Api-Key"}, {"/v1/responses", "Authorization"},
	} {
		resp, body := e.do(http.MethodPost, tc.path, nil, []byte(`{"model":"relay/m"}`))
		if got := e.openai.last(t); resp.StatusCode != http.StatusOK || got.URI != "/proxy"+tc.path || strings.TrimPrefix(got.Headers.Get(tc.key), "Bearer ") != "k" ||
			(got.Headers.Get("Authorization") == "") == (got.Headers.Get("X-Api-Key") == "") {
			t.Errorf("%s: %d %s; the provider got %s with %v", tc.path, resp.StatusCode, body, got.URI, got.Headers)
		}
	}
}

func TestAProtocolThatTheProviderDoesNotServe(t *testing.T) {
	e := newEnv(t)
	e.projects.put(vendors.Provider{Project: projectID, Name: "relay", Protocols: []string{vendors.OpenAI}, BaseURL: e.openai.srv.URL, APIKey: "k", Models: []string{"m"}, Status: statusOK})
	for _, tc := range []struct{ path, model, want string }{
		{"/v1/messages", "gpt-5.5", "gpt-5.5 cannot be called with the anthropic protocol: its provider serves only openai"},
		{"/v1/messages/count_tokens", "relay/m", "relay/m cannot be called with the anthropic protocol: its provider serves only openai"},
		{"/v1/responses", "claude-haiku-5-5", "claude-haiku-5-5 cannot be called with the openai protocol: its provider serves only anthropic"},
	} {
		resp, body := e.do(http.MethodPost, tc.path, nil, []byte(`{"model":"`+tc.model+`"}`))
		if resp.StatusCode != http.StatusBadRequest || errorMessage(t, body) != "invalid_request_error: "+tc.want {
			t.Errorf("%s on %s: %d %s", tc.model, tc.path, resp.StatusCode, body)
		}
	}
	if n := e.anthropic.count() + e.openai.count() + len(e.waitCalls(0)) + len(e.askedDetails()); n != 0 {
		t.Errorf("%d traces of refused requests", n)
	}
}

func TestUnboundModelThroughProject(t *testing.T) {
	e := newEnv(t)
	e.projects.put(vendors.Provider{Project: projectID, Name: "own", Protocols: []string{vendors.OpenAI}, BaseURL: e.openai.srv.URL, APIKey: "k", Models: []string{"project-text"}, Status: statusOK})
	for model, want := range map[string]int{"project-text": http.StatusBadRequest, "own/project-text": http.StatusOK} {
		if r, body := e.do(http.MethodPost, "/v1/responses", nil, []byte(`{"model":"`+model+`"}`)); r.StatusCode != want {
			t.Errorf("%s: %d %s, want %d", model, r.StatusCode, body, want)
		}
	}
}

func TestPrivateAddressesAreNotReached(t *testing.T) {
	e := newEnv(t)
	for _, address := range []string{
		"10.0.0.1", "172.16.0.1:8080", "192.168.0.1", "[fd00::1]", "0.0.0.0", "[::]",
		"169.254.169.254", "[fe80::1]", "[::ffff:169.254.169.254]", "[64:ff9b::a9fe:a9fe]",
	} {
		e.projects.put(vendors.Provider{Project: projectID, Name: "relay", Protocols: []string{vendors.Anthropic}, BaseURL: "http://" + address, APIKey: "k", Models: []string{"m"}, Status: statusOK})
		resp, body := e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"relay/m"}`))
		if resp.StatusCode != http.StatusBadGateway || errorMessage(t, body) != "api_error: model provider relay could not be reached: "+vendors.ErrPrivate.Error() {
			t.Errorf("%s: %d %s", address, resp.StatusCode, body)
		}
	}
	e.h.deployment["anthropic"].BaseURL = "http://169.254.169.254"
	resp, body := e.do(http.MethodPost, "/v1/messages", nil, []byte(messages))
	if resp.StatusCode != http.StatusBadGateway || errorMessage(t, body) != "api_error: model provider anthropic could not be reached: "+vendors.ErrBlocked.Error() {
		t.Errorf("a deployment provider at the metadata address: %d %s", resp.StatusCode, body)
	}
}

func TestAConnectionThatTheVendorClosedIsReplaced(t *testing.T) {
	e := newEnv(t)
	var used sync.Map
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, again := used.LoadOrStore(r.RemoteAddr, true); again {
			panic(http.ErrAbortHandler)
		}
		if r.Header["X-Idempotency-Key"] != nil {
			t.Error("the vendor got a key that the harness did not send")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{}`)
	}))
	t.Cleanup(vendor.Close)
	e.projects.put(vendors.Provider{Project: projectID, Name: "relay", Protocols: []string{vendors.Anthropic}, BaseURL: vendor.URL, APIKey: "k", Models: []string{"m"}, Status: statusOK})
	for i := range 3 {
		if resp, body := e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"relay/m","messages":[]}`)); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: %d %s", i+1, resp.StatusCode, body)
		}
	}
}

func TestDeploymentProviderStatusIsNotWritten(t *testing.T) {
	e := newEnv(t)
	e.anthropic.reply(http.StatusUnauthorized, "application/json", []byte(`{}`))
	e.do(http.MethodPost, "/v1/messages", nil, []byte(messages))
	e.waitCalls(1)
	if w := e.projects.statusWrites(); len(w) != 0 {
		t.Fatalf("status written for a deployment provider: %v", w)
	}
}

func TestCountTokensRetryPolicy(t *testing.T) {
	e := newEnv(t)
	const count = "/v1/messages/count_tokens"
	const failure = `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`
	for _, tc := range []struct {
		name, path, request, hint, want string
	}{
		{"count", count, messages, "", "false"},
		{"override upstream retry", count, messages, "true", "false"},
		{"generation", "/v1/messages", messages, "", ""},
		{"generation with hint", "/v1/messages", messages, "true", "true"},
		{"stream", "/v1/messages", `{"model":"claude-haiku-5-5","stream":true,"messages":[]}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"Retry-After": "300"}
			if tc.hint != "" {
				headers[shouldRetryHeader] = tc.hint
			}
			e.anthropic.replyWith(http.StatusServiceUnavailable, "application/json", headers, []byte(failure))
			resp, body := e.do(http.MethodPost, tc.path, nil, []byte(tc.request))
			if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "300" || resp.Header.Get(shouldRetryHeader) != tc.want || string(body) != failure {
				t.Errorf("got %d, Retry-After %q, X-Should-Retry %q, body %s", resp.StatusCode, resp.Header.Get("Retry-After"), resp.Header.Get(shouldRetryHeader), body)
			}
		})
	}
	e.anthropic.reply(http.StatusOK, "application/json", []byte(`{"input_tokens":7}`))
	resp, body := e.do(http.MethodPost, count, nil, []byte(messages))
	if resp.StatusCode != http.StatusOK || resp.Header.Get(shouldRetryHeader) != "" || string(body) != `{"input_tokens":7}` {
		t.Errorf("successful count changed: %d, X-Should-Retry %q, body %s", resp.StatusCode, resp.Header.Get(shouldRetryHeader), body)
	}
	if calls := e.waitCalls(3); len(calls) != 3 {
		t.Errorf("recorded %d calls, want only the three generations", len(calls))
	}
}

func TestUsageAndSession(t *testing.T) {
	e := newEnv(t)
	e.anthropic.reply(http.StatusOK, "application/json",
		[]byte(`{"type":"message","usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":20,"output_tokens":5}}`))
	e.do(http.MethodPost, "/v1/messages", map[string]string{"Paddock-Session": "ses_9"}, []byte(messages))
	e.do(http.MethodPost, "/v1/messages/count_tokens", nil, []byte(messages))
	calls := e.waitCalls(1)
	time.Sleep(100 * time.Millisecond)
	calls = e.waitCalls(1)
	if len(calls) != 1 {
		t.Fatalf("calls %+v, want one: count_tokens is not recorded", calls)
	}
	c := calls[0]
	if c.Usage.Input != 10 || c.Usage.CacheRead != 100 || c.Usage.CacheWrite != 20 || c.Usage.Output != 5 {
		t.Errorf("usage %+v", c.Usage)
	}
	if c.Session != "ses_9" || c.Provider != "anthropic" || c.Scope != usage.ScopeDeployment || !c.OK || !strings.HasPrefix(c.ID, "mcall_") {
		t.Errorf("call %+v", c)
	}
	if got := e.anthropic.last(t).Headers.Get("Paddock-Session"); got != "" {
		t.Errorf("Paddock-Session reached the vendor: %q", got)
	}
}

func TestHopByHopHeadersStayOut(t *testing.T) {
	e := newEnv(t)
	e.anthropic.replyWith(http.StatusOK, "application/json", map[string]string{"Connection": "X-Hop", "X-Hop": "1", "Keep-Alive": "timeout=5"}, []byte(`{}`))
	resp, _ := e.do(http.MethodPost, "/v1/messages", map[string]string{"Connection": "X-Mine", "X-Mine": "1", "X-Other": "2"}, []byte(messages))
	for _, k := range []string{"X-Hop", "Keep-Alive"} {
		if resp.Header.Get(k) != "" {
			t.Errorf("%s reached the harness", k)
		}
	}
	if resp.Header.Get("Request-Id") != "req_upstream" {
		t.Errorf("headers %v", resp.Header)
	}
	if got := e.anthropic.last(t).Headers; got.Get("X-Mine") != "" || got.Get("X-Other") != "2" {
		t.Errorf("the vendor got %v", got)
	}
}

func TestUnservedRoutes(t *testing.T) {
	e := newEnv(t)
	for _, r := range [][2]string{
		{http.MethodGet, "/v1/models"},
		{http.MethodGet, "/v1/models/claude-haiku-5-5"},
		{http.MethodGet, "/v1/responses/resp_1"},
		{http.MethodDelete, "/v1/responses/resp_1"},
		{http.MethodPost, "/v1/responses/compact"},
		{http.MethodGet, "/v1/messages"},
	} {
		if resp, body := e.do(r[0], r[1], nil, []byte(`{"model":"gpt-5.5"}`)); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d %s, want 404", r[0], r[1], resp.StatusCode, body)
		}
	}
	if n := e.anthropic.count() + e.openai.count(); n != 0 {
		t.Fatalf("%d requests reached a vendor", n)
	}
}

func TestUnlistedModelIsRefused(t *testing.T) {
	e := newEnv(t)
	e.projects.put(vendors.Provider{Project: projectID, Name: "acme", Protocols: []string{vendors.Anthropic}, BaseURL: e.anthropic.srv.URL,
		APIKey: "k", Models: []string{"claude-haiku-5-5"}, Status: statusOK})
	for _, model := range []string{"claude-fable-5-2", "acme/claude-opus-5-5"} {
		resp, body := e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"`+model+`"}`))
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(errorMessage(t, body), "no model provider offers "+model) {
			t.Errorf("%s: %d %s, want 400 no model provider offers", model, resp.StatusCode, body)
		}
	}
	if n := e.anthropic.count(); n != 0 {
		t.Fatalf("%d requests for an unlisted model reached the vendor", n)
	}
}

func TestFileProviderNameIsRecorded(t *testing.T) {
	up := newUpstream(t)
	up.reply(http.StatusOK, "application/json", []byte(`{"type":"message","usage":{"input_tokens":1,"output_tokens":1}}`))
	seed, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := signedtoken.ParseKeys(seed)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var asked []map[string]string
	var calls []usage.ModelCall
	m := config.Models{Providers: []config.ModelProvider{{Name: "relay", Protocols: []string{vendors.Anthropic}, BaseURL: up.srv.URL}}, Catalog: []config.Model{{ID: "claude-haiku-5-5", Provider: "relay"}}}
	if err := m.Providers[0].APIKey.UnmarshalText([]byte("k")); err != nil {
		t.Fatal(err)
	}
	h, err := newHandler(context.Background(), Config{
		Models:      m,
		RuntimeKeys: keys.Verifier,
		AgentLive:   func(context.Context, string) (bool, error) { return true, nil },
		AllowModel: func(_ context.Context, _ string, d map[string]string) (bool, string, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, d)
			return true, "", nil
		},
		Projects: &fakeProjects{},
		Record: func(_ context.Context, c usage.ModelCall) error {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, c)
			return nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	now := time.Now()
	tok, err := keys.Issue(signedtoken.AudienceModels, agentID, projectID, now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(messages))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(calls) == 1
	})
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0]["provider"] != "relay" || asked[0]["scope"] != usage.ScopeDeployment {
		t.Errorf("models.use details %v, want provider relay, scope deployment", asked)
	}
	if calls[0].Provider != "relay" || calls[0].Scope != usage.ScopeDeployment {
		t.Errorf("usage %+v, want provider relay, scope deployment", calls[0])
	}
}

func TestCloseTwice(t *testing.T) {
	e := newEnv(t)
	e.h.Close()
	e.h.Close()
}

func TestRewrite(t *testing.T) {
	for _, tc := range []struct {
		in, model string
		set       bool
		want      string
	}{
		{`{"model":"a/m","thinking":{"type":"adaptive","display":"summarized"}}`, "m", true, `{"model":"m","thinking":{"type":"adaptive"}}`},
		{`{"thinking":{"display":"x","type":"adaptive"},"model":"m"}`, "m", false, `{"thinking":{"type":"adaptive"},"model":"m"}`},
		{`{"model":"m",  "x" : [1, 2]}`, "m", false, `{"model":"m",  "x" : [1, 2]}`},
		{`not json`, "m", true, `not json`},
	} {
		if got := string(rewrite([]byte(tc.in), tc.model, tc.set)); got != tc.want {
			t.Errorf("rewrite(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
