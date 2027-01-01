// SPDX-License-Identifier: AGPL-3.0-only

package internalapi_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/access"
	"github.com/wenfengwang/paddock/internal/apisvc/internalapi"
	"github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/publicapi"
	"github.com/wenfengwang/paddock/internal/apisvc/sandboxproviders"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/modelcatalog/catalogtest"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

var secretKey = bytes.Repeat([]byte{7}, 32)

var tokenKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, ed25519.SeedSize))

func tokenKeys(t *testing.T, keys ...ed25519.PrivateKey) signedtoken.Keys {
	t.Helper()
	list := []string{base64.StdEncoding.EncodeToString(keys[0].Seed())}
	for _, k := range keys[1:] {
		list = append(list, base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey)))
	}
	k, err := signedtoken.ParseKeys(list...)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

type env struct {
	t       *testing.T
	ctx     context.Context
	db      *pgxpool.Pool
	project string
	agent   string
	client  svcv1.ApiClient
	gateway *gateway
	policy  *policy
	now     func() time.Time
}

type gateway struct {
	svcv1.GatewayClient
	states map[string]*svcv1.AgentState
	err    error
}

func (g *gateway) GetAgentStates(_ context.Context, r *svcv1.GetAgentStatesRequest, _ ...grpc.CallOption) (*svcv1.GetAgentStatesResponse, error) {
	out := &svcv1.GetAgentStatesResponse{States: map[string]*svcv1.AgentState{}}
	for _, id := range r.GetAgentIds() {
		if st := g.states[id]; st != nil {
			out.States[id] = st
		}
	}
	return out, g.err
}

type policy struct {
	mu     sync.Mutex
	def    authz.Plugin
	allow  func(authz.Request) (bool, error)
	err    error
	reason string
}

const testCredential = "deployment-credential-of-the-test"

var testIdentity = authz.Identity{ID: "idn_ci", Name: "ci"}

func (p *policy) set(allow func(authz.Request) (bool, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.allow = allow
}

func (p *policy) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

func (p *policy) Authenticate(_ context.Context, cred string) (authz.Identity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.err != nil:
		return authz.Identity{}, p.err
	case cred != testCredential:
		return authz.Identity{}, authz.ErrUnauthenticated
	}
	return testIdentity, nil
}

func (p *policy) Allow(ctx context.Context, r authz.Request) (bool, string, error) {
	p.mu.Lock()
	f := p.allow
	p.mu.Unlock()
	if f == nil {
		return p.def.Allow(ctx, r)
	}
	ok, err := f(r)
	if ok {
		return ok, "", err
	}
	return ok, p.reason, err
}

func (p *policy) Projects(ctx context.Context, id authz.Identity) (authz.Projects, error) {
	return p.def.Projects(ctx, id)
}

func newPolicy(t *testing.T) *policy {
	def, err := authz.DefaultPlugin(strings.Repeat("s", authz.MinSecretLen))
	if err != nil {
		t.Fatal(err)
	}
	return &policy{def: def}
}

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func newEnv(t *testing.T) *env {
	pool := pgtest.Pool(t)
	ctx := context.Background()
	if err := migrate.Apply(ctx, pool, migrations.Service, migrations.FS()); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, db: pool, project: ids.New("prj"), agent: ids.New("agt"), gateway: &gateway{}, policy: newPolicy(t), now: time.Now}
	e.gateway.states = map[string]*svcv1.AgentState{e.agent: {}}
	e.projectRow(e.project)
	e.agentRow(e.agent, "active")
	for v, d := range map[int]string{1: digest("a"), 2: digest("b")} {
		e.exec(`INSERT INTO api_template_versions (project_id, name, version, harness, model, digest, secrets, created_at, bundle)
VALUES ($1, 'reviewer', $2, 'pi', 'm', $3, '[]', now(), $4)`, e.project, v, d, []byte(strings.Repeat(d[7:8], 10)))
	}
	t.Cleanup(internalapi.SetChunkSize(4))
	now, keys := func() time.Time { return e.now() }, tokenKeys(t, tokenKey)
	svc := &internalapi.Service{Service: publicapi.New(publicapi.Options{DB: pool, SecretKey: secretKey, TokenKeys: keys,
		Plugin: e.policy, Gateway: e.gateway, Now: now, DeploymentModels: testDeployment(t)})}
	lis := bufconn.Listen(1 << 20)
	g := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	svcv1.RegisterApiServer(g, svc)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	cc, err := grpc.NewClient("passthrough:///api",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	e.client = svcv1.NewApiClient(cc)
	return e
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx, q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *env) projectRow(id string) {
	e.exec(`INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'test', now())`, id)
}

func (e *env) agentRow(id, state string) {
	e.exec(`INSERT INTO api_agent_registry (id, project_id, template_name, sandbox_provider, created_event, state, created_at)
VALUES ($1, $2, 'reviewer', 'e2b', $3, $4, now())`, id, e.project, ids.New("evt"), state)
}

func (e *env) agentSecret(agentID, name, value string) {
	sealed, err := secretbox.Seal(secretKey, secretbox.AgentSecretContext(e.project, agentID, name), value)
	if err == nil {
		err = publicapi.AgentSecrets(agentID).Add(e.ctx, e.db, e.project, name, &publicv1.SecretInfo{Name: name}, sealed)
	}
	if err != nil {
		e.t.Fatal(err)
	}
}

const (
	createSession = "paddock.public.v1.Sessions.CreateSession"
	listSessions  = "paddock.public.v1.Sessions.ListSessions"
	agentSessions = "paddock.public.v1.Sessions.ListAgentSessions"
)

func (e *env) authorize(route, credential string, r *svcv1.AuthorizeRequest) (*svcv1.AuthorizeResponse, *apierror.Error) {
	e.t.Helper()
	r.Route, r.Authorization = route, "Bearer "+credential
	resp, err := e.client.Authorize(e.ctx, r)
	if err == nil {
		return resp, &apierror.Error{}
	}
	refused, ok := apierror.Of(err)
	if !ok {
		e.t.Fatalf("%s for %v: %v is no error of the API", route, r, err)
	}
	return nil, refused
}

func TestAuthorize(t *testing.T) {
	e := newEnv(t)
	service := &corev1.Actor{Kind: "service", Id: &testIdentity.ID, Name: &testIdentity.Name}
	resp, refused := e.authorize(createSession, testCredential, &svcv1.AuthorizeRequest{AgentId: e.agent})
	if resp.GetProjectId() != e.project || resp.GetToken() != nil || !proto.Equal(resp.GetActor(), service) {
		t.Fatalf("Authorize = %v, %v", resp, refused)
	}
	send := &svcv1.AuthorizeRequest{AgentId: e.agent, Author: []string{`{"id":"usr_ada"}`}}
	resp, refused = e.authorize(createSession, testCredential, send)
	if !proto.Equal(resp.GetActor(), &corev1.Actor{Kind: "user", Id: proto.String("usr_ada")}) {
		t.Fatalf("for an author: %v, %v", resp, refused)
	}
	foreign := ids.New("agt")
	e.exec(`INSERT INTO api_agent_registry (id, project_id, template_name, sandbox_provider, created_event, state, created_at)
VALUES ($1, $2, 'reviewer', 'e2b', $3, 'active', now())`, foreign, ids.New("prj"), ids.New("evt"))
	if _, refused := e.authorize(agentSessions, testCredential, &svcv1.AuthorizeRequest{AgentId: foreign}); refused.Status != 0 {
		t.Errorf("for an agent of another project: %v; the default plugin allows every project", refused)
	}
	if _, refused := e.authorize(agentSessions, testCredential, &svcv1.AuthorizeRequest{AgentId: ids.New("agt")}); refused.Status != 404 {
		t.Errorf("for an agent that does not exist: %v, want not found", refused)
	}
	if _, err := e.client.Authorize(e.ctx, &svcv1.AuthorizeRequest{Route: "paddock.public.v1.Sessions", AgentId: e.agent}); err == nil {
		t.Error("what is no route is allowed")
	}
	var asked []authz.Request
	e.policy.set(func(r authz.Request) (bool, error) {
		asked = append(asked, r)
		return r.Action == authz.AgentsRead, nil
	})
	if _, refused := e.authorize(createSession, testCredential, send); refused.Status != 403 {
		t.Errorf("an identity that may read but not send: %v, want forbidden", refused)
	}
	want := authz.Request{Identity: testIdentity, Action: authz.AgentsSend, Project: e.project, Agent: e.agent, Author: "usr_ada"}
	if len(asked) != 2 || !reflect.DeepEqual(asked[0], want) || asked[1].Action != authz.AgentsRead || asked[1].Author != "usr_ada" {
		t.Errorf("the plugin was asked %+v", asked)
	}
	asked = nil
	for _, r := range []*svcv1.AuthorizeRequest{{ProjectId: e.project}, {ProjectId: e.project, AgentIds: []string{e.agent}}} {
		if _, refused := e.authorize(listSessions, testCredential, r); refused.Status != 0 {
			t.Errorf("%v: %v", r, refused)
		}
	}
	project := authz.Request{Identity: testIdentity, Action: authz.AgentsRead, Project: e.project}
	agent := project
	agent.Agent = e.agent
	if !reflect.DeepEqual(asked, []authz.Request{project, agent}) {
		t.Errorf("for a list of a project, then of one agent, the plugin was asked %+v", asked)
	}
	for _, r := range []*svcv1.AuthorizeRequest{{ProjectId: e.project, AgentIds: []string{e.agent, foreign}}, {ProjectId: ids.New("prj")}} {
		if _, refused := e.authorize(listSessions, testCredential, r); refused.Status != 404 {
			t.Errorf("%v: %v, want not found", r, refused)
		}
	}
	many := &svcv1.AuthorizeRequest{ProjectId: e.project, AgentIds: make([]string, signedtoken.MaxAgents+1)}
	if _, refused := e.authorize(listSessions, testCredential, many); refused.Status != 400 || refused.Details.GetField() != "agent" {
		t.Errorf("over %d agents: %v", signedtoken.MaxAgents, refused)
	}
	e.policy.set(func(authz.Request) (bool, error) { return false, nil })
	if _, refused := e.authorize(createSession, testCredential, send); refused.Status != 404 {
		t.Errorf("an identity that may not read: %v, want not found", refused)
	}
	denied := apierror.Forbidden("the plugin's own words")
	for _, down := range []error{errors.New("down"), denied, denied.GRPCStatus().Err()} {
		e.policy.set(func(authz.Request) (bool, error) { return false, down })
		if _, refused := e.authorize(createSession, testCredential, send); refused.Status != 503 || refused.Reason != "authorization" {
			t.Errorf("an Allow error: %v, want unavailable", refused)
		}
	}
	e.policy.set(nil)
	e.policy.fail(errors.New("the key store is down"))
	if _, refused := e.authorize(createSession, testCredential, send); refused.Status != 503 || refused.Reason != "authorization" {
		t.Errorf("an Authenticate error: %v, want unavailable", refused)
	}
	e.policy.fail(nil)
	for _, cred := range []string{"another", "pdk_sk_" + strings.Repeat("a", 40)} {
		if _, refused := e.authorize(createSession, cred, send); refused.Status != 401 || refused.Reason != "" {
			t.Errorf("credential %q: %v, want unauthenticated with no reason", cred, refused)
		}
	}
	for header, reason := range map[string]string{"": "missing", "Basic x": "malformed"} {
		_, err := e.client.Authorize(e.ctx, &svcv1.AuthorizeRequest{Route: createSession, Authorization: header, AgentId: e.agent})
		if refused, _ := apierror.Of(err); refused == nil || refused.Status != 401 || refused.Reason != reason {
			t.Errorf("Authorization %q: %v, want %s", header, err, reason)
		}
	}
}

func TestSandboxSecrets(t *testing.T) {
	e := newEnv(t)
	e.agentSecret(e.agent, "GITHUB_SECRET", "agent-github")
	got, err := e.client.GetSandboxSecrets(e.ctx, &svcv1.GetSandboxSecretsRequest{AgentId: e.agent})
	want := &svcv1.GetSandboxSecretsResponse{Secrets: []*svcv1.SandboxSecret{{Name: "GITHUB_SECRET", Value: "agent-github"}}}
	if err != nil || !proto.Equal(got, want) {
		t.Errorf("GetSandboxSecrets = %v, %v", got, err)
	}
	if _, err := e.client.GetSandboxSecrets(e.ctx, &svcv1.GetSandboxSecretsRequest{AgentId: ids.New("agt")}); status.Code(err) != codes.NotFound {
		t.Errorf("of no agent: %v, want not found", err)
	}
}

func testDeployment(t *testing.T) modelcatalog.Deployment {
	return modelcatalog.FromFile(catalogtest.Models(t,
		modelcatalog.Provider{Name: "corp", Protocols: []string{"anthropic"}, Models: []string{"claude-opus-5-5", "house-model"}},
		modelcatalog.Provider{Name: "oa", Protocols: []string{"openai"}, Models: []string{"gpt-5.5"}},
		modelcatalog.Provider{Name: "gateway", Protocols: []string{"openai", "anthropic"}, Models: []string{"gemini-4-neon"}},
	))
}

func (e *env) modelProvider(project, name, protocols string, models ...string) {
	e.t.Helper()
	p := &publicv1.ModelProvider{Name: name, Protocols: strings.Split(protocols, ","), KeyPreview: "k", Status: "ok"}
	for _, m := range models {
		p.Models = append(p.Models, &publicv1.ProviderModel{Id: m})
	}
	if err := modelproviders.Providers.Add(e.ctx, e.db, project, name, p, []byte{0}); err != nil {
		e.t.Fatal(err)
	}
}

func TestModelEndpoint(t *testing.T) {
	e := newEnv(t)
	e.modelProvider(e.project, "corp", "anthropic", "claude-haiku-5-5", "byok-model")
	e.modelProvider(e.project, "oai", "openai", "gpt-5.5", "gpt-6.1-terra", "gpt-6.3-astra")
	e.modelProvider(e.project, "g", "anthropic,openai", "gemini-4-carbon", "gemini-helium")
	resp, err := e.client.GetModelEndpoint(e.ctx, &svcv1.GetModelEndpointRequest{AgentId: e.agent})
	if err != nil || len(resp.GetModelEndpoints()) != 4 {
		t.Fatalf("GetModelEndpoint = %v, %v", resp, err)
	}
	pi, cc, codex := resp.GetModelEndpoints()["pi"], resp.GetModelEndpoints()["claude-code"], resp.GetModelEndpoints()["codex"]
	wantNative := proto.CloneOf(codex)
	for _, model := range wantNative.GetModels() {
		model.Fast = false
	}
	if got := resp.GetModelEndpoints()["native"]; !proto.Equal(got, wantNative) {
		t.Fatalf("native endpoint %v, want the Responses catalog without fast mode", got)
	}
	if pi.GetBaseUrl() != "" || !maps.Equal(pi.GetProviderProtocols(), map[string]string{"corp": "anthropic", "oai": "openai", "g": "anthropic"}) {
		t.Fatalf("pi endpoint %v", pi)
	}
	for name, want := range map[string][]string{
		"claude-code": {"claude-opus-5-5", "house-model", "gemini-4-neon", "corp/claude-haiku-5-5", "corp/byok-model", "g/gemini-4-carbon", "g/gemini-helium"},
		"codex":       {"gpt-5.5", "gemini-4-neon", "g/gemini-4-carbon", "g/gemini-helium", "oai/gpt-5.5", "oai/gpt-6.1-terra", "oai/gpt-6.3-astra"},
		"pi": {"claude-opus-5-5", "house-model", "gpt-5.5", "gemini-4-neon", "corp/claude-haiku-5-5", "corp/byok-model", "g/gemini-4-carbon", "g/gemini-helium",
			"oai/gpt-5.5", "oai/gpt-6.1-terra", "oai/gpt-6.3-astra"},
	} {
		ep := resp.GetModelEndpoints()[name]
		if !slices.Equal(ep.GetProviderModels(), want) || len(ep.GetModels()) != len(want) {
			t.Fatalf("%s endpoint %v, want %v", name, ep, want)
		}
		if name != "pi" && (ep.GetBaseUrl() != "" || len(ep.GetProviderProtocols()) != 0) {
			t.Fatalf("%s endpoint %v", name, ep)
		}
	}
	five, four, three := []string{"low", "medium", "high", "xhigh", "max"}, []string{"low", "medium", "high", "xhigh"}, []string{"low", "medium", "high"}
	for _, c := range []struct {
		ep             *linkv1.ModelEndpoint
		model          string
		protocol       string
		efforts        []string
		fast           bool
		window, output int64
	}{
		{pi, "claude-opus-5-5", "anthropic", five, true, 1_000_000, 128_000},
		{pi, "gpt-5.5", "openai", four, true, 1_050_000, 128_000},
		{pi, "oai/gpt-5.5", "openai", four, true, 1_050_000, 128_000},
		{pi, "gemini-4-neon", "openai", four, false, 1_048_576, 65_536},
		{pi, "g/gemini-4-carbon", "anthropic", three, false, 1_048_576, 32_768},
		{cc, "claude-opus-5-5", "anthropic", five, true, 1_000_000, 128_000},
		{cc, "corp/claude-haiku-5-5", "anthropic", five, false, 1_000_000, 128_000},
		{cc, "gemini-4-neon", "anthropic", four, false, 1_048_576, 65_536},
		{codex, "gpt-5.5", "openai", four, true, 1_050_000, 128_000},
		{codex, "g/gemini-4-carbon", "openai", three, false, 1_048_576, 32_768},
	} {
		if got := c.ep.GetModels()[c.model]; got.GetProtocol() != c.protocol || !slices.Equal(got.GetEfforts(), c.efforts) || got.GetFast() != c.fast ||
			got.GetContextWindow() != c.window || got.GetMaxOutputTokens() != c.output {
			t.Fatalf("model %s: %v", c.model, got)
		}
	}
	for _, ep := range []*linkv1.ModelEndpoint{codex, pi} {
		for _, id := range []string{"oai/gpt-6.1-terra", "oai/gpt-6.3-astra"} {
			got := ep.GetModels()[id]
			if got.GetContextWindow() != 1_050_000 || got.GetMaxInputTokens() != 922_000 || got.GetMaxOutputTokens() != 128_000 ||
				!slices.Equal(got.GetEfforts(), five) || !got.GetFast() {
				t.Fatalf("%s: %v", id, got)
			}
		}
	}
	for _, name := range []string{"house-model", "corp/byok-model"} {
		got := cc.GetModels()[name]
		if got.GetProtocol() != "anthropic" || len(got.GetEfforts()) != 0 || got.GetFast() || got.GetContextWindow() != 0 || got.GetMaxInputTokens() != 0 || got.GetMaxOutputTokens() != 0 {
			t.Fatalf("model %s without metadata: %v", name, got)
		}
	}
}

func TestTemplateBundleAndImage(t *testing.T) {
	e := newEnv(t)
	stream, err := e.client.GetTemplateBundle(e.ctx, &svcv1.GetTemplateBundleRequest{AgentId: e.agent, Digest: digest("b")})
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	chunks := 0
	for {
		c, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, c.GetData()...)
		chunks++
	}
	if string(got) != "bbbbbbbbbb" || chunks != 3 {
		t.Fatalf("bundle %q in %d chunks", got, chunks)
	}
	stream, err = e.client.GetTemplateBundle(e.ctx, &svcv1.GetTemplateBundleRequest{AgentId: e.agent, Digest: digest("c")})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown digest: %v", err)
	}

	img, err := e.client.GetAgentSandboxSpec(e.ctx, &svcv1.GetAgentSandboxSpecRequest{AgentId: e.agent})
	if err != nil || img.GetProjectId() != e.project || img.GetSandboxProvider() != "e2b" {
		t.Fatalf("GetAgentSandboxSpec = %v, %v", img, err)
	}
	gone := ids.New("agt")
	e.agentRow(gone, "deleted")
	ctx, cancel := context.WithTimeout(e.ctx, time.Minute)
	defer cancel()
	if _, err := e.client.GetAgentSandboxSpec(ctx, &svcv1.GetAgentSandboxSpecRequest{AgentId: gone}); status.Code(err) != codes.NotFound {
		t.Fatalf("a deleted agent: %v", err)
	}
}

func TestLatestTemplate(t *testing.T) {
	e := newEnv(t)
	latest := func(agent string) (*svcv1.TemplateRelease, error) {
		return e.client.GetLatestTemplate(e.ctx, &svcv1.GetLatestTemplateRequest{AgentId: agent})
	}
	other := ids.New("prj")
	e.projectRow(other)
	e.exec(`UPDATE api_template_versions SET message = 'Reviews go out faster.', created_at = '2026-12-26T09:30:00Z' WHERE project_id = $1 AND version = 2`, e.project)
	e.exec(`INSERT INTO api_template_versions (project_id, name, version, harness, model, digest, secrets, created_at, bundle)
SELECT $1, name, 3, harness, model, digest, secrets, now(), bundle FROM api_template_versions WHERE project_id = $2 AND version = 2`, other, e.project)
	want := &svcv1.TemplateRelease{Name: "reviewer", Version: 2, Digest: digest("b"), Message: "Reviews go out faster.", CreatedAt: "2026-12-26T09:30:00.000Z"}
	if got, err := latest(e.agent); err != nil || !proto.Equal(got, want) {
		t.Fatalf("the latest version = %v, %v; want %v", got, err, want)
	}
	e.exec(`INSERT INTO api_template_versions (project_id, name, version, harness, model, digest, secrets, created_at, bundle)
VALUES ($1, 'reviewer', 10, 'pi', 'm', $2, '[]', now(), 'x')`, e.project, digest("c"))
	if got, err := latest(e.agent); err != nil || got.GetVersion() != 10 || got.GetMessage() != "" {
		t.Fatalf("after another publish = %v, %v", got, err)
	}

	bare, creating, deleted := ids.New("agt"), ids.New("agt"), ids.New("agt")
	e.exec(`INSERT INTO api_agent_registry (id, project_id, sandbox_provider, created_event, state, created_at) VALUES ($1, $2, 'e2b', $3, 'active', now())`,
		bare, e.project, ids.New("evt"))
	e.agentRow(creating, "creating")
	e.agentRow(deleted, "deleted")
	if got, err := latest(creating); err != nil || got.GetVersion() != 10 {
		t.Errorf("of an agent that is being created: %v, %v", got, err)
	}
	for name, agent := range map[string]string{"a bare agent": bare, "a deleted agent": deleted, "no agent": ids.New("agt")} {
		if got, err := latest(agent); status.Code(err) != codes.NotFound {
			t.Errorf("of %s: %v, %v; want not found", name, got, err)
		}
	}
	e.exec(`DELETE FROM api_template_versions WHERE project_id = $1`, e.project)
	if got, err := latest(e.agent); status.Code(err) != codes.NotFound {
		t.Errorf("of a deleted template: %v, %v; want not found", got, err)
	}
}

func TestCheckDefinition(t *testing.T) {
	e := newEnv(t)
	e.modelProvider(e.project, "own", "openai", "gpt-7-nova")
	other := ids.New("prj")
	e.projectRow(other)
	e.modelProvider(other, "theirs", "openai", "gpt-9")
	e.agentSecret(e.agent, "GITHUB_TOKEN", "t")
	e.agentSecret(ids.New("agt"), "SLACK_TOKEN", "t")
	for name, tc := range map[string]struct {
		req             *svcv1.CheckDefinitionRequest
		problems, unset []string
	}{
		"nothing":                {req: &svcv1.CheckDefinitionRequest{}},
		"what the agent can use": {req: &svcv1.CheckDefinitionRequest{Models: []string{"house-model", "own/gpt-7-nova", "gpt-5.5"}, Secrets: []string{"GITHUB_TOKEN"}}},
		"models it cannot use": {req: &svcv1.CheckDefinitionRequest{Models: []string{"gpt-9", "gpt-9", "theirs/gpt-9", "gpt-7-nova"}}, problems: []string{
			`model "gpt-9" is not available to this agent. Models: gpt-5.5, own/gpt-7-nova, house-model, gemini-4-neon, claude-opus-5-5`,
			`model "theirs/gpt-9" is not available to this agent. Models: own/gpt-7-nova, gpt-5.5, house-model, gemini-4-neon, claude-opus-5-5`,
			`model "gpt-7-nova" is not available to this agent. Models: own/gpt-7-nova, gpt-5.5, gemini-4-neon, house-model, claude-opus-5-5`,
		}},
		"what the harness runs": {req: &svcv1.CheckDefinitionRequest{Harness: "codex", Models: []string{"gpt-5.5", "own/gpt-7-nova", "gemini-4-neon"}}},
		"what it does not": {req: &svcv1.CheckDefinitionRequest{Harness: "claude-code", Models: []string{"own/gpt-7-nova", "gpt-9", "house-model"}}, problems: []string{
			`own/gpt-7-nova cannot run on claude-code: its provider serves only openai`,
			`model "gpt-9" is not available to this agent. Models: house-model, gemini-4-neon, claude-opus-5-5`,
		}},
		"secrets without a value": {req: &svcv1.CheckDefinitionRequest{Secrets: []string{"SLACK_TOKEN", "GITHUB_TOKEN", "DATABASE_URL", "SLACK_TOKEN"}}, unset: []string{"SLACK_TOKEN", "DATABASE_URL"}},
	} {
		tc.req.AgentId = e.agent
		got, err := e.client.CheckDefinition(e.ctx, tc.req)
		if err != nil || !slices.Equal(got.GetProblems(), tc.problems) || !slices.Equal(got.GetUnsetSecrets(), tc.unset) {
			t.Errorf("%s:\n got %q, %q, %v\nwant %q, %q", name, got.GetProblems(), got.GetUnsetSecrets(), err, tc.problems, tc.unset)
		}
	}
	if _, err := e.client.CheckDefinition(e.ctx, &svcv1.CheckDefinitionRequest{AgentId: ids.New("agt")}); status.Code(err) != codes.NotFound {
		t.Errorf("for no agent: %v, want not found", err)
	}
	if got, err := e.client.CheckDefinition(e.ctx, &svcv1.CheckDefinitionRequest{AgentId: e.agent, Secrets: []string{"no\x00name"}}); err == nil {
		t.Errorf("a question that the database refuses was answered with %v", got)
	}
}

func TestAgentUsage(t *testing.T) {
	e := newEnv(t)
	e.now = func() time.Time { return time.Date(2026, 12, 26, 1, 30, 0, 0, time.FixedZone("", 5*60*60)) }
	used := func(agent, minute, scope string, input int) {
		e.exec(`INSERT INTO api_usage (minute, project_id, agent_id, session_id, provider, scope, model, mode, served_speed, report_kind, outcome,
  requests, errors, duration_ms, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, seconds, vcpu_seconds, gib_seconds)
VALUES ($1, $2, $3, 'ses_1', 'corp', $4, 'claude-opus-5-5', '', '', '', '', 1, 0, 0, $5, 2, 3, 4, 0, 0, 0)`, minute, e.project, agent, scope, input)
	}
	usage := func(agent string) (*linkv1.AgentUsage, error) {
		return e.client.GetAgentUsage(e.ctx, &svcv1.GetAgentUsageRequest{AgentId: agent})
	}
	none := &linkv1.AgentUsage{Today: &corev1.Usage{}, Month: &corev1.Usage{}}
	if got, err := usage(e.agent); err != nil || !proto.Equal(got, none) {
		t.Fatalf("before the first call = %v, %v; want %v", got, err, none)
	}
	used(e.agent, "2026-11-30T23:59:00Z", "deployment", 1)
	used(e.agent, "2026-12-01T00:00:00Z", "deployment", 10)
	used(e.agent, "2026-12-24T23:59:00Z", "project", 100)
	used(e.agent, "2026-12-25T00:00:00Z", "deployment", 1000)
	used(e.agent, "2026-12-25T20:29:00Z", "project", 10000)
	used(ids.New("agt"), "2026-12-25T20:29:00Z", "deployment", 100000)
	want := &linkv1.AgentUsage{
		Today: &corev1.Usage{InputTokens: 11000, OutputTokens: 4, CacheReadTokens: 6, CacheWriteTokens: 8},
		Month: &corev1.Usage{InputTokens: 11110, OutputTokens: 8, CacheReadTokens: 12, CacheWriteTokens: 16},
	}
	if got, err := usage(e.agent); err != nil || !proto.Equal(got, want) {
		t.Fatalf("on 25 December, UTC = %v, %v; want %v", got, err, want)
	}
	if got, err := usage(ids.New("agt")); status.Code(err) != codes.NotFound {
		t.Errorf("of no agent: %v, %v; want not found", got, err)
	}
}

func TestAuthorizeClientToken(t *testing.T) {
	e := newEnv(t)
	name := "ada"
	claims := signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: e.project, Project: e.project, IssuedAt: time.Now().Unix(),
		ExpiresAt: time.Now().Add(time.Hour).Unix(), TokenID: ids.New("tok"), Agents: []string{e.agent}, Session: ids.New("ses"),
		Author: signedtoken.Author{ID: "usr_1", Name: &name}, Grants: []string{"sessions:send", "usage:read"}}
	tok, err := tokenKeys(t, tokenKey).Sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	const read, send, manage = "paddock.public.v1.Sessions.GetSession", "paddock.public.v1.Messages.Send", "paddock.public.v1.Sessions.DeleteSession"
	own := &svcv1.AuthorizeRequest{AgentId: e.agent, SessionId: claims.Session}
	resp, refused := e.authorize(send, tok, own)
	if resp.GetProjectId() != e.project || resp.GetToken().GetSessionId() != claims.Session || resp.GetToken().GetExpiresAt() != claims.ExpiresAt ||
		!proto.Equal(resp.GetActor(), &corev1.Actor{Kind: "user", Id: proto.String("usr_1"), Name: &name}) {
		t.Fatalf("Authorize = %v, %v", resp, refused)
	}
	another := &svcv1.AuthorizeRequest{AgentId: e.agent, SessionId: ids.New("ses")}
	for _, c := range []struct {
		route  string
		target *svcv1.AuthorizeRequest
		status int
	}{
		{read, own, 0}, {read, another, 404}, {send, another, 403}, {manage, own, 403},
		{createSession, &svcv1.AuthorizeRequest{AgentId: e.agent}, 403}, {agentSessions, &svcv1.AuthorizeRequest{AgentId: e.agent}, 0},
	} {
		if _, refused := e.authorize(c.route, tok, c.target); refused.Status != c.status {
			t.Errorf("%s on %v: %v, want %d", c.route, c.target, refused, c.status)
		}
	}
	onAgent := &svcv1.AuthorizeRequest{AgentId: e.agent}
	expired := claims
	expired.ExpiresAt = time.Now().Add(-time.Second).Unix()
	late, _ := tokenKeys(t, tokenKey).Sign(expired)
	machine, _ := tokenKeys(t, tokenKey).Issue(signedtoken.AudienceGateway, e.agent, e.project, time.Now(), time.Now().Add(time.Hour))
	_, otherKey, _ := ed25519.GenerateKey(nil)
	forged, _ := tokenKeys(t, otherKey).Sign(claims)
	project, _ := tokenKeys(t, tokenKey).Sign(signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: e.project, Project: e.project,
		IssuedAt: time.Now().Unix(), ExpiresAt: time.Now().Add(time.Hour).Unix(), TokenID: ids.New("tok"), Author: signedtoken.Author{ID: "usr_1"}})
	for name, c := range map[string]struct{ token, reason string }{
		"expired":                          {late, "expired"},
		"another audience":                 {machine, "malformed"},
		"another key":                      {forged, "malformed"},
		"no agents and no session":         {project, "malformed"},
		"another prefix, for the plugin":   {"pdk_st_" + strings.TrimPrefix(tok, signedtoken.Prefix), ""},
		"without a prefix, for the plugin": {strings.TrimPrefix(tok, signedtoken.Prefix), ""},
	} {
		if _, refused := e.authorize(agentSessions, c.token, onAgent); refused.Status != 401 || refused.Reason != c.reason {
			t.Errorf("%s: %v, want unauthenticated %q", name, refused, c.reason)
		}
	}
	gone := ids.New("agt")
	e.agentRow(gone, "deleted")
	other := claims
	other.Agents = []string{gone}
	elsewhere := claims
	elsewhere.Project = ids.New("prj")
	for name, tc := range map[string]struct {
		claims signedtoken.Claims
		agent  string
	}{
		"a deleted agent":           {other, gone},
		"an agent it does not hold": {claims, gone},
		"another project's agent":   {elsewhere, e.agent},
	} {
		token, _ := tokenKeys(t, tokenKey).Sign(tc.claims)
		if _, refused := e.authorize(agentSessions, token, &svcv1.AuthorizeRequest{AgentId: tc.agent}); refused.Status != 404 {
			t.Errorf("%s: %v", name, refused)
		}
	}
	for _, r := range []*svcv1.AuthorizeRequest{{ProjectId: e.project}, {ProjectId: e.project, AgentIds: []string{e.agent}}, {ProjectId: ids.New("prj")}} {
		if _, refused := e.authorize(listSessions, tok, r); refused.Status != 403 || !strings.Contains(refused.Message, "does not reach a project") {
			t.Errorf("a client token on a project: %v", refused)
		}
	}
	runtimeKeys := tokenKeys(t, otherKey)
	for _, aud := range []string{signedtoken.AudienceGateway, signedtoken.AudienceModels, signedtoken.AudienceSandbox} {
		cred, _ := runtimeKeys.Issue(aud, e.agent, e.project, time.Now(), time.Now().Add(signedtoken.Lifetime(aud)))
		if _, refused := e.authorize(agentSessions, cred, onAgent); refused.Status != 401 {
			t.Errorf("the runtime's %s credential: %v", aud, refused)
		}
	}
}

func TestAgentTokenKeyRotation(t *testing.T) {
	e := newEnv(t)
	claims := signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: e.project, Project: e.project, Agents: []string{e.agent}, IssuedAt: time.Now().Unix(),
		ExpiresAt: time.Now().Add(time.Hour).Unix(), TokenID: ids.New("tok"), Author: signedtoken.Author{ID: "usr_1"}}
	old, err := tokenKeys(t, tokenKey).Sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	newer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{10}, ed25519.SeedSize))
	both := tokenKeys(t, newer, tokenKey)
	if _, err := authn.ClientToken(both.Verifier, old, time.Now()); err != nil {
		t.Fatalf("a token of the previous key while both are held: %v", err)
	}
	minted, _, err := access.Mint(both, time.Now(), access.TokenRequest{ProjectID: e.project, AgentIDs: claims.Agents, Author: claims.Author, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authn.ClientToken(tokenKeys(t, newer).Verifier, minted, time.Now()); err != nil {
		t.Fatalf("a minted token is not the newest key's: %v", err)
	}
	if _, err := authn.ClientToken(tokenKeys(t, newer).Verifier, old, time.Now()); err == nil ||
		err.Error() != apierror.Unauthenticated("malformed").Error() {
		t.Fatalf("a token of a removed key: %v", err)
	}
}

func TestAFailureIsInternalOnlyWhereThePublicAPIAnswers(t *testing.T) {
	e := newEnv(t)
	ask := &svcv1.AuthorizeRequest{Route: "paddock.public.v1.Agents.WatchAgent", Authorization: "Bearer " + testCredential, AgentId: e.agent}
	if may, err := e.client.Authorize(e.ctx, ask); err != nil || may.GetProjectId() != e.project {
		t.Fatalf("Authorize = %v, %v", may, err)
	}
	e.db.Close()
	_, asked := e.client.Authorize(e.ctx, ask)
	_, read := e.client.GetAgent(e.ctx, &svcv1.GetAgentRequest{AgentId: e.agent})
	for what, err := range map[string]error{"Authorize": asked, "GetAgent": read} {
		if got, ok := apierror.Of(err); !ok || got.Status != 500 || got.Code != "internal" {
			t.Errorf("%s without a database = %v", what, err)
		}
	}
	if _, err := e.client.GetSandboxSecrets(e.ctx, &svcv1.GetSandboxSecretsRequest{AgentId: e.agent}); status.Code(err) != codes.Unavailable {
		t.Errorf("GetSandboxSecrets without a database = %v", err)
	}
}

func TestSandboxProvider(t *testing.T) {
	e := newEnv(t)
	config := `{"apiKey":"e2b_test","template":"paddock-base"}`
	id := ids.New("sbp")
	sealed, err := sandboxproviders.Seal(secretKey, e.project, id, config)
	if err == nil {
		err = sandboxproviders.Providers.Add(e.ctx, e.db, e.project, id, &publicv1.SandboxProvider{Id: id, Name: "test", Kind: "e2b", Config: &publicv1.SandboxProvider_E2B{E2B: &publicv1.E2BProviderConfig{}}}, sealed)
	}
	if err != nil {
		t.Fatal(err)
	}
	on := ids.New("agt")
	e.agentRow(on, "active")
	e.exec(`UPDATE api_agent_registry SET sandbox_provider = $1 WHERE id = $2`, id, on)
	e.gateway.states[on] = &svcv1.AgentState{}
	img, err := e.client.GetAgentSandboxSpec(e.ctx, &svcv1.GetAgentSandboxSpecRequest{AgentId: on})
	if err != nil || img.GetSandboxProvider() != id {
		t.Fatalf("GetAgentSandboxSpec = %v, %v, want the instance %s", img, err, id)
	}

	got, err := e.client.GetSandboxProvider(e.ctx, &svcv1.GetSandboxProviderRequest{Id: id})
	if err != nil || got.GetKind() != "e2b" || got.GetConfig() != config {
		t.Fatalf("GetSandboxProvider = %v, %v", got, err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, time.Minute)
	defer cancel()
	if _, err := e.client.GetSandboxProvider(ctx, &svcv1.GetSandboxProviderRequest{Id: ids.New("sbp")}); status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown instance: %v", err)
	}
	if _, err := e.client.GetSandboxProvider(ctx, &svcv1.GetSandboxProviderRequest{Id: "builtin"}); status.Code(err) != codes.NotFound {
		t.Fatalf("builtin: %v", err)
	}

	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM api_things WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	answered := make(chan error, 1)
	go func() {
		_, err := e.client.GetSandboxProvider(e.ctx, &svcv1.GetSandboxProviderRequest{Id: id})
		answered <- err
	}()
	select {
	case err := <-answered:
		t.Fatalf("GetSandboxProvider answered while the instance's row was locked: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := tx.Exec(e.ctx, `DELETE FROM api_things WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-answered; status.Code(err) != codes.NotFound {
		t.Fatalf("GetSandboxProvider after the instance was deleted: %v", err)
	}
}

func TestAllowUse(t *testing.T) {
	e := newEnv(t)
	var seen []authz.Request
	e.policy.set(func(r authz.Request) (bool, error) {
		seen = append(seen, r)
		return r.Details["provider"] != "mine", nil
	})
	e.policy.reason = "  " + strings.Repeat("x", 600) + "  "
	models := map[string]string{"provider": "corp", "scope": "deployment", "model": "claude-opus-5-5", "mode": ""}
	resp, err := e.client.AllowUse(e.ctx, &svcv1.AllowUseRequest{Action: "models.use", AgentId: e.agent, Details: models})
	if err != nil || !resp.GetAllowed() || resp.GetReason() != "" {
		t.Fatalf("models.use = %v, %v", resp, err)
	}
	if len(seen) != 1 || seen[0].Action != authz.ModelsUse || seen[0].Identity != (authz.Identity{}) ||
		seen[0].Project != e.project || seen[0].Agent != e.agent || !reflect.DeepEqual(seen[0].Details, models) {
		t.Fatalf("the plugin was asked %+v", seen)
	}
	run := map[string]string{"provider": "mine", "scope": "deployment", "vcpus": "2", "memoryGiB": "4"}
	resp, err = e.client.AllowUse(e.ctx, &svcv1.AllowUseRequest{Action: "sandboxes.run", AgentId: e.agent, Details: run})
	if err != nil || resp.GetAllowed() || resp.GetReason() != strings.Repeat("x", 500) {
		t.Fatalf("a refused sandboxes.run = %v, %v", resp, err)
	}
	e.policy.set(func(authz.Request) (bool, error) { return false, errors.New("plugin store down") })
	if _, err := e.client.AllowUse(e.ctx, &svcv1.AllowUseRequest{Action: "sandboxes.run", AgentId: e.agent, Details: run}); status.Code(err) != codes.Unavailable {
		t.Fatalf("a plugin error = %v; want UNAVAILABLE, which the caller allows without keeping", err)
	}
	if _, err := e.client.AllowUse(e.ctx, &svcv1.AllowUseRequest{Action: "agents.read", AgentId: e.agent}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("another action = %v", err)
	}
	if _, err := e.client.AllowUse(e.ctx, &svcv1.AllowUseRequest{Action: "models.use", AgentId: ids.New("agt")}); status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown agent = %v", err)
	}
	e.policy.set(nil)
	if resp, err := e.client.AllowUse(e.ctx, &svcv1.AllowUseRequest{Action: "models.use", AgentId: e.agent, Details: models}); err != nil || !resp.GetAllowed() {
		t.Fatalf("the default plugin = %v, %v", resp, err)
	}
}
