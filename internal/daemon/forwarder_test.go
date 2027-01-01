// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type modelUpstream struct {
	srv     *httptest.Server
	release chan struct{}
	mu      sync.Mutex
	auths   []string
	apiKeys []string
	urls    []string
	bodies  []string
}

func newModelUpstream(t *testing.T) *modelUpstream {
	u := &modelUpstream{release: make(chan struct{})}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.auths = append(u.auths, r.Header.Get("Authorization"))
		u.apiKeys = append(u.apiKeys, r.Header.Get("X-Api-Key"))
		u.urls = append(u.urls, r.URL.RequestURI())
		u.bodies = append(u.bodies, string(body))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-u.release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: two\n\n")
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *modelUpstream) seen() (auths, urls, bodies []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.auths...), append([]string(nil), u.urls...), append([]string(nil), u.bodies...)
}

func (u *modelUpstream) seenAPIKeys() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.apiKeys...)
}

func modelEnv(t *testing.T, injected bool, base string) (*env, string) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	file := filepath.Join(t.TempDir(), "models")
	e.modelCredential = func() string {
		if injected {
			return EgressPlaceholder
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return EgressPlaceholder
		}
		return strings.TrimSpace(string(b))
	}
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{
		"claude-code": {BaseUrl: base}, "codex": {BaseUrl: base}, "pi": {BaseUrl: base}, "native": {BaseUrl: base},
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	return e, file
}

func writeCredential(t *testing.T, file, value string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func modelRequest(t *testing.T, url, token string) *http.Response {
	t.Helper()
	return modelRequestWith(t, url, token, nil)
}

func modelRequestWith(t *testing.T, url, token string, header http.Header) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"claude-opus-5-5","stream":true}`))
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestModelForwarderCarriesTheCurrentCredentialAndStreams(t *testing.T) {
	up := newModelUpstream(t)
	e, file := modelEnv(t, false, up.srv.URL+"/anthropic")
	writeCredential(t, file, "cred-1")
	a, _ := e.running("ses_1")
	m := a.Launch.Model
	if m == nil || m.BaseURL != e.d.tools.base+"/models/ses_1" || m.Token != ToolToken([]byte("tool-key"), "ses_1") {
		t.Fatalf("model endpoint %+v, want the forwarder with the session's token", m)
	}

	resp := modelRequestWith(t, m.BaseURL+"/v1/messages?beta=true", m.Token, http.Header{"X-Api-Key": {m.Token}})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, content type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	r := bufio.NewReader(resp.Body)
	first := make(chan string, 1)
	go func() {
		line, _ := r.ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if line != "data: one\n" {
			t.Fatalf("first line %q", line)
		}
	case <-time.After(time.Minute):
		t.Fatal("the first event did not arrive before the response ended")
	}
	close(up.release)
	rest, _ := io.ReadAll(r)
	if string(rest) != "\ndata: two\n\n" {
		t.Fatalf("the rest of the stream %q", rest)
	}

	writeCredential(t, file, "cred-2")
	resp2 := modelRequest(t, m.BaseURL+"/v1/messages", m.Token)
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()

	auths, urls, bodies := up.seen()
	if len(auths) != 2 || auths[0] != "Bearer cred-1" || auths[1] != "Bearer cred-2" {
		t.Fatalf("the model endpoint saw %q, want the credential of each request's time", auths)
	}
	if urls[0] != "/anthropic/v1/messages?beta=true" || urls[1] != "/anthropic/v1/messages" {
		t.Fatalf("the model endpoint saw %q", urls)
	}
	if bodies[0] != `{"model":"claude-opus-5-5","stream":true}` {
		t.Fatalf("the model endpoint got %q", bodies[0])
	}
	if keys := up.seenAPIKeys(); keys[0] != "" {
		t.Fatalf("the model endpoint got the harness's X-Api-Key %q", keys[0])
	}
}

func TestModelForwarderStreamsWhileTheRequestBodyIsOpen(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		rc.EnableFullDuplex()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		rc.Flush()
		body, _ := io.ReadAll(r.Body)
		io.WriteString(w, "data: "+string(body)+"\n\n")
	}))
	t.Cleanup(up.Close)
	e, file := modelEnv(t, false, up.URL)
	writeCredential(t, file, "cred-1")
	a, _ := e.running("ses_1")
	m := a.Launch.Model

	pr, pw := io.Pipe()
	defer pw.Close()
	req, _ := http.NewRequest(http.MethodPost, m.BaseURL+"/v1/messages", pr)
	req.Header.Set("Authorization", "Bearer "+m.Token)
	got := make(chan *http.Response, 1)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			got <- resp
		}
	}()
	io.WriteString(pw, `{"model":`)
	var resp *http.Response
	select {
	case resp = <-got:
	case <-time.After(time.Minute):
		t.Fatal("the response did not start while the request body was open")
	}
	defer resp.Body.Close()
	r := bufio.NewReader(resp.Body)
	if line, _ := r.ReadString('\n'); line != "data: one\n" {
		t.Fatalf("first line %q", line)
	}
	io.WriteString(pw, `"claude-opus-5-5"}`)
	pw.Close()
	rest, err := io.ReadAll(r)
	if err != nil || string(rest) != "\ndata: {\"model\":\"claude-opus-5-5\"}\n\n" {
		t.Fatalf("the rest of the stream %q, %v", rest, err)
	}
}

func TestModelForwarderKeepsTheBaseURLsTrailingSlash(t *testing.T) {
	up := newModelUpstream(t)
	close(up.release)
	e, file := modelEnv(t, false, up.srv.URL+"/openai/")
	writeCredential(t, file, "cred-1")
	a, _ := e.running("ses_1")
	m := a.Launch.Model
	if m == nil || m.BaseURL != e.d.tools.base+"/models/ses_1/" {
		t.Fatalf("model endpoint %+v, want the forwarder's route with the trailing slash", m)
	}
	resp := modelRequest(t, m.BaseURL+"responses", m.Token)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, urls, _ := up.seen(); len(urls) != 1 || urls[0] != "/openai/responses" {
		t.Fatalf("the model endpoint saw %q", urls)
	}
}

func TestModelForwarderRefusesOtherTokens(t *testing.T) {
	up := newModelUpstream(t)
	close(up.release)
	e, file := modelEnv(t, false, up.srv.URL)
	writeCredential(t, file, "cred-1")
	e.running("ses_1")
	e.gw.OpenSession("ses_2", "")
	e.gw.Wait(func() bool { return e.hasSession("ses_2") })
	key := []byte("tool-key")
	base := e.d.tools.base + "/models/"
	for _, tc := range []struct{ url, token string }{
		{base + "ses_1/v1/messages", ""},
		{base + "ses_1/v1/messages", "wrong"},
		{base + "ses_1/v1/messages", ToolToken(key, "ses_2")},
		{base + "ses_2/v1/messages", ToolToken(key, "ses_1")},
		{base + "/v1/messages", ToolToken(key, "ses_1")},
	} {
		resp := modelRequest(t, tc.url, tc.token)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s with token %q answered %d", tc.url, tc.token, resp.StatusCode)
		}
	}
	if auths, _, _ := up.seen(); len(auths) != 0 {
		t.Fatalf("a refused request reached the model endpoint: %q", auths)
	}
	resp := modelRequest(t, base+"ses_2/v1/messages", ToolToken(key, "ses_2"))
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ses_2 with its own token answered %d", resp.StatusCode)
	}
}

func TestModelForwarderAnswersOnlyForSessionsOfTheDaemon(t *testing.T) {
	up := newModelUpstream(t)
	close(up.release)
	e, _ := modelEnv(t, false, up.srv.URL)
	resp := modelRequest(t, e.d.tools.base+"/models/ses_9/v1/messages", ToolToken([]byte("tool-key"), "ses_9"))
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a session the daemon does not run answered %d", resp.StatusCode)
	}
}

func TestModelForwarderWithInjectedCredential(t *testing.T) {
	for _, tc := range []struct{ harness, path string }{
		{"claude-code", "/v1/messages"}, {"codex", "/v1/responses"}, {"pi", "/v1/responses"}, {"pi", "/v1/messages"}, {"native", "/v1/responses"},
	} {
		t.Run(tc.harness+tc.path, func(t *testing.T) {
			var requests atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/models"+tc.path || r.Header.Get("Paddock-Session") != "ses_1" {
					t.Error("wrong model route or session")
				}
				if r.Header.Get("Authorization") != "Bearer placeholder" || r.Header.Get("X-Api-Key") != "" {
					t.Error("the model endpoint must receive only the placeholder")
				}
				w.Header().Set("X-Should-Retry", "false")
				http.Error(w, "not injected", http.StatusUnauthorized)
			}))
			t.Cleanup(up.Close)
			e, _ := modelEnv(t, true, up.URL+"/models")
			e.gw.OpenHarnessSession("ses_1", tc.harness, "")
			e.gw.UserText("ses_1", "hi")
			m := e.op.Next(t).Launch.Model
			if m == nil || m.BaseURL != e.d.tools.base+"/models/ses_1" || m.Token != ToolToken(e.d.tools.key, "ses_1") || m.Session != "ses_1" {
				t.Fatal("the harness did not receive its own local model route and token")
			}
			resp := modelRequestWith(t, m.BaseURL+tc.path, m.Token, http.Header{"Paddock-Session": {m.Session}, "X-Api-Key": {m.Token}})
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("X-Should-Retry") != "false" || string(body) != "not injected\n" || requests.Load() != 1 {
				t.Fatalf("refusal: status %d, requests %d, read error %v", resp.StatusCode, requests.Load(), err)
			}
		})
	}
}

func TestModelForwarderRequiresALocalListener(t *testing.T) {
	if err := New(Config{}).Run(t.Context()); err == nil || !strings.Contains(err.Error(), "tool server") {
		t.Fatalf("Run without a model forwarder: %v", err)
	}
}

func TestModelForwarderRequiresTrustedTLS(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a model request reached an untrusted endpoint")
	}))
	t.Cleanup(up.Close)
	e, _ := modelEnv(t, true, up.URL)
	a, _ := e.running("ses_1")
	m := a.Launch.Model
	resp := modelRequest(t, m.BaseURL+"/v1/messages", m.Token)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("untrusted model endpoint: got %s", resp.Status)
	}
}

func TestModelForwarderDoesNotRedirectTheHarness(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a redirected model request reached another origin")
	}))
	t.Cleanup(other.Close)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(up.Close)
	e, _ := modelEnv(t, true, up.URL)
	a, _ := e.running("ses_1")
	m := a.Launch.Model
	resp := modelRequest(t, m.BaseURL+"/v1/messages", m.Token)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Location") != "" {
		t.Fatalf("redirect: got %s", resp.Status)
	}
}
