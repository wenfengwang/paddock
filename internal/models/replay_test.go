// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/tidwall/sjson"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

type recorded struct {
	Name        string            `json:"name"`
	Method      string            `json:"method"`
	Path        string            `json:"path"`
	Headers     map[string]string `json:"headers"`
	Body        string            `json:"body"`
	WantBody    string            `json:"want_body"`
	Status      int               `json:"status"`
	ContentType string            `json:"content_type"`
	Response    string            `json:"response"`
}

func loadReplay(t *testing.T) []recorded {
	t.Helper()
	f, err := os.Open("testdata/replay.jsonl.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var out []recorded
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var r recorded
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

var notForwarded = map[string]bool{"accept-encoding": true, "paddock-session": true}

func TestReplayRecordedHarnessRequests(t *testing.T) {
	all := loadReplay(t)
	seen := map[string]bool{}
	for _, r := range all {
		seen[strings.TrimRight(r.Name, "-0123456789")] = true
	}
	for _, kind := range []string{"claude-code", "claude-code-count-tokens", "pi-anthropic", "raw-anthropic-stream", "raw-anthropic-json",
		"codex", "codex-compaction", "pi-openai", "raw-openai-json"} {
		if !seen[kind] {
			t.Fatalf("the recordings have no %s request", kind)
		}
	}
	e := newEnv(t)
	e.projects.put(vendors.Provider{Project: projectID, Name: "acme", Protocols: []string{vendors.Anthropic}, BaseURL: e.anthropic.srv.URL,
		APIKey: "sk-ant-project", Models: []string{"claude-haiku-5-5"}, Status: statusOK})
	e.projects.put(vendors.Provider{Project: projectID, Name: "oai", Protocols: []string{vendors.OpenAI}, BaseURL: e.openai.srv.URL,
		APIKey: "sk-openai-project", Models: []string{"gpt-5.5"}, Status: statusOK})
	for _, r := range all {
		for _, scope := range []string{usage.ScopeDeployment, usage.ScopeProject} {
			t.Run(r.Name+"/"+scope, func(t *testing.T) {
				up, key := e.anthropic, anthropicKey
				project := "acme"
				if strings.HasPrefix(r.Path, "/v1/responses") {
					up, key, project = e.openai, openaiKey, "oai"
				}
				body := []byte(r.Body)
				if scope == usage.ScopeProject {
					model := project + "/" + jsonString(t, body, "model")
					var err error
					if body, err = sjson.SetBytes(body, "model", model); err != nil {
						t.Fatal(err)
					}
					key = map[string]string{"acme": "sk-ant-project", "oai": "sk-openai-project"}[project]
				}
				up.reply(r.Status, r.ContentType, []byte(r.Response))
				resp, got := e.do(r.Method, r.Path, r.Headers, body)
				if resp.StatusCode != r.Status {
					t.Fatalf("status %d, want %d: %s", resp.StatusCode, r.Status, got)
				}
				if !bytes.Equal(got, []byte(r.Response)) {
					t.Errorf("the harness got %d bytes that differ from the vendor's %d", len(got), len(r.Response))
				}
				if ct := resp.Header.Get("Content-Type"); ct != r.ContentType {
					t.Errorf("content-type %q, want %q", ct, r.ContentType)
				}
				sent := up.last(t)
				if !bytes.Equal(sent.Body, []byte(r.WantBody)) {
					t.Errorf("the vendor got a body that differs from the recording after the rewrite (%d bytes, want %d)", len(sent.Body), len(r.WantBody))
				}
				if sent.URI != r.Path {
					t.Errorf("the vendor got %s, want %s", sent.URI, r.Path)
				}
				for k, v := range r.Headers {
					if k == "connection" {
						continue
					}
					if notForwarded[k] {
						if sent.Headers.Get(k) != "" {
							t.Errorf("header %s reached the vendor", k)
						}
						continue
					}
					if got := sent.Headers.Get(k); got != v {
						t.Errorf("header %s: the vendor got %q, want %q", k, got, v)
					}
				}
				if strings.HasPrefix(r.Path, "/v1/responses") {
					if got := sent.Headers.Get("Authorization"); got != "Bearer "+key {
						t.Errorf("authorization %q, want the provider's key", got)
					}
				} else if got := sent.Headers.Get("X-Api-Key"); got != key || sent.Headers.Get("Authorization") != "" {
					t.Errorf("x-api-key %q, authorization %q: want only the provider's key", got, sent.Headers.Get("Authorization"))
				}
			})
		}
	}
	want := 2 * (len(all) - 1)
	calls := e.waitCalls(want)
	if len(calls) != want {
		t.Fatalf("%d usage records, want %d (every request but count_tokens, in both scopes)", len(calls), want)
	}
	for _, c := range calls {
		if c.Usage.Output == 0 || c.Usage.Input+c.Usage.CacheRead+c.Usage.CacheWrite == 0 || !c.OK {
			t.Errorf("call %s %s/%s: usage %+v ok %v, want the vendor's counts", c.Scope, c.Provider, c.Model, c.Usage, c.OK)
		}
		if c.Session == "" {
			continue
		}
		if c.Project != projectID || c.Agent != agentID {
			t.Errorf("call recorded for %s/%s", c.Project, c.Agent)
		}
	}
}

func jsonString(t *testing.T, body []byte, field string) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	s, _ := doc[field].(string)
	return s
}

func TestReplayErrorStatusPassesThrough(t *testing.T) {
	e := newEnv(t)
	vendor := []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	e.anthropic.reply(529, "application/json", vendor)
	resp, got := e.do(http.MethodPost, "/v1/messages", nil, []byte(`{"model":"claude-haiku-5-5","max_tokens":1,"messages":[]}`))
	if resp.StatusCode != 529 || !bytes.Equal(got, vendor) {
		t.Fatalf("%d %s, want the vendor's 529 as it is", resp.StatusCode, got)
	}
	calls := e.waitCalls(1)
	if len(calls) != 1 || calls[0].OK {
		t.Fatalf("calls %+v, want one call that is not ok", calls)
	}
}

func TestANativeRequestIsNotChanged(t *testing.T) {
	e := newEnv(t)
	body := []byte(`{"model":"gpt-6.3-astra","input":[{"role":"system","content":[{"type":"input_text","text":"preserve native","prompt_cache_breakpoint":{"mode":"explicit"}}]}],"reasoning":{"effort":"none","type":"between_tools","max_tokens":2048}}`)
	e.do(http.MethodPost, "/v1/responses", nil, body)
	if string(e.openai.last(t).Body) != string(body) {
		t.Fatal("native request changed")
	}
}
