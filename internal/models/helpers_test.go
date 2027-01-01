// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/modelcatalog/catalogtest"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
)

const (
	anthropicKey = "sk-ant-deployment"
	openaiKey    = "sk-openai-deployment"
	geminiKey    = "gemini-deployment-key"
	projectID    = "prj_test"
	agentID      = "agt_test"
)

type upstreamRequest struct {
	Method  string
	URI     string
	Headers http.Header
	Body    []byte
}

type upstream struct {
	srv     *httptest.Server
	mu      sync.Mutex
	got     []upstreamRequest
	status  int
	ctype   string
	headers map[string]string
	respond []byte
	chunk   int
	hold    bool
	// letGo is whether it has ended an answer that it holds, because nobody else did.
	letGo bool
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{status: http.StatusOK, ctype: "application/json", respond: []byte(`{}`)}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.got = append(u.got, upstreamRequest{Method: r.Method, URI: r.URL.RequestURI(), Headers: r.Header.Clone(), Body: body})
		status, ctype, headers, respond, hold, chunk := u.status, u.ctype, u.headers, u.respond, u.hold, u.chunk
		u.mu.Unlock()
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Request-Id", "req_upstream")
		w.WriteHeader(status)
		if !strings.Contains(ctype, "event-stream") {
			_, _ = w.Write(respond)
			return
		}
		for rest := respond; len(rest) > 0; {
			n := bytes.Index(rest, []byte("\n\n"))
			if n < 0 {
				n = len(rest)
			} else {
				n += 2
			}
			if chunk > 0 {
				n = min(chunk, len(rest))
			}
			_, _ = w.Write(rest[:n])
			w.(http.Flusher).Flush()
			rest = rest[n:]
		}
		if hold {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Minute):
				u.mu.Lock()
				u.letGo = true
				u.mu.Unlock()
			}
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstream) reply(status int, ctype string, body []byte) {
	u.replyWith(status, ctype, nil, body)
}

func (u *upstream) replyWith(status int, ctype string, headers map[string]string, body []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status, u.ctype, u.headers, u.respond, u.hold = status, ctype, headers, body, false
}

func (u *upstream) replyAndHold(ctype string, body []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.status, u.ctype, u.headers, u.respond, u.hold = http.StatusOK, ctype, nil, body, true
}

func (u *upstream) last(t *testing.T) upstreamRequest {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.got) == 0 {
		t.Fatal("the upstream got no request")
	}
	return u.got[len(u.got)-1]
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.got)
}

type fakeProjects struct {
	mu       sync.Mutex
	rows     map[[2]string]*vendors.Provider
	statuses []string
}

func (f *fakeProjects) Provider(_ context.Context, project, name string) (*vendors.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.rows[[2]string{project, name}]
	if p == nil {
		return nil, nil
	}
	c := *p
	return &c, nil
}

func (f *fakeProjects) SetStatus(_ context.Context, project, name, status, lastError string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, project+"/"+name+"="+status)
	if p := f.rows[[2]string{project, name}]; p != nil {
		p.Status = status
	}
	return nil
}

func (f *fakeProjects) put(p vendors.Provider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rows == nil {
		f.rows = map[[2]string]*vendors.Provider{}
	}
	f.rows[[2]string{p.Project, p.Name}] = &p
}

func (f *fakeProjects) statusWrites() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.statuses...)
}

type env struct {
	t         *testing.T
	h         *Handler
	srv       *httptest.Server
	keys      signedtoken.Keys
	anthropic *upstream
	openai    *upstream
	gemini    *upstream
	projects  *fakeProjects
	running   sync.WaitGroup
	mu        sync.Mutex
	calls     []usage.ModelCall
	asked     []map[string]string
	refuse    string
	allowErr  error
	deleted   bool
}

func endpointModels(t *testing.T) config.Models {
	models := catalogtest.Models(t,
		modelcatalog.Provider{Name: "anthropic", Kind: "anthropic", Models: []string{"claude-haiku-5-5", "claude-opus-5-5", "claude-sonnet-5-5", "claude-sonnet-4-6", "claude-opus-4-5", "other-text"}},
		modelcatalog.Provider{Name: "openai", Kind: "openai", Models: []string{"gpt-5.5", "gpt-6.3-astra"}},
		modelcatalog.Provider{Name: "gemini", Kind: "gemini", Models: geminiModels},
	)
	models.Catalog = append(models.Catalog, config.Model{ID: "project-text", Efforts: []string{"low", "medium", "high", "xhigh"}})
	for i := range models.Catalog {
		if models.Catalog[i].ID == "custom-text" {
			models.Catalog[i].Efforts = []string{"low", "medium", "high", "xhigh"}
		}
	}
	return models
}

func newEnv(t *testing.T) *env {
	t.Helper()
	seed, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := signedtoken.ParseKeys(seed)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, keys: keys, anthropic: newUpstream(t), openai: newUpstream(t), gemini: newUpstream(t), projects: &fakeProjects{}}
	models := endpointModels(t)
	for i, key := range []string{anthropicKey, openaiKey, geminiKey} {
		p := &models.Providers[i]
		p.BaseURL = e.vendor(vendors.Kind(p.Kind)).srv.URL
		if err := p.APIKey.UnmarshalText([]byte(key)); err != nil {
			t.Fatal(err)
		}
	}
	h, err := Start(context.Background(), Config{
		Models:      models,
		RuntimeKeys: keys.Verifier,
		AgentLive: func(context.Context, string) (bool, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			return !e.deleted, nil
		},
		AllowModel: func(_ context.Context, _ string, details map[string]string) (bool, string, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.asked = append(e.asked, details)
			return e.refuse == "", e.refuse, e.allowErr
		},
		Projects: e.projects,
		Record: func(_ context.Context, c usage.ModelCall) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.calls = append(e.calls, c)
			return nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.h = h
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.running.Add(1)
		defer e.running.Done()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		e.srv.Close()
		h.Close()
	})
	return e
}

func (e *env) token() string {
	e.t.Helper()
	now := time.Now()
	tok, err := e.keys.Issue(signedtoken.AudienceModels, agentID, projectID, now, now.Add(time.Hour))
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *env) do(method, path string, headers map[string]string, body []byte) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, bytesReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if _, ok := headers["Authorization"]; !ok {
		req.Header.Set("Authorization", "Bearer "+e.token())
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp, out
}

func (e *env) waitCalls(n int) []usage.ModelCall {
	e.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		e.mu.Lock()
		got := append([]usage.ModelCall(nil), e.calls...)
		e.mu.Unlock()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *env) askedDetails() []map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]map[string]string(nil), e.asked...)
}
