// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	apiservice "github.com/wenfengwang/paddock/internal/apisvc/service"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/models/vendors/vendortest"
	srvconfig "github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const goodKey = "sk-good-0123456789"

// A fakeProvider serves both protocols, models m1 to m3, and, unless it is
// unlisted, a list of two of them.
type fakeProvider struct {
	srv      *httptest.Server
	mu       sync.Mutex
	key      string
	unlisted bool
	asked    int
}

func newFakeProvider(t *testing.T) *fakeProvider {
	f := &fakeProvider{key: goodKey}
	conversation := vendortest.Vendor()
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		good := r.Header.Get("X-Api-Key") == f.key || r.Header.Get("Authorization") == "Bearer "+f.key
		unlisted := f.unlisted
		if r.Method == http.MethodPost {
			f.asked++
		}
		f.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		switch {
		case !good:
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"message":"invalid key"}}`))
		case r.Method == http.MethodPost && regexp.MustCompile(`"model":"m[1-3]"`).Match(body):
			conversation.ServeHTTP(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models" && !unlisted:
			w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2"}],"has_more":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeProvider) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked
}

func (f *fakeProvider) unlist(unlisted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unlisted = unlisted
}

func (f *fakeProvider) accept(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.key = key
}

func TestModelProviders(t *testing.T) {
	e := newEnv(t)
	base := e.provider.srv.URL
	create := func(body map[string]any, headers map[string]string) result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers", body: body, headers: headers})
	}
	body := map[string]any{"name": "byok", "protocols": []string{"anthropic"}, "baseUrl": base + "/", "apiKey": goodKey, "models": []string{"m1", "m2"}}
	r := create(body, map[string]string{"Idempotency-Key": "k1"})
	e.want(r, 200, "")
	p := r.json(t)
	created := corejson.FormatTime(e.clock.Now())
	if p["baseUrl"] != base || p["keyPreview"] != "sk-g…6789" || p["status"] != "ok" || p["lastError"] != nil || p["statusChangedAt"] != created ||
		!reflect.DeepEqual(p["models"], []any{map[string]any{"id": "m1"}, map[string]any{"id": "m2"}}) {
		t.Fatalf("created %v", p)
	}
	if again := create(body, map[string]string{"Idempotency-Key": "k1"}); again.status != 200 || again.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("the retry: %d %s", again.status, again.body)
	}
	e.want(create(body, nil), 409, "conflict")
	for name, b := range map[string]map[string]any{
		"a rejected key":                {"name": "bad", "protocols": []string{"anthropic"}, "baseUrl": base, "apiKey": "sk-wrong-000000", "models": []string{"m1"}},
		"an http base URL":              {"name": "bad", "protocols": []string{"openai"}, "baseUrl": "http://example.com", "apiKey": goodKey},
		"a base URL ending in /v1":      {"name": "bad", "protocols": []string{"openai"}, "baseUrl": base + "/v1", "apiKey": goodKey},
		"no base URL for two protocols": {"name": "bad", "protocols": []string{"openai", "anthropic"}, "apiKey": goodKey, "models": []string{"m1"}},
		"no protocol":                   {"name": "bad", "protocols": []string{}, "baseUrl": base, "apiKey": goodKey, "models": []string{"m1"}},
		"protocols left out":            {"name": "bad", "baseUrl": base, "apiKey": goodKey, "models": []string{"m1"}},
		"a protocol twice":              {"name": "bad", "protocols": []string{"openai", "openai"}, "baseUrl": base, "apiKey": goodKey, "models": []string{"m1"}},
		"a kind":                        {"name": "bad", "protocols": []string{"openai"}, "kind": "openai", "baseUrl": base, "apiKey": goodKey, "models": []string{"m1"}},
		"an empty base URL":             {"name": "bad", "protocols": []string{"anthropic"}, "baseUrl": "", "apiKey": goodKey},
		"an unknown protocol":           {"name": "bad", "protocols": []string{"vertex"}, "apiKey": goodKey},
		"a bad name":                    {"name": "Bad Name", "protocols": []string{"anthropic"}, "baseUrl": base, "apiKey": goodKey},
	} {
		r := create(b, nil)
		if r.status != 400 || r.code(t) != "invalid_request" {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
		if strings.Contains(name, "base URL") && r.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"] != "baseUrl" {
			t.Errorf("%s: %s, want details.field baseUrl", name, r.body)
		}
		if strings.Contains(name, "protocol") && !strings.Contains(name, "base URL") && r.json(t)["error"].(map[string]any)["details"].(map[string]any)["field"] != "protocols" {
			t.Errorf("%s: %s, want details.field protocols", name, r.body)
		}
	}

	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/byok"}), 200, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/nope"}), 404, "not_found")
	page := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers"}).json(t)
	if len(page["data"].([]any)) != 1 || page["nextCursor"] != nil {
		t.Fatalf("list %v", page)
	}
	models := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models"}).json(t)
	if !strings.Contains(string(mustJSON(t, models)), `"byok/m1"`) {
		t.Fatalf("the catalog has no project model: %v", models)
	}

	e.exec(`INSERT INTO api_template_versions (project_id, name, version, harness, model, digest, secrets, created_at, bundle)
VALUES ($1, 'coder', 1, 'claude-code', 'byok/m2', $2, '[]', now(), '\x00')`, e.project, "sha256:"+strings.Repeat("a", 64))
	update := func(b map[string]any) result {
		return e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/byok", body: b})
	}
	e.want(update(map[string]any{"models": []string{"m1"}}), 409, "conflict")
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/byok"}), 409, "conflict")
	e.clock.advance(time.Minute)
	asked := e.provider.requests()
	r = update(map[string]any{"models": []string{"m2", "m3"}})
	e.want(r, 200, "")
	if n := e.provider.requests() - asked; n != 0 {
		t.Fatalf("a change of the models alone asked the provider %d times", n)
	}
	if m := r.json(t)["models"].([]any); len(m) != 2 || m[1].(map[string]any)["id"] != "m3" {
		t.Fatalf("updated models %v", m)
	}
	get := func() map[string]any {
		t.Helper()
		return e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/byok"}).json(t)
	}
	if p := get(); p["statusChangedAt"] != created {
		t.Fatalf("after a models update %v, want statusChangedAt %s", p, created)
	}

	test := func(path string, b any) map[string]any {
		t.Helper()
		r := e.do(call{method: "POST", pattern: path, path: strings.NewReplacer("{projectId}", e.project, "{name}", "byok").Replace(path), body: b})
		e.want(r, 200, "")
		return r.json(t)
	}
	if out := test("/v1/projects/{projectId}/model-providers/{name}/test", nil); !reflect.DeepEqual(out, map[string]any{"ok": true, "models": []any{"m1", "m2"},
		"protocols": []any{map[string]any{"protocol": "anthropic", "ok": true, "error": nil}}}) {
		t.Fatalf("test %v", out)
	}
	if p := get(); p["status"] != "ok" || p["statusChangedAt"] != created {
		t.Fatalf("after a passing test %v, want statusChangedAt %s", p, created)
	}
	e.provider.accept("sk-rotated-0000000")
	e.clock.advance(time.Minute)
	revoked := corejson.FormatTime(e.clock.Now())
	if out := test("/v1/projects/{projectId}/model-providers/{name}/test", map[string]any{}); !reflect.DeepEqual(out, map[string]any{"ok": false, "models": nil,
		"protocols": []any{map[string]any{"protocol": "anthropic", "ok": false, "error": "tool call: the provider answered 401: invalid key"}}}) {
		t.Fatalf("test with a revoked key %v", out)
	}
	if p := get(); p["status"] != "failing" || p["lastError"] != "anthropic, tool call: the provider answered 401: invalid key" || p["statusChangedAt"] != revoked {
		t.Fatalf("after a failed test %v, want statusChangedAt %s", p, revoked)
	}
	e.clock.advance(time.Minute)
	test("/v1/projects/{projectId}/model-providers/{name}/test", nil)
	if p := get(); p["status"] != "failing" || p["statusChangedAt"] != revoked {
		t.Fatalf("after a second failed test %v, want statusChangedAt %s", p, revoked)
	}
	e.clock.advance(time.Minute)
	r = update(map[string]any{"apiKey": "sk-rotated-0000000"})
	e.want(r, 200, "")
	if p := r.json(t); p["status"] != "ok" || p["lastError"] != nil || p["keyPreview"] != "sk-r…0000" || p["statusChangedAt"] != corejson.FormatTime(e.clock.Now()) {
		t.Fatalf("after the new key %v", p)
	}

	e.provider.unlist(true)
	if out := test("/v1/projects/{projectId}/model-providers/{name}/test", map[string]any{"testModel": "nope"}); out["ok"] != false || out["models"] != nil {
		t.Fatalf("test with an unknown model %v", out)
	}
	if p := get(); p["status"] != "failing" {
		t.Fatalf("after a test with an unknown model %v", p)
	}
	e.clock.advance(time.Minute)
	if out := test("/v1/projects/{projectId}/model-providers/{name}/test", nil); out["ok"] != true || out["models"] != nil {
		t.Fatalf("test of a provider without a list %v", out)
	}
	if p := get(); p["status"] != "ok" || p["lastError"] != nil || p["statusChangedAt"] != corejson.FormatTime(e.clock.Now()) {
		t.Fatalf("after a passing test of a failing provider %v", p)
	}

	agent := e.createAgent(nil)["id"].(string)
	tok := e.token(agent, map[string]any{"ttlSeconds": 600, "author": author, "grants": []string{"sessions:send"}})
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers", cred: tok}), 403, "forbidden")
	otherProject := e.newProject()
	other := e.newCredential(otherProject)
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers", cred: other}), 403, "forbidden")
	if data := e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + otherProject + "/model-providers", cred: other}).json(t)["data"].([]any); len(data) != 0 {
		t.Fatalf("another project sees the project's providers: %v", data)
	}

	e.exec(`DELETE FROM api_template_versions WHERE project_id = $1`, e.project)
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/byok"}), 204, "")
	e.want(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: "/v1/projects/" + e.project + "/model-providers/byok"}), 404, "not_found")
}

func (e *env) modelProvider(name, protocols string, models ...string) {
	e.t.Helper()
	p := &publicv1.ModelProvider{Name: name, Protocols: strings.Split(protocols, ","), KeyPreview: "k", Status: "ok"}
	for _, m := range models {
		p.Models = append(p.Models, &publicv1.ProviderModel{Id: m})
	}
	if err := modelproviders.Providers.Add(e.ctx, e.db, e.project, name, p, []byte{0}); err != nil {
		e.t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReceiptSweep(t *testing.T) {
	e := newEnv(t)
	e.exec(`INSERT INTO api_receipts (scope, idem_key, fingerprint, seed, status, body, created_at) VALUES
($1, 'old', 'f', 's', 200, '\x7b7d', $2), ($1, 'new', 'f', 's', 200, '\x7b7d', $3)`, e.project, e.clock.Now().Add(-25*time.Hour), e.clock.Now())
	if err := e.svc.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.svc.Stop(e.ctx) })
	waitFor(t, "the sweep", func() bool {
		var keys []string
		rows, err := e.db.Query(e.ctx, `SELECT idem_key FROM api_receipts`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			rows.Scan(&k)
			keys = append(keys, k)
		}
		return len(keys) == 1 && keys[0] == "new"
	})
}

func TestModelInUse(t *testing.T) {
	e := newEnv(t)
	providers := "/v1/projects/" + e.project + "/model-providers"
	create := func(name string) {
		t.Helper()
		e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: providers,
			body: map[string]any{"name": name, "protocols": []string{"anthropic"}, "baseUrl": e.provider.srv.URL, "apiKey": goodKey, "models": []string{"m1", "m2"}}}), 200, "")
	}
	del := func(name string) result {
		return e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: providers + "/" + name})
	}
	inUse := func(r result, field, want string) {
		t.Helper()
		e.want(r, 409, "conflict")
		er := r.json(t)["error"].(map[string]any)
		if er["reason"] != "model_in_use" || er["details"].(map[string]any)[field] != want || er["retryable"] != false {
			t.Fatalf("want %s %s: %s", field, want, r.body)
		}
	}

	create("bytpl")
	e.want(e.createVersion("reviewer", bundle(t, reviewer("bytpl/m1"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	inUse(del("bytpl"), "template", "reviewer@1")
	inUse(e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: providers + "/bytpl", body: map[string]any{"models": []string{"m2"}}}), "template", "reviewer@1")
	made := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}/versions/{version}", path: "/v1/projects/" + e.project + "/templates/reviewer/versions/1"}), 204, "")
	inUse(del("bytpl"), "agentId", made)
	e.want(e.commit(made, "Use Sonnet", map[string]any{"paddock.yaml": reviewer("claude-sonnet-5-5")}), 200, "")
	e.want(del("bytpl"), 204, "")

	create("byagent")
	agent := e.createAgent(nil)["id"].(string)
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + agent + "/config", body: map[string]any{"model": "byagent/m1"}}), 200, "")
	inUse(del("byagent"), "agentId", agent)
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agent}), 204, "")
	e.want(del("byagent"), 204, "")

	create("bysession")
	other := e.createAgent(nil)["id"].(string)
	session := e.session(other)
	e.want(e.do(call{method: "PATCH", pattern: "/v1/sessions/{sessionId}/config", path: "/v1/sessions/" + session + "/config", body: map[string]any{"model": "bysession/m1"}}), 200, "")
	e.want(del("bysession"), 204, "")
}

func TestProviderUnreachable(t *testing.T) {
	e := newEnv(t)
	r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers",
		body: map[string]any{"name": "gone", "protocols": []string{"anthropic"}, "apiKey": goodKey, "models": []string{"claude-sonnet-5-5"}}})
	e.want(r, 503, "unavailable")
	if er := r.json(t)["error"].(map[string]any); er["reason"] != "provider_unreachable" || er["retryable"] != true {
		t.Fatalf("an unreachable provider: %s", r.body)
	}
}

func TestProviderCheckSaysWhatToChange(t *testing.T) {
	e := newEnv(t)
	const pattern = "/v1/projects/{projectId}/model-providers"
	path := "/v1/projects/" + e.project + "/model-providers"
	refused := func(r result, field, said string) {
		t.Helper()
		e.want(r, 400, "invalid_request")
		er := r.json(t)["error"].(map[string]any)
		if er["details"].(map[string]any)["field"] != field || er["message"] != said {
			t.Errorf("%s, want %s: %s", r.body, field, said)
		}
	}
	create := func(baseURL, key string, more map[string]any) result {
		body := map[string]any{"name": "own", "protocols": []string{"anthropic"}, "baseUrl": baseURL, "apiKey": key, "models": []string{"m1"}}
		maps.Copy(body, more)
		return e.do(call{method: "POST", pattern: pattern, path: path, body: body})
	}
	own := e.provider.srv.URL
	refused(create(own, "sk-wrong-000000", nil), "apiKey", "the provider rejected the key: anthropic, tool call: the provider answered 401: invalid key")
	e.want(create(own, goodKey, nil), 200, "")
	const nameOne = "the provider is tried with a short conversation; name its model in testModel or models"
	refused(create(own, goodKey, map[string]any{"name": "bare", "models": []string{}}), "testModel", nameOne)
	e.want(create(own, goodKey, map[string]any{"name": "bare", "models": []string{}, "testModel": "m3"}), 200, "")
	refused(e.do(call{method: "POST", pattern: pattern + "/{name}/test", path: path + "/bare/test"}), "testModel", nameOne)
	refused(create(own, goodKey, map[string]any{"name": "other", "protocols": []string{"openai", "anthropic"}, "testModel": "nope"}), "protocols",
		"the provider does not work: openai, tool call: the provider answered 404; anthropic, tool call: the provider answered 404")
	e.provider.srv.Close()
	refused(create(own, goodKey, map[string]any{"name": "gone"}), "baseUrl", "the provider does not work: anthropic, tool call: connection refused")
}

func TestProtocolsOfAProvider(t *testing.T) {
	e := newEnv(t)
	path := "/v1/projects/" + e.project + "/model-providers"
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: path,
		body: map[string]any{"name": "relay", "protocols": []string{"openai", "anthropic"}, "baseUrl": e.provider.srv.URL, "apiKey": goodKey, "models": []string{"m1", "m2"}}}), 200, "")
	update := func(protocols ...string) result {
		return e.do(call{method: "PATCH", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: path + "/relay", body: map[string]any{"protocols": protocols}})
	}
	harnesses := func() any {
		for _, m := range list(e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models"}).json(t)["data"]) {
			if m["name"] == "relay/m1" {
				return m["harnesses"]
			}
		}
		return nil
	}
	if got := harnesses(); !reflect.DeepEqual(got, []any{"claude-code", "codex", "pi", "native"}) {
		t.Errorf("harnesses of both protocols: %v", got)
	}
	e.want(e.createVersion("reviewer", bundle(t, reviewer("relay/m1"), map[string]string{"AGENTS.md": "Review."})), 200, "")
	made := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	inUse := func(field, want string) {
		t.Helper()
		r := update("openai")
		e.want(r, 409, "conflict")
		if er := r.json(t)["error"].(map[string]any); er["reason"] != "model_in_use" || er["details"].(map[string]any)[field] != want {
			t.Fatalf("want %s %s: %s", field, want, r.body)
		}
	}
	inUse("template", "reviewer@1")
	asked := e.provider.requests()
	e.want(update("anthropic", "openai"), 200, "")
	if n := e.provider.requests() - asked; n != 4 {
		t.Errorf("a new order of the protocols asked the provider %d times, want each protocol twice", n)
	}
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/templates/{name}/versions/{version}", path: "/v1/projects/" + e.project + "/templates/reviewer/versions/1"}), 204, "")
	inUse("agentId", made)
	e.want(update("anthropic"), 200, "")
	if got := harnesses(); !reflect.DeepEqual(got, []any{"claude-code", "pi"}) {
		t.Errorf("harnesses of anthropic: %v", got)
	}
	e.want(e.do(call{method: "DELETE", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + made}), 204, "")
	e.want(update("openai"), 200, "")
	e.want(update(), 400, "invalid_request")
}

func TestAModelThatTheHarnessCannotRun(t *testing.T) {
	e := newEnv(t)
	e.modelProvider("relay", "openai", "gpt-6.3-astra")
	e.modelProvider("both", "openai,anthropic", "m1")
	refused := func(r result, field string) {
		t.Helper()
		const want = "relay/gpt-6.3-astra cannot run on claude-code: its provider serves only openai"
		wantField(t, e, r, field)
		if got := r.json(t)["error"].(map[string]any)["message"]; got != want {
			t.Errorf("\n got %v\nwant %s", got, want)
		}
	}
	publish := func(yaml string) result {
		return e.createVersion("reviewer", bundle(t, yaml, map[string]string{"AGENTS.md": "Review."}))
	}
	refused(publish(reviewer("relay/gpt-6.3-astra")), "config.model")
	codex := strings.Replace(reviewer("relay/gpt-6.3-astra"), "harness: claude-code", "harness: codex", 1)
	e.want(publish(codex), 200, "")
	e.want(publish(reviewer("both/m1")), 200, "")
	create := func(body map[string]any) result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body})
	}
	refused(create(map[string]any{"template": "reviewer@2", "config": map[string]any{"model": "relay/gpt-6.3-astra"}}), "config.model")

	agent := e.createAgent(map[string]any{"template": "reviewer@2"})["id"].(string)
	config := func(path, pattern string, model string) result {
		return e.do(call{method: "PATCH", pattern: pattern, path: path, body: map[string]any{"model": model}})
	}
	r := config("/v1/agents/"+agent+"/config", "/v1/agents/{agentId}/config", "relay/gpt-6.3-astra")
	e.want(r, 400, "invalid_request")
	if !strings.Contains(string(r.body), "relay/gpt-6.3-astra cannot run on claude-code") {
		t.Errorf("a config change: %s", r.body)
	}
	if r := e.commit(agent, "Use Astra", map[string]any{"paddock.yaml": reviewer("relay/gpt-6.3-astra")}); r.status == 200 || !strings.Contains(string(r.body), "relay/gpt-6.3-astra cannot run on claude-code") {
		t.Errorf("a commit: %d %s", r.status, r.body)
	}

	session := func(body map[string]any) result {
		return e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/sessions", path: "/v1/agents/" + agent + "/sessions", body: body})
	}
	refused(session(map[string]any{"config": map[string]any{"model": "relay/gpt-6.3-astra"}}), "config.model")
	refused(session(map[string]any{"config": map[string]any{"smallModel": "relay/gpt-6.3-astra"}, "message": map[string]any{"text": "hi"}}), "config.smallModel")
	r = session(map[string]any{"externalId": "one"})
	e.want(r, 200, "")
	made := r.json(t)["session"].(map[string]any)["id"].(string)
	refused(config("/v1/sessions/"+made+"/config", "/v1/sessions/{sessionId}/config", "relay/gpt-6.3-astra"), "model")
	e.want(config("/v1/sessions/"+made+"/config", "/v1/sessions/{sessionId}/config", "both/m1"), 200, "")
	e.want(session(map[string]any{"externalId": "one", "config": map[string]any{"model": "relay/gpt-6.3-astra"}}), 200, "")
	e.want(session(map[string]any{"harness": "codex"}), 200, "")
	e.want(session(map[string]any{"harness": "codex", "config": map[string]any{"model": "relay/gpt-6.3-astra"}}), 200, "")

	e.want(e.commit(agent, "Use Codex", map[string]any{"paddock.yaml": codex}), 200, "")
	refused(session(map[string]any{"harness": "claude-code"}), "harness")
	e.want(session(map[string]any{"harness": "claude-code", "config": map[string]any{"model": "both/m1"}}), 200, "")
}

func TestNoProviderInAPrivateNetwork(t *testing.T) {
	e := newEnv(t)
	svc, err := apiservice.New(e.ctx, apiservice.Options{DB: e.db, Gateway: e.gateway, Runtime: e.rtc,
		TokenKeys: e.tokenKeys, SecretKey: secretKey, Plugin: e.plugin})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(&host.Servers{HTTP: mux, Internal: grpc.NewServer(), Health: func(string, func(context.Context) error) {}})
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	for _, address := range []string{"https://10.255.255.1", "https://169.254.169.254"} {
		r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers",
			body: map[string]any{"name": "inside", "protocols": []string{"openai"}, "baseUrl": address, "apiKey": goodKey, "models": []string{"m1"}}})
		e.want(r, 400, "invalid_request")
		if !strings.Contains(string(r.body), "a connection to a private or link-local address is not allowed") {
			t.Errorf("%s: %s", address, r.body)
		}
	}
}

func TestModelCatalogFacts(t *testing.T) {
	e := newEnv(t)
	agent := e.createAgent(nil)["id"].(string)
	e.modelProvider("acme", "openai", "gpt-6.2-astra", "gpt-5.5", "custom")
	for _, route := range []call{
		{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models"},
		{method: "GET", pattern: "/v1/agents/{agentId}/models", path: "/v1/agents/" + agent + "/models"},
	} {
		models := map[string]map[string]any{}
		for _, m := range list(e.do(route).json(t)["data"]) {
			models[m["name"].(string)] = m
		}
		if got := models["acme/gpt-6.2-astra"]; !reflect.DeepEqual(got, map[string]any{
			"name": "acme/gpt-6.2-astra", "provider": "acme", "scope": "project",
			"contextWindow": 1_050_000.0, "maxInputTokens": 922_000.0, "maxOutputTokens": 128_000.0,
			"efforts": []any{"low", "medium", "high", "xhigh", "max"}, "defaultEffort": nil, "speeds": []any{"standard", "fast", "ultrafast"},
			"harnesses": []any{"codex", "pi", "native"},
		}) {
			t.Errorf("%s: project Astra = %v", route.path, got)
		}
		for _, id := range []string{"gpt-5.5", "acme/gpt-5.5"} {
			m := models[id]
			if m["maxInputTokens"] != nil || m["defaultEffort"] != "medium" || !reflect.DeepEqual(m["efforts"], []any{"none", "low", "medium", "high", "xhigh"}) {
				t.Errorf("%s: %s = %v", route.path, id, m)
			}
		}
		for _, field := range []string{"contextWindow", "maxInputTokens", "maxOutputTokens", "efforts", "defaultEffort", "speeds"} {
			if v, ok := models["acme/custom"][field]; !ok || v != nil {
				t.Errorf("%s: unknown %s must be null: %v", route.path, field, models["acme/custom"])
			}
		}
	}
}

func TestModelCatalogScopes(t *testing.T) {
	e := newEnv(t)
	body := map[string]any{"name": "builtin", "protocols": []string{"anthropic"}, "baseUrl": e.provider.srv.URL, "apiKey": goodKey, "models": []string{"m1"}}
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: "/v1/projects/" + e.project + "/model-providers", body: body}), 200, "")
	var got []string
	for _, m := range e.do(call{method: "GET", pattern: "/v1/projects/{projectId}/models", path: "/v1/projects/" + e.project + "/models"}).json(t)["data"].([]any) {
		m := m.(map[string]any)
		got = append(got, m["name"].(string)+"|"+m["provider"].(string)+"|"+m["scope"].(string))
	}
	want := []string{"claude-opus-5-5|anthropic|deployment", "claude-sonnet-5-5|anthropic|deployment", "claude-haiku-5-5|anthropic|deployment",
		"gpt-5.5|openai|deployment", "builtin/m1|builtin|project"}
	if !slices.Equal(got, want) {
		t.Fatalf("the catalog %v, want %v", got, want)
	}
}

func TestUnavailableModels(t *testing.T) {
	e := newEnv(t)
	e.modelProvider("acme", "openai", "m1", "m2")
	publish := func(yaml string) result {
		return e.createVersion("reviewer", bundle(t, yaml, map[string]string{"AGENTS.md": "Review."}))
	}
	small := func(model string) string {
		return strings.Replace(reviewer("claude-opus-5-5"), "  permission_mode:", "  small_model: "+model+"\n  permission_mode:", 1)
	}
	create := func(body map[string]any) result {
		return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body})
	}
	refused := func(r result, field, message string) {
		t.Helper()
		wantField(t, e, r, field)
		if got := r.json(t)["error"].(map[string]any)["message"]; got != message {
			t.Errorf("\n got %v\nwant %s", got, message)
		}
	}
	const opusAny = `model "claude-opus-4-1" is not available to this agent. Models: claude-opus-5-5, claude-haiku-5-5, claude-sonnet-5-5, gpt-5.5, acme/m1, acme/m2`
	const opus = `model "claude-opus-4-1" is not available to this agent. Models: claude-opus-5-5, claude-haiku-5-5, claude-sonnet-5-5`
	const third = `model "acme/m3" is not available to this agent. Models: claude-opus-5-5, claude-haiku-5-5, claude-sonnet-5-5`
	const thirdAny = `model "acme/m3" is not available to this agent. Models: acme/m1, acme/m2, gpt-5.5, claude-opus-5-5, claude-haiku-5-5, claude-sonnet-5-5`
	refused(publish(reviewer("claude-opus-4-1")), "config.model", opus)
	refused(publish(small("acme/m3")), "config.small_model", third)
	refused(create(map[string]any{"config": map[string]any{"model": "claude-opus-4-1"}}), "config.model", opusAny)
	refused(create(map[string]any{"config": map[string]any{"smallModel": "acme/m3"}}), "config.smallModel", thirdAny)

	agent := e.createAgent(nil)["id"].(string)
	r := e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + agent + "/config", body: map[string]any{"model": "claude-opus-4-1"}})
	e.want(r, 400, "invalid_request")
	if got := r.json(t)["error"].(map[string]any)["message"].(string); !strings.Contains(got, opusAny) {
		t.Errorf("a config change: %s", got)
	}

	e.exec(`UPDATE api_things SET doc = jsonb_set(doc, '{protocols}', '["openai", "anthropic"]') WHERE project_id = $1 AND id = 'acme'`, e.project)
	e.want(publish(small("acme/m2")), 200, "")
	e.exec(`UPDATE api_things SET doc = jsonb_set(doc, '{models}', '[{"id": "m1"}]') WHERE project_id = $1 AND id = 'acme'`, e.project)
	second := `model "acme/m2" is not available to this agent. Models: acme/m1, claude-opus-5-5, claude-haiku-5-5, claude-sonnet-5-5`
	refused(create(map[string]any{"template": "reviewer@1"}), "template", second)
	e.want(create(map[string]any{"template": "reviewer@1", "config": map[string]any{"smallModel": "acme/m1"}}), 200, "")
}

func TestInstalledModelCatalog(t *testing.T) {
	for _, offered := range []bool{true, false} {
		binding := ""
		if offered {
			binding = "provider: primary, "
		}
		f, ps := srvconfig.Parse([]byte(`models:
  providers: [{name: primary, protocols: [openai, anthropic], api_key: unused, base_url: "http://gateway.internal"}]
  catalog:
    vendor-text-2: {`+binding+`context_window: 123456, max_input_tokens: 110000, max_output_tokens: 8000, non_streaming_max_output_tokens: 4000, efforts: [minimal, low, high], speeds: []}`), 0)
		if len(ps) != 0 {
			t.Fatal(ps)
		}
		e := newCatalogEnv(t, modelcatalog.FromFile(f.Models))
		agent := e.createAgent(nil)["id"].(string)
		e.modelProvider("own", "anthropic,openai", "vendor-text-2")
		want := []string{"own/vendor-text-2"}
		if offered {
			want = append([]string{"vendor-text-2"}, want...)
		}
		entries := list(e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/models", path: "/v1/agents/" + agent + "/models"}).json(t)["data"])
		if len(entries) != len(want) {
			t.Fatalf("models = %v, want %v", entries, want)
		}
		for i, m := range entries {
			if m["name"] != want[i] || m["contextWindow"] != 123456.0 || m["maxOutputTokens"] != 8000.0 || !reflect.DeepEqual(m["speeds"], []any{}) || !reflect.DeepEqual(m["efforts"], []any{"minimal", "low", "high"}) {
				t.Fatalf("catalog entry = %v", m)
			}
		}
		resp, err := e.api.GetModelEndpoint(e.ctx, &svcv1.GetModelEndpointRequest{AgentId: agent})
		if err != nil || len(resp.GetModelEndpoints()) != len(control.Harnesses) {
			t.Fatalf("GetModelEndpoint: %v, %v", resp, err)
		}
		for _, harness := range control.Harnesses {
			ep := resp.GetModelEndpoints()[harness]
			if !slices.Equal(ep.GetProviderModels(), want) {
				t.Fatalf("%s models %v, want %v", harness, ep.GetProviderModels(), want)
			}
			for _, name := range want {
				m := ep.GetModels()[name]
				if m.GetContextWindow() != 123456 || m.GetMaxInputTokens() != 110000 || m.GetMaxOutputTokens() != 4000 || !slices.Equal(m.GetEfforts(), []string{"low", "high"}) {
					t.Errorf("harness facts %v", m)
				}
			}
		}
		for _, name := range []string{"vendor-text-2", "own/vendor-text-2"} {
			r := e.createVersion("reviewer", bundle(t, reviewer(name), map[string]string{"AGENTS.md": "Review."}))
			if !offered && name == "vendor-text-2" {
				e.want(r, 400, "invalid_request")
			} else {
				e.want(r, 200, "")
			}
		}
	}
}
