// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wenfengwang/paddock/internal/agentdir"
	apiservice "github.com/wenfengwang/paddock/internal/apisvc/service"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/modelcatalog/catalogtest"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	srvconfig "github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	platform "github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle/sandboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/providerfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	rtservice "github.com/wenfengwang/paddock/internal/runtimesvc/service"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const wait = time.Minute

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type gateway struct {
	svcv1.GatewayClient
	mu           sync.Mutex
	gate         chan struct{}
	held         chan struct{}
	refuseCreate bool
	refuseConfig bool
}

type runtimeClient struct {
	svcv1.RuntimeClient
	mu            sync.Mutex
	down, deaf    bool
	changes       map[string]int
	instanceCalls int
	instances     func() (*svcv1.GetDeploymentInstancesResponse, error)
}

func (r *runtimeClient) GetDeploymentInstances(ctx context.Context, in *svcv1.GetDeploymentInstancesRequest, opts ...grpc.CallOption) (*svcv1.GetDeploymentInstancesResponse, error) {
	r.mu.Lock()
	r.instanceCalls++
	hook := r.instances
	r.mu.Unlock()
	if hook != nil {
		return hook()
	}
	return r.RuntimeClient.GetDeploymentInstances(ctx, in, opts...)
}

func (r *runtimeClient) answerInstances(hook func() (*svcv1.GetDeploymentInstancesResponse, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.instances = hook
}

func (r *runtimeClient) instancesAsked() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.instanceCalls
}

func (r *runtimeClient) CheckSandboxProvider(ctx context.Context, in *svcv1.CheckSandboxProviderRequest, opts ...grpc.CallOption) (*svcv1.CheckSandboxProviderResponse, error) {
	r.mu.Lock()
	down := r.down
	r.mu.Unlock()
	if down {
		return nil, grpcstatus.Error(codes.Unavailable, "connection error: dial tcp runtime:9090: connect: connection refused")
	}
	return r.RuntimeClient.CheckSandboxProvider(ctx, in, opts...)
}

func (r *runtimeClient) SandboxProviderChanged(ctx context.Context, in *svcv1.SandboxProviderChangedRequest, opts ...grpc.CallOption) (*svcv1.SandboxProviderChangedResponse, error) {
	r.mu.Lock()
	r.changes[in.GetSandboxProvider()]++
	deaf := r.deaf
	r.mu.Unlock()
	if deaf {
		return nil, grpcstatus.Error(codes.Unavailable, "connection error")
	}
	return r.RuntimeClient.SandboxProviderChanged(ctx, in, opts...)
}

// toldOf counts the changes of a sandbox provider that the runtime was told of. With deaf it answers no more of them.
func (r *runtimeClient) toldOf(id string, deaf bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deaf = deaf
	return r.changes[id]
}

func (g *gateway) CreateAgent(ctx context.Context, in *svcv1.CreateAgentRequest, opts ...grpc.CallOption) (*svcv1.CreateAgentResponse, error) {
	g.mu.Lock()
	gate, held, refuse, refuseConfig := g.gate, g.held, g.refuseCreate, g.refuseConfig
	g.gate, g.held = nil, nil
	g.mu.Unlock()
	if gate != nil {
		close(held)
		<-gate
	}
	if refuse {
		return nil, grpcstatus.Error(codes.InvalidArgument, "the template is refused")
	}
	if refuseConfig && in.Config != nil {
		return nil, apierror.Invalid("config", "the changes are refused")
	}
	return g.GatewayClient.CreateAgent(ctx, in, opts...)
}

func (g *gateway) UpdateAgentConfig(ctx context.Context, in *svcv1.UpdateAgentConfigRequest, opts ...grpc.CallOption) (*svcv1.UpdateAgentConfigResponse, error) {
	g.mu.Lock()
	refuse := g.refuseConfig
	g.mu.Unlock()
	if refuse {
		return nil, grpcstatus.Error(codes.InvalidArgument, "the changes are refused")
	}
	return g.GatewayClient.UpdateAgentConfig(ctx, in, opts...)
}

func (g *gateway) refuse(create, config bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refuseCreate, g.refuseConfig = create, config
}

func (g *gateway) hold() (held <-chan struct{}, release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gate, g.held = make(chan struct{}), make(chan struct{})
	gate := g.gate
	var once sync.Once
	return g.held, func() { once.Do(func() { close(gate) }) }
}

type env struct {
	t         *testing.T
	ctx       context.Context
	db        *pgxpool.Pool
	srv       *httptest.Server
	project   string
	cred      string
	clock     *clock
	tokenKeys signedtoken.Keys
	gateway   *gateway
	rtc       *runtimeClient
	runtime   *rtlifecycle.Service
	sandboxes *sandboxfake.Fake
	api       svcv1.ApiClient
	contract  *contract
	store     *eventstore.Store
	pool      *pgxpool.Pool
	control   *control.Service
	svc       *apiservice.Service
	provider  *fakeProvider
	e2b       *e2bfake.Fake
	vendors   *providerfake.Vendors
	gw        *gwservice.Service
	credKey   signedtoken.Keys
	gwConn    *grpc.ClientConn
	plugin    *plugin

	endpointFrames atomic.Int32
}

func runtimeKeys(t *testing.T) signedtoken.Keys {
	k, err := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

const ensured = "supervisor started\nwake=0\n"

var secretKey = bytes.Repeat([]byte{7}, 32)

func newEnv(t *testing.T) *env {
	return newCatalogEnv(t, deploymentModels(t))
}

func newCatalogEnv(t *testing.T, catalog modelcatalog.Deployment) *env {
	ctx := context.Background()
	db := storetest.Open(t)
	e := &env{t: t, ctx: ctx, db: db.Pool, project: ids.New("prj"), clock: &clock{t: time.Now().UTC()},
		sandboxes: sandboxfake.New(), contract: loadContract(t),
		provider: newFakeProvider(t), credKey: runtimeKeys(t), plugin: newPlugin()}
	t.Cleanup(e.sandboxes.Close)
	keys, err := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	e.tokenKeys = keys
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	apiLis, gwLis, rtLis := bufconn.Listen(1<<20), bufconn.Listen(1<<20), bufconn.Listen(1<<20)
	apiConn, gwConn, rtConn := dial(t, apiLis), dial(t, gwLis), dial(t, rtLis)
	e.api = svcv1.NewApiClient(apiConn)
	gw, err := gwservice.New(ctx, gwservice.Deps{Pool: db.Pool, Api: e.api, Runtime: svcv1.NewRuntimeClient(rtConn),
		RuntimeKeys: e.credKey.Verifier, Now: e.clock.Now, Log: log},
		gwservice.Config{PublicURL: "https://api.example.com", DaemonRelease: &linkv1.DaemonRelease{Version: "0.1.0", Url: "https://example.com/paddockd"},
			Timings: gwservice.Timings{StorePoll: 200 * time.Millisecond, LinkHeartbeat: 20 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gw.Stop(context.Background()) })
	e.vendors = providerfake.Start(t)
	e.e2b = e.vendors.E2B
	e.e2b.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		if strings.Contains(argv[len(argv)-1], " supervise") {
			return sandbox.RunResult{Stdout: ensured}, true
		}
		return sandbox.RunResult{}, false
	}
	var vendorKey srvconfig.Secret
	vendorKey.UnmarshalText([]byte("e2b_deployment"))
	rt, err := rtservice.New(ctx, rtservice.Deps{Pool: db.Pool, Providers: e.vendors.Providers(),
		Instances: []srvconfig.SandboxProvider{{Name: "e2b", Kind: srvconfig.SandboxE2B, Default: true, IdleSleepSeconds: 900, APIKey: vendorKey,
			Domain: "e2b.app", Image: "paddock-claude-code"}},
		Gateway: svcv1.NewSandboxesClient(gwConn), Api: e.api, Keys: e.credKey, Sandboxes: e.sandboxes, Now: e.clock.Now, Log: log},
		rtservice.Config{Daemons: rtservice.Daemons{GatewayAddr: "gateway.example.com:443"}, Env: "test", Timings: rtlifecycle.Timings{FilePoll: 10 * time.Millisecond, FileWait: wait}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Stop(context.Background()) })
	mux := http.NewServeMux()
	listen(t, gwLis, func(g grpc.ServiceRegistrar) {
		gw.Register(&host.Servers{HTTP: mux, Internal: g, Daemon: g})
	})
	listen(t, rtLis, func(g grpc.ServiceRegistrar) { rt.Register(&host.Servers{Internal: g}) })
	e.gw, e.runtime, e.store, e.pool, e.control = gw, rt.Lifecycle(), gw.Store(), db.Pool, gw.Control()
	e.gwConn = gwConn
	e.gateway = &gateway{GatewayClient: svcv1.NewGatewayClient(gwConn)}

	e.rtc = &runtimeClient{RuntimeClient: svcv1.NewRuntimeClient(rtConn), changes: map[string]int{}}
	svc, err := apiservice.New(ctx, apiservice.Options{DB: db.Pool, Gateway: e.gateway, Runtime: e.rtc, Log: log,
		TokenKeys: e.tokenKeys, SecretKey: secretKey, ProviderHTTP: e.provider.srv.Client().Transport, Now: e.clock.Now, Plugin: e.plugin,
		DeploymentModels: catalog})
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	listen(t, apiLis, func(g grpc.ServiceRegistrar) {
		svc.Register(&host.Servers{HTTP: mux, Internal: g, Health: func(string, func(context.Context) error) {}})
	})
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)

	e.exec(`INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'test', now())`, e.project)
	e.cred = e.newCredential(e.project)
	return e
}

func deploymentModels(t *testing.T) modelcatalog.Deployment {
	return modelcatalog.FromFile(catalogtest.Models(t,
		modelcatalog.Provider{Name: "anthropic", Protocols: []string{"anthropic"}, Models: []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}},
		modelcatalog.Provider{Name: "openai", Protocols: []string{"openai"}, Models: []string{"gpt-5.5"}},
	))
}

func dial(t *testing.T, lis *bufconn.Listener) *grpc.ClientConn {
	cc, err := grpc.NewClient("passthrough:///svc",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

func listen(t *testing.T, lis *bufconn.Listener, register func(grpc.ServiceRegistrar)) {
	g := platform.NewGRPCServer(slog.New(slog.DiscardHandler))
	register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx, q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *env) newProject() string {
	e.t.Helper()
	project := ids.New("prj")
	e.exec(`INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'other', now())`, project)
	return project
}

func (e *env) newCredential(project string) string {
	cred := "test-credential-" + ids.New("crd")
	e.plugin.add(cred, authz.Identity{ID: ids.New("idn"), Name: "ci"}, project)
	return cred
}

type call struct {
	method  string
	pattern string
	path    string
	body    any
	cred    string
	headers map[string]string
	raw     []byte
	ctype   string
}

type result struct {
	status int
	header http.Header
	body   []byte
}

func (r result) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("body %q: %v", r.body, err)
	}
	return m
}

func (r result) code(t *testing.T) string {
	t.Helper()
	e, _ := r.json(t)["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (r result) is(t *testing.T, code string) bool {
	t.Helper()
	e, _ := r.json(t)["error"].(map[string]any)
	c, _ := e["code"].(string)
	reason, _ := e["reason"].(string)
	return code == c || code == c+"("+reason+")"
}

func (e *env) do(c call) result {
	e.t.Helper()
	var body io.Reader
	switch {
	case c.raw != nil:
		body = bytes.NewReader(c.raw)
	case c.body != nil:
		b, err := json.Marshal(c.body)
		if err != nil {
			e.t.Fatal(err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(e.ctx, c.method, e.srv.URL+c.path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	cred := c.cred
	if cred == "" {
		cred = e.cred
	}
	if cred != "-" {
		req.Header.Set("Authorization", "Bearer "+cred)
	}
	if c.ctype != "" {
		req.Header.Set("Content-Type", c.ctype)
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	r := result{status: resp.StatusCode, header: resp.Header, body: b}
	if c.pattern != "" {
		e.contract.check(e.t, c.method, c.pattern, r)
	}
	return r
}

func (e *env) want(r result, status int, code string) {
	e.t.Helper()
	if r.status != status || (code != "" && !r.is(e.t, code)) {
		e.t.Fatalf("status %d %s, want %d %s", r.status, r.body, status, code)
	}
}

func bundle(t *testing.T, yaml string, files map[string]string) []byte {
	t.Helper()
	tree := map[string][]byte{agentdir.FileName: []byte(yaml)}
	for name, content := range files {
		tree[name] = []byte(content)
	}
	b, err := agentdir.Pack(agentdir.Map(tree))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func upload(t *testing.T, bundle []byte, message ...string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("bundle", "bundle.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(bundle)
	for _, m := range message {
		mw.WriteField("message", m)
	}
	mw.Close()
	return buf.Bytes(), mw.FormDataContentType()
}

func (e *env) createVersion(name string, b []byte, message ...string) result {
	e.t.Helper()
	raw, ctype := upload(e.t, b, message...)
	return e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/templates/{name}/versions", path: "/v1/projects/" + e.project + "/templates/" + name + "/versions", raw: raw, ctype: ctype})
}

func (e *env) createAgent(body map[string]any) map[string]any {
	e.t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	r := e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/agents", path: "/v1/projects/" + e.project + "/agents", body: body})
	e.want(r, 200, "")
	return r.json(e.t)
}

func (e *env) agent(agentID string) map[string]any {
	e.t.Helper()
	r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}", path: "/v1/agents/" + agentID})
	e.want(r, 200, "")
	return r.json(e.t)
}

func (e *env) config(agentID string) map[string]any {
	e.t.Helper()
	r := e.do(call{method: "GET", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + agentID + "/config"})
	e.want(r, 200, "")
	return r.json(e.t)
}

func (e *env) commit(agentID, message string, files map[string]any) result {
	e.t.Helper()
	return e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/commits", path: "/v1/agents/" + agentID + "/commits",
		body: map[string]any{"message": message, "files": files}})
}

func (e *env) token(agentID string, body map[string]any) string {
	e.t.Helper()
	r := e.do(e.mint(agentID, body))
	e.want(r, 200, "")
	return r.json(e.t)["token"].(string)
}

func (e *env) mint(agentID string, body map[string]any) call {
	b := maps.Clone(body)
	if b == nil {
		b = map[string]any{}
	}
	if _, ok := b["session"]; !ok && agentID != "" {
		b["agents"] = []string{agentID}
	}
	return call{method: "POST", pattern: "/v1/projects/{projectId}/tokens", path: "/v1/projects/" + e.project + "/tokens", body: b}
}

func waitFor(t *testing.T, desc string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
