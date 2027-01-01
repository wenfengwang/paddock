// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/sandboxproviders"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

var forkSecretKey = bytes.Repeat([]byte{7}, 32)

type forkRuntime struct {
	svcv1.RuntimeClient
	mu        sync.Mutex
	records   map[string]string
	fork      func(ctx context.Context, in *svcv1.ForkAgentRequest) (record bool, err error)
	lookupErr error
	forks     []*svcv1.ForkAgentRequest
	state     string
}

func (f *forkRuntime) GetDeploymentInstances(context.Context, *svcv1.GetDeploymentInstancesRequest, ...grpc.CallOption) (*svcv1.GetDeploymentInstancesResponse, error) {
	return &svcv1.GetDeploymentInstancesResponse{Instances: []*svcv1.DeploymentInstance{{Name: "e2b", Kind: "e2b", Default: true, IdleSleepSeconds: 900}}}, nil
}

func (f *forkRuntime) ForkAgent(ctx context.Context, in *svcv1.ForkAgentRequest, _ ...grpc.CallOption) (*svcv1.ForkAgentResponse, error) {
	f.mu.Lock()
	f.forks = append(f.forks, in)
	hook := f.fork
	f.mu.Unlock()
	record, err := true, error(nil)
	if hook != nil {
		record, err = hook(ctx, in)
	}
	if record {
		f.mu.Lock()
		if token, ok := f.records[in.GetAgentId()]; ok && token != in.GetClaimToken() {
			f.mu.Unlock()
			return nil, status.Error(codes.InvalidArgument, "another claim")
		}
		f.records[in.GetAgentId()] = in.GetClaimToken()
		f.mu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	return &svcv1.ForkAgentResponse{}, nil
}

func (f *forkRuntime) GetSandboxStates(_ context.Context, in *svcv1.GetSandboxStatesRequest, _ ...grpc.CallOption) (*svcv1.GetSandboxStatesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	out := &svcv1.GetSandboxStatesResponse{States: map[string]string{}, Providers: map[string]string{}}
	for _, id := range in.GetAgentIds() {
		if _, ok := f.records[id]; ok {
			out.States[id] = "sleeping"
			if f.state != "" {
				out.States[id] = f.state
			}
			out.Providers[id] = ""
		}
	}
	return out, nil
}

func (f *forkRuntime) DeleteSandbox(_ context.Context, in *svcv1.DeleteSandboxRequest, _ ...grpc.CallOption) (*svcv1.DeleteSandboxResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.records, in.GetAgentId())
	return &svcv1.DeleteSandboxResponse{}, nil
}

func (f *forkRuntime) GetProviderSandboxes(context.Context, *svcv1.GetProviderSandboxesRequest, ...grpc.CallOption) (*svcv1.GetProviderSandboxesResponse, error) {
	return &svcv1.GetProviderSandboxesResponse{}, nil
}

func (f *forkRuntime) set(hook func(ctx context.Context, in *svcv1.ForkAgentRequest) (bool, error), lookupErr error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fork, f.lookupErr = hook, lookupErr
}

func (f *forkRuntime) calls() []*svcv1.ForkAgentRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*svcv1.ForkAgentRequest(nil), f.forks...)
}

type forkGateway struct {
	svcv1.GatewayClient
	rt      *forkRuntime
	mu      sync.Mutex
	fail    int
	agents  map[string]bool
	refuse  error
	created []*svcv1.CreateAgentRequest
	deleted []*svcv1.DeleteAgentRequest
}

func (g *forkGateway) CreateAgent(_ context.Context, in *svcv1.CreateAgentRequest, _ ...grpc.CallOption) (*svcv1.CreateAgentResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.created = append(g.created, in)
	if g.refuse != nil {
		return nil, g.refuse
	}
	g.agents[in.GetAgentId()] = true
	return &svcv1.CreateAgentResponse{}, nil
}

func (g *forkGateway) DeleteAgent(_ context.Context, in *svcv1.DeleteAgentRequest, _ ...grpc.CallOption) (*svcv1.DeleteAgentResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deleted = append(g.deleted, in)
	if g.refuse != nil {
		return nil, g.refuse
	}
	if !g.agents[in.GetAgentId()] {
		return nil, status.Error(codes.NotFound, "no agent")
	}
	delete(g.agents, in.GetAgentId())
	return &svcv1.DeleteAgentResponse{}, nil
}

func (g *forkGateway) answer(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refuse = err
}

func (g *forkGateway) GetAgentStates(ctx context.Context, in *svcv1.GetAgentStatesRequest, _ ...grpc.CallOption) (*svcv1.GetAgentStatesResponse, error) {
	g.mu.Lock()
	if g.fail > 0 {
		g.fail--
		g.mu.Unlock()
		return nil, status.Error(codes.Unavailable, "the gateway is restarting")
	}
	g.mu.Unlock()
	sandboxes, err := g.rt.GetSandboxStates(ctx, &svcv1.GetSandboxStatesRequest{AgentIds: in.GetAgentIds()})
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := &svcv1.GetAgentStatesResponse{States: map[string]*svcv1.AgentState{}}
	for _, id := range in.GetAgentIds() {
		switch {
		case g.agents[id]:
			out.States[id] = &svcv1.AgentState{Sandbox: "awake"}
		case sandboxes.GetStates()[id] != "":
			out.States[id] = &svcv1.AgentState{Sandbox: sandboxes.GetStates()[id]}
		}
	}
	return out, nil
}

type forkPlugin struct {
	mu    sync.Mutex
	allow func(authz.Request) bool
}

func (p *forkPlugin) Authenticate(_ context.Context, cred string) (authz.Identity, error) {
	if cred != "fork-credential" {
		return authz.Identity{}, authz.ErrUnauthenticated
	}
	return authz.Identity{ID: "idn_fork", Name: "ci"}, nil
}

func (p *forkPlugin) Allow(_ context.Context, r authz.Request) (bool, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.allow == nil {
		return true, "", nil
	}
	return p.allow(r), "", nil
}

func (p *forkPlugin) Projects(context.Context, authz.Identity) (authz.Projects, error) {
	return authz.Projects{All: true}, nil
}

type forkEnv struct {
	t       *testing.T
	ctx     context.Context
	db      *pgxpool.Pool
	srv     *httptest.Server
	api     *Service
	rt      *forkRuntime
	gw      *forkGateway
	plugin  *forkPlugin
	clock   *stepClock
	log     *syncBuffer
	keys    signedtoken.Keys
	project string
	source  string
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.b.Reset()
	return b.b.String()
}

func newForkEnv(t *testing.T) *forkEnv {
	ctx, pool := context.Background(), apiDB(t)
	keys, err := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	rt := &forkRuntime{records: map[string]string{}}
	e := &forkEnv{t: t, ctx: ctx, db: pool, rt: rt, plugin: &forkPlugin{}, clock: &stepClock{t: time.Now()}, log: &syncBuffer{}, keys: keys, project: ids.New("prj"), source: ids.New("agt")}
	e.gw = &forkGateway{rt: rt, agents: map[string]bool{e.source: true}}
	e.api = New(Options{DB: pool, Gateway: e.gw, Runtime: rt, TokenKeys: keys, SecretKey: forkSecretKey,
		Plugin: e.plugin, Now: e.clock.Now, Log: slog.New(slog.NewTextHandler(e.log, nil))})
	e.srv = httptest.NewServer(e.api.Routes())
	t.Cleanup(e.srv.Close)
	e.exec(`INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'p', now())`, e.project)
	e.agent(e.source, "e2b")
	for name, value := range map[string]string{"GITHUB_TOKEN": "ghp_1", "NPM_TOKEN": "npm_2"} {
		sealed, err := secretbox.Seal(forkSecretKey, secretbox.AgentSecretContext(e.project, e.source, name), value)
		if err != nil {
			t.Fatal(err)
		}
		if err := AgentSecrets(e.source).Add(ctx, pool, e.project, name, &publicv1.SecretInfo{Name: name}, sealed); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *forkEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx, q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *forkEnv) agent(id, provider string) {
	e.t.Helper()
	if _, err := registry.Claim(e.ctx, e.db, registry.Agent{ID: id, ProjectID: e.project, SandboxProvider: provider, CreatedEvent: ids.New("evt"),
		CreatedAt: time.Now(), Wanted: &svcv1.CreateAgentRequest{AgentId: id}}); err != nil {
		e.t.Fatal(err)
	}
	if err := registry.Created(e.ctx, e.db, id); err != nil {
		e.t.Fatal(err)
	}
}

func (e *forkEnv) sshProvider() string {
	e.t.Helper()
	p := &publicv1.SandboxProvider{Id: ids.New("sbp"), Name: "box", Kind: "ssh", Scope: "project", Config: &publicv1.SandboxProvider_Ssh{Ssh: &publicv1.SSHProviderConfig{}}}
	sealed, err := sandboxproviders.Seal(forkSecretKey, e.project, p.Id, `{}`)
	if err == nil {
		err = sandboxproviders.Providers.Add(e.ctx, e.db, e.project, p.Id, p, sealed)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return p.Id
}

type forkResult struct {
	status int
	body   map[string]any
	raw    []byte
	header http.Header
}

func (r forkResult) reason() string {
	e, _ := r.body["error"].(map[string]any)
	s, _ := e["reason"].(string)
	return s
}

func (e *forkEnv) fork(ctx context.Context, body map[string]any, key, cred string) (forkResult, error) {
	return e.do(ctx, "POST", "/v1/agents/"+e.source+"/fork", body, key, cred)
}

func (e *forkEnv) do(ctx context.Context, method, path string, body map[string]any, key, cred string) (forkResult, error) {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			e.t.Fatal(err)
		}
	}
	return e.send(ctx, method, path, "application/json", b, key, cred)
}

func (e *forkEnv) send(ctx context.Context, method, path, contentType string, body []byte, key, cred string) (forkResult, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		return forkResult{}, err
	}
	req.Header.Set("Content-Type", contentType)
	if cred == "" {
		cred = "fork-credential"
	}
	req.Header.Set("Authorization", "Bearer "+cred)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return forkResult{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	out := forkResult{status: resp.StatusCode, header: resp.Header, raw: raw}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.body); err != nil {
			e.t.Fatalf("body %q: %v", raw, err)
		}
	}
	return out, nil
}

func (e *forkEnv) mustFork(body map[string]any, key string) forkResult {
	e.t.Helper()
	return e.must("POST", "/v1/agents/"+e.source+"/fork", body, key)
}

func (e *forkEnv) must(method, path string, body map[string]any, key string) forkResult {
	e.t.Helper()
	r, err := e.do(e.ctx, method, path, body, key, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *forkEnv) want(r forkResult, code int, reason string) {
	e.t.Helper()
	if r.status != code || r.reason() != reason {
		e.t.Fatalf("status %d %v, want %d %q", r.status, r.body, code, reason)
	}
}

func (e *forkEnv) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *forkEnv) wantNothingLeft() {
	e.t.Helper()
	if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE state = 'creating'`); n != 0 {
		e.t.Fatalf("%d agents are still being made", n)
	}
	if n := e.count(`SELECT count(*) FROM api_things WHERE kind = 'secret' AND agent_id <> $1`, e.source); n != 0 {
		e.t.Fatalf("%d secret copies left", n)
	}
	if n := e.count(`SELECT count(*) FROM api_things WHERE agent_id = $1`, e.source); n != 2 {
		e.t.Fatalf("the source has %d secrets, want 2", n)
	}
}

func (e *forkEnv) wantForked(r forkResult) string {
	e.t.Helper()
	e.want(r, 200, "")
	id, _ := r.body["id"].(string)
	sandbox, _ := r.body["sandbox"].(map[string]any)
	if !ids.Valid("agt", id) || id == e.source || sandbox["state"] != "sleeping" {
		e.t.Fatalf("fork response %v", r.body)
	}
	var state string
	if err := e.db.QueryRow(e.ctx, `SELECT state FROM api_agent_registry WHERE id = $1`, id).Scan(&state); err != nil || state != registry.Active {
		e.t.Fatalf("the new agent's registry state %q: %v", state, err)
	}
	if n := e.count(`SELECT count(*) FROM api_things WHERE agent_id = $1`, id); n != 2 {
		e.t.Fatalf("the new agent has %d secrets, want 2", n)
	}
	return id
}

func busy() error {
	st, err := status.New(codes.Unavailable, "the source is held by another operation").WithDetails(&errdetails.ErrorInfo{Reason: "busy"})
	if err != nil {
		panic(err)
	}
	return st.Err()
}

func refuse(err error) func(context.Context, *svcv1.ForkAgentRequest) (bool, error) {
	return func(context.Context, *svcv1.ForkAgentRequest) (bool, error) { return false, err }
}

func TestForkRequestAndResponse(t *testing.T) {
	e := newForkEnv(t)
	id := e.wantForked(e.mustFork(map[string]any{}, ""))
	calls := e.rt.calls()
	if len(calls) != 1 {
		t.Fatalf("%d ForkAgent calls", len(calls))
	}
	c := calls[0]
	var created string
	if err := e.db.QueryRow(e.ctx, `SELECT created_event FROM api_agent_registry WHERE id = $1`, id).Scan(&created); err != nil {
		t.Fatal(err)
	}
	if c.GetSourceAgentId() != e.source || c.GetAgentId() != id || c.GetClaimToken() != created || !ids.Valid("evt", c.GetStopEventId()) {
		t.Fatalf("ForkAgent request %v, claim token %s", c, created)
	}
}

func TestForkKeepsTheTemplate(t *testing.T) {
	e := newForkEnv(t)
	e.exec(`UPDATE api_agent_registry SET template_name = 'reviewer' WHERE id = $1`, e.source)
	id := e.wantForked(e.mustFork(map[string]any{}, ""))
	if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE id = $1 AND template_name = 'reviewer'`, id); n != 1 {
		t.Fatal("the new agent does not know its template")
	}
}

func TestForkSecretsOpenUnderTheirOwnAgent(t *testing.T) {
	e := newForkEnv(t)
	id := e.wantForked(e.mustFork(map[string]any{}, ""))
	for agent, want := range map[string]int{e.source: 2, id: 2} {
		rows, err := e.db.Query(e.ctx, `SELECT id, sealed FROM api_things WHERE project_id = $1 AND agent_id = $2`, e.project, agent)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var name string
			var sealed []byte
			if err := rows.Scan(&name, &sealed); err != nil {
				t.Fatal(err)
			}
			value, err := secretbox.Open(forkSecretKey, secretbox.AgentSecretContext(e.project, agent, name), sealed)
			if err != nil || value != map[string]string{"GITHUB_TOKEN": "ghp_1", "NPM_TOKEN": "npm_2"}[name] {
				t.Fatalf("secret %s of %s opens to %q: %v", name, agent, value, err)
			}
			other := e.source
			if agent == e.source {
				other = id
			}
			if _, err := secretbox.Open(forkSecretKey, secretbox.AgentSecretContext(e.project, other, name), sealed); err == nil {
				t.Fatalf("secret %s of %s opens under %s", name, agent, other)
			}
			n++
		}
		rows.Close()
		if n != want {
			t.Fatalf("%s has %d secrets, want %d", agent, n, want)
		}
	}
}

func TestForkSynchronousRefusalsLeaveNothing(t *testing.T) {
	e := newForkEnv(t)
	ssh := e.sshProvider()
	e.agent(ids.New("agt"), ssh)

	e.rt.set(refuse(busy()), nil)
	e.want(e.mustFork(map[string]any{}, ""), 503, "busy")
	e.wantNothingLeft()

	e.rt.set(refuse(status.Error(codes.FailedPrecondition, "the sandbox is lost")), nil)
	e.want(e.mustFork(map[string]any{}, ""), 409, "sandbox_lost")
	e.wantNothingLeft()

	e.rt.set(refuse(status.Error(codes.NotFound, "no agent")), nil)
	e.want(e.mustFork(map[string]any{}, ""), 404, "")
	e.wantNothingLeft()

	e.rt.set(nil, nil)
	e.want(e.mustFork(map[string]any{"sandboxProvider": ssh}, ""), 409, "sandbox_provider_in_use")
	e.wantNothingLeft()

	e.want(e.mustFork(map[string]any{"sandboxProvider": "sbp_none"}, ""), 400, "")
	e.wantNothingLeft()

	if n := len(e.rt.calls()); n != 3 {
		t.Fatalf("%d ForkAgent calls, want 3: the refusals before the claim never reach the runtime", n)
	}
}

func TestForkBusyIsOnlyTheMarker(t *testing.T) {
	e := newForkEnv(t)
	e.rt.set(refuse(status.Error(codes.Unavailable, "connection refused")), nil)
	e.want(e.mustFork(map[string]any{}, ""), 503, "disconnected")
	e.wantNothingLeft()

	forking, err := status.New(codes.Unavailable, "held").WithDetails(&errdetails.ErrorInfo{Reason: "other"})
	if err != nil {
		t.Fatal(err)
	}
	e.rt.set(refuse(forking.Err()), nil)
	e.want(e.mustFork(map[string]any{}, ""), 503, "disconnected")
	e.wantNothingLeft()

	e.rt.set(refuse(busy()), nil)
	e.want(e.mustFork(map[string]any{}, ""), 503, "busy")
	e.wantNothingLeft()
}

func TestForkAuthorization(t *testing.T) {
	e := newForkEnv(t)
	token, err := e.keys.Sign(signedtoken.Claims{Audience: signedtoken.AudienceAPI, Subject: "idn_fork", Project: e.project, Agents: []string{e.source},
		TokenID: ids.New("tok"), Author: signedtoken.Author{ID: "usr_1"}, IssuedAt: time.Now().Unix(), ExpiresAt: time.Now().Add(time.Hour).Unix(), Grants: slices.Sorted(maps.Keys(signedtoken.Grants))})
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.fork(e.ctx, map[string]any{}, "", token)
	if err != nil {
		t.Fatal(err)
	}
	e.want(r, 403, "")

	e.plugin.mu.Lock()
	e.plugin.allow = func(r authz.Request) bool { return r.Agent == e.source }
	e.plugin.mu.Unlock()
	e.want(e.mustFork(map[string]any{}, ""), 403, "")
	e.wantNothingLeft()
	if n := len(e.rt.calls()); n != 0 {
		t.Fatalf("%d ForkAgent calls after refusals", n)
	}
}

func TestForkRetriesReturnTheSameAgent(t *testing.T) {
	e := newForkEnv(t)
	lost := status.Error(codes.Unavailable, "transport is closing")

	e.rt.set(refuse(busy()), nil)
	e.want(e.mustFork(map[string]any{}, "k-busy"), 503, "busy")
	e.wantNothingLeft()
	e.rt.set(nil, nil)
	first := e.wantForked(e.mustFork(map[string]any{}, "k-busy"))

	e.rt.set(refuse(lost), errors.New("lookup down"))
	e.want(e.mustFork(map[string]any{}, "k-lookup"), 503, "disconnected")
	claimed := e.count(`SELECT count(*) FROM api_agent_registry WHERE state = 'creating'`)
	if claimed != 1 {
		t.Fatalf("%d creating rows after a failed lookup, want the claim kept", claimed)
	}
	e.rt.set(func(context.Context, *svcv1.ForkAgentRequest) (bool, error) { return true, lost }, nil)
	e.want(e.mustFork(map[string]any{}, "k-lookup"), 503, "disconnected")
	e.rt.set(nil, nil)
	second := e.wantForked(e.mustFork(map[string]any{}, "k-lookup"))

	e.rt.set(nil, nil)
	e.gw.mu.Lock()
	e.gw.fail = 1
	e.gw.mu.Unlock()
	e.want(e.mustFork(map[string]any{}, "k-response"), 503, "disconnected")
	third := e.wantForked(e.mustFork(map[string]any{}, "k-response"))

	replay := e.mustFork(map[string]any{}, "k-response")
	if replay.body["id"] != third {
		t.Fatalf("a replay returned %v, want %s", replay.body["id"], third)
	}
	if first == second || second == third || first == third {
		t.Fatalf("agents %s %s %s", first, second, third)
	}
	if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE id <> $1`, e.source); n != 3 {
		t.Fatalf("%d forked agents, want 3", n)
	}
	byAgent := map[string]map[string]bool{}
	for _, c := range e.rt.calls() {
		if byAgent[c.GetAgentId()] == nil {
			byAgent[c.GetAgentId()] = map[string]bool{}
		}
		byAgent[c.GetAgentId()][c.GetClaimToken()+"/"+c.GetStopEventId()] = true
	}
	for id, sent := range byAgent {
		if len(sent) != 1 {
			t.Fatalf("the retries of %s sent %d claim/stop pairs, want the same one", id, len(sent))
		}
	}
}

func TestForkAmbiguousErrorKeepsTheClaimUntilARetry(t *testing.T) {
	e := newForkEnv(t)
	var ids []string
	for i, failure := range []error{status.Error(codes.Unavailable, "transport is closing"), status.Error(codes.DeadlineExceeded, "deadline exceeded")} {
		key := fmt.Sprintf("k-ambiguous-%d", i)
		e.rt.set(func(context.Context, *svcv1.ForkAgentRequest) (bool, error) { return true, failure }, nil)
		e.want(e.mustFork(map[string]any{}, key), 503, "disconnected")
		if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE state = 'creating'`); n != 1 {
			t.Fatalf("%v: %d creating rows, want the claim kept", failure, n)
		}
		e.rt.set(nil, nil)
		ids = append(ids, e.wantForked(e.mustFork(map[string]any{}, key)))
	}
	if ids[0] == ids[1] {
		t.Fatal("two forks gave one agent")
	}
}

func TestAForkGoesOnWhenItsCallerLeaves(t *testing.T) {
	e := newForkEnv(t)
	entered, left := make(chan struct{}), make(chan struct{})
	e.rt.set(func(ctx context.Context, _ *svcv1.ForkAgentRequest) (bool, error) {
		close(entered)
		<-left
		return ctx.Err() == nil, status.FromContextError(ctx.Err()).Err()
	}, nil)
	ctx, cancel := context.WithCancel(e.ctx)
	errs := make(chan error, 1)
	go func() {
		_, err := e.fork(ctx, map[string]any{}, "", "")
		errs <- err
	}()
	<-entered
	cancel()
	if err := <-errs; err == nil {
		t.Fatal("the request finished after the client left")
	}
	close(left)
	for deadline := time.Now().Add(time.Minute); e.count(`SELECT count(*) FROM api_agent_registry WHERE state = 'active' AND id <> $1`, e.source) != 1; {
		if time.Now().After(deadline) {
			t.Fatal("the fork is not finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := e.count(`SELECT count(*) FROM api_things WHERE kind = 'secret' AND agent_id <> $1`, e.source); n != 2 {
		t.Fatalf("the new agent has %d secrets, want 2", n)
	}
}

func TestFromStatusForking(t *testing.T) {
	forking := apierror.Unavailable("forking", "the agent is being forked").GRPCStatus().Err()
	for _, mapped := range []error{fromStatus(forking, "body", "no agent"), fromWrite(forking, "body", "no agent")} {
		if e := route.AsError(mapped); e.Status != 503 || e.Reason != "forking" || !e.Retryable() {
			t.Fatalf("forking maps to %v", mapped)
		}
	}
	if e := route.AsError(fromStatus(status.Error(codes.Unavailable, "down"), "body", "no agent")); e.Reason != "disconnected" {
		t.Fatalf("a bare Unavailable maps to %v", e)
	}
}

func TestForkRetryOfAnUnconfirmedClaimKeepsIt(t *testing.T) {
	e := newForkEnv(t)
	e.rt.set(func(context.Context, *svcv1.ForkAgentRequest) (bool, error) { return true, busy() }, nil)
	e.want(e.mustFork(map[string]any{}, "k-claimed"), 503, "busy")
	if n := e.count(`SELECT count(*) FROM api_agent_registry WHERE state = 'creating'`); n != 1 {
		t.Fatalf("%d creating rows after a busy retry of a recorded claim, want the claim kept", n)
	}
	e.rt.set(nil, nil)
	id := e.wantForked(e.mustFork(map[string]any{}, "k-claimed"))
	byAgent := map[string]bool{}
	for _, c := range e.rt.calls() {
		byAgent[c.GetAgentId()] = true
	}
	if len(byAgent) != 1 || !byAgent[id] {
		t.Fatalf("the retries forked %v, want only %s", byAgent, id)
	}
}

func TestForkThatEndedLostIsReturned(t *testing.T) {
	e := newForkEnv(t)
	e.rt.set(func(context.Context, *svcv1.ForkAgentRequest) (bool, error) {
		return true, status.Error(codes.Unavailable, "transport is closing")
	}, nil)
	e.want(e.mustFork(map[string]any{}, "k-lost"), 503, "disconnected")
	e.rt.mu.Lock()
	e.rt.state = "lost"
	e.rt.mu.Unlock()
	e.rt.set(nil, nil)
	r := e.mustFork(map[string]any{}, "k-lost")
	e.want(r, 200, "")
	sandbox, _ := r.body["sandbox"].(map[string]any)
	if sandbox["state"] != "lost" {
		t.Fatalf("the response %v, want sandbox.state lost", r.body)
	}
	var state string
	if err := e.db.QueryRow(e.ctx, `SELECT state FROM api_agent_registry WHERE id = $1`, r.body["id"]).Scan(&state); err != nil || state != registry.Active {
		t.Fatalf("the registry state %q: %v", state, err)
	}
}
func TestForkBusyNamesItsWait(t *testing.T) {
	e := newForkEnv(t)
	e.rt.set(refuse(busy()), nil)
	r := e.mustFork(map[string]any{}, "")
	e.want(r, 503, "busy")
	errBody, _ := r.body["error"].(map[string]any)
	if r.header.Get("Retry-After") != "1" || errBody["retryAfterMs"] != float64(1000) {
		t.Fatalf("Retry-After %q, body %v", r.header.Get("Retry-After"), r.body)
	}
}

func TestForkRefusalWithARecordKeepsTheAgent(t *testing.T) {
	e := newForkEnv(t)
	e.rt.set(func(context.Context, *svcv1.ForkAgentRequest) (bool, error) {
		return true, status.Error(codes.FailedPrecondition, "the fork operation has ended")
	}, nil)
	e.want(e.mustFork(map[string]any{}, "k-refused"), 503, "disconnected")
	var id string
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM api_agent_registry WHERE state = 'creating'`).Scan(&id); err != nil {
		t.Fatalf("the claim is not kept: %v", err)
	}
	e.rt.mu.Lock()
	delete(e.rt.records, id)
	e.rt.mu.Unlock()
	ended, err := status.New(codes.FailedPrecondition, "the fork operation has ended").WithDetails(&errdetails.ErrorInfo{Reason: "fork_ended"})
	if err != nil {
		t.Fatal(err)
	}
	e.rt.set(refuse(ended.Err()), nil)
	e.want(e.mustFork(map[string]any{}, "k-refused"), 503, "disconnected")
	e.wantNothingLeft()
	e.rt.set(nil, nil)
	e.wantForked(e.mustFork(map[string]any{}, "k-refused"))
}

func TestForkLostSourceIsAConflict(t *testing.T) {
	e := newForkEnv(t)
	e.rt.set(refuse(status.Error(codes.FailedPrecondition, "the source is lost")), nil)
	e.want(e.mustFork(map[string]any{}, "k-lost-source"), 409, "sandbox_lost")
	e.wantNothingLeft()
}
