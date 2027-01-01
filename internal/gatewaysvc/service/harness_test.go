// SPDX-License-Identifier: AGPL-3.0-only

package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const wait = time.Minute

type api struct {
	svcv1.UnimplementedApiServer
	mu      sync.Mutex
	bundles map[string][]byte
}

func (a *api) Authorize(context.Context, *svcv1.AuthorizeRequest) (*svcv1.AuthorizeResponse, error) {
	return &svcv1.AuthorizeResponse{ProjectId: "prj_1", Actor: &corev1.Actor{Kind: "service", Id: ptr("idn_1")}}, nil
}

func (a *api) GetModelEndpoint(context.Context, *svcv1.GetModelEndpointRequest) (*svcv1.GetModelEndpointResponse, error) {
	return &svcv1.GetModelEndpointResponse{ModelEndpoints: map[string]*linkv1.ModelEndpoint{"claude-code": {}, "codex": {}}}, nil
}

func (a *api) GetAgentUsage(context.Context, *svcv1.GetAgentUsageRequest) (*linkv1.AgentUsage, error) {
	return &linkv1.AgentUsage{Today: &corev1.Usage{OutputTokens: 7}, Month: &corev1.Usage{OutputTokens: 70}}, nil
}

func (a *api) GetTemplateBundle(r *svcv1.GetTemplateBundleRequest, stream grpc.ServerStreamingServer[svcv1.TemplateBundleChunk]) error {
	a.mu.Lock()
	b, ok := a.bundles[r.GetDigest()]
	a.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "no such bundle")
	}
	return stream.Send(&svcv1.TemplateBundleChunk{Data: b})
}

type runtime struct {
	svcv1.UnimplementedRuntimeServer
	wakes   atomic.Int64
	sleeps  atomic.Int64
	awake   atomic.Pointer[string] // the agent whose sandbox is awake
	baseURL atomic.Value
	resumes atomic.Uint64
	files   atomic.Int64
}

func (r *runtime) WriteFile(in grpc.ClientStreamingServer[svcv1.WriteFileRequest, svcv1.WriteFileResponse]) error {
	r.files.Add(1)
	for {
		if _, err := in.Recv(); errors.Is(err, io.EOF) {
			return in.SendAndClose(&svcv1.WriteFileResponse{})
		} else if err != nil {
			return err
		}
	}
}

func (r *runtime) GetSandboxWelcome(context.Context, *svcv1.GetSandboxWelcomeRequest) (*svcv1.GetSandboxWelcomeResponse, error) {
	u, _ := r.baseURL.Load().(string)
	if u == "" {
		u = "https://models.example.com"
	}
	return &svcv1.GetSandboxWelcomeResponse{ModelBaseUrl: u, Resumes: r.resumes.Load()}, nil
}

func (r *runtime) Sleep(context.Context, *svcv1.SleepRequest) (*svcv1.SleepResponse, error) {
	r.sleeps.Add(1)
	return &svcv1.SleepResponse{}, nil
}

func (r *runtime) Wake(context.Context, *svcv1.WakeRequest) (*svcv1.WakeResponse, error) {
	r.wakes.Add(1)
	return &svcv1.WakeResponse{}, nil
}

func (r *runtime) GetSandboxStates(_ context.Context, in *svcv1.GetSandboxStatesRequest) (*svcv1.GetSandboxStatesResponse, error) {
	out := map[string]string{}
	for _, id := range in.GetAgentIds() {
		out[id] = "sleeping"
	}
	if awake := r.awake.Load(); awake != nil {
		out[*awake] = "awake"
	}
	return &svcv1.GetSandboxStatesResponse{States: out}, nil
}

func (r *runtime) ListAwakeSandboxes(context.Context, *svcv1.ListAwakeSandboxesRequest) (*svcv1.ListAwakeSandboxesResponse, error) {
	var out []*svcv1.AwakeSandbox
	if awake := r.awake.Load(); awake != nil {
		out = append(out, &svcv1.AwakeSandbox{AgentId: *awake, StartedAt: timestamppb.Now()})
	}
	return &svcv1.ListAwakeSandboxesResponse{Sandboxes: out}, nil
}

type env struct {
	t          *testing.T
	ctx        context.Context
	db         *storetest.DB
	api        *api
	runtime    *runtime
	gw         *service.Service
	srv        *httptest.Server
	conn       *grpc.ClientConn
	credKey    signedtoken.Keys
	offset     atomic.Int64
	daemonAddr string
}

func serve(t *testing.T, register func(grpc.ServiceRegistrar)) *grpc.ClientConn {
	lis := bufconn.Listen(1 << 20)
	g := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	cc, err := grpc.NewClient("passthrough:///svc",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

func newEnv(t *testing.T, start bool, opts ...func(*service.Config)) *env {
	ctx := context.Background()
	e := &env{t: t, ctx: ctx, db: storetest.Open(t), api: &api{bundles: map[string][]byte{}}}
	key, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if e.credKey, err = signedtoken.ParseKeys(key); err != nil {
		t.Fatal(err)
	}
	apiConn := serve(t, func(g grpc.ServiceRegistrar) { svcv1.RegisterApiServer(g, e.api) })
	e.runtime = &runtime{}
	rtConn := serve(t, func(g grpc.ServiceRegistrar) { svcv1.RegisterRuntimeServer(g, e.runtime) })
	mux := http.NewServeMux()
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	cfg := service.Config{PublicURL: e.srv.URL, DaemonRelease: &linkv1.DaemonRelease{Version: "0.1.0"},
		Timings: service.Timings{StorePoll: 100 * time.Millisecond}}
	for _, o := range opts {
		o(&cfg)
	}
	e.gw, err = service.New(ctx, service.Deps{
		Pool: e.db.Pool, Api: svcv1.NewApiClient(apiConn), Runtime: svcv1.NewRuntimeClient(rtConn),
		RuntimeKeys: e.credKey.Verifier,
		Now:         func() time.Time { return time.Now().Add(time.Duration(e.offset.Load())) },
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.conn = serve(t, func(g grpc.ServiceRegistrar) {
		e.gw.Register(&host.Servers{HTTP: mux, Internal: g, Daemon: g})
	})
	if start {
		if err := e.gw.Start(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if err := e.gw.Stop(stop); err != nil {
			t.Errorf("stop the gateway: %v", err)
		}
	})
	return e
}

const document = `name: reviewer
harness: claude-code
config:
  model: claude-sonnet-5-5
  permission_mode: bypass
`

// createAgent makes an agent from the first version of a template.
func (e *env) createAgent() string {
	e.t.Helper()
	tree := agentdir.Map(map[string][]byte{agentdir.FileName: []byte(document)})
	bundle, err := agentdir.Pack(tree)
	if err != nil {
		e.t.Fatal(err)
	}
	digest, err := agentdir.Digest(tree)
	if err != nil {
		e.t.Fatal(err)
	}
	e.api.mu.Lock()
	e.api.bundles[digest] = bundle
	e.api.mu.Unlock()
	agent := ids.New("agt")
	if _, err := svcv1.NewGatewayClient(e.conn).CreateAgent(e.ctx, &svcv1.CreateAgentRequest{AgentId: agent, EventId: ids.New("evt"),
		Requester: &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}},
		Release:   &svcv1.TemplateRelease{Name: "reviewer", Version: 1, Digest: digest, Message: "First version", CreatedAt: "2026-12-01T10:00:00.000Z"}}); err != nil {
		e.t.Fatal(err)
	}
	return agent
}

func ptr[T any](v T) *T { return &v }

func (e *env) createSession(agent string, cfg *corev1.LayerConfig) string {
	e.t.Helper()
	id := ids.New("ses")
	if _, err := e.gw.Control().CreateSession(e.ctx, control.CreateSession{AgentID: agent, SessionID: id, EventID: ids.New("evt"),
		Harness: "claude-code", Config: cfg, Requester: control.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) daemonEvent(agent, session, turn string, at time.Time, d *corev1.EventData) *corev1.Event {
	e.t.Helper()
	ev := &corev1.Event{SessionId: &session, ThreadId: ptr("main"), TurnId: &turn, Actor: &corev1.Actor{Kind: "agent"}, OccurredAt: corejson.FormatTime(at.UTC()), Data: d}
	storetest.Append(e.t, e.gw.Store().Log(agent), ev)
	return ev
}

func (e *env) events(agent string, types ...string) []*corev1.Event {
	e.t.Helper()
	evs, _, err := e.gw.Store().Log(agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1000, Filter: eventstore.Filter{Types: types}})
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

func (e *env) waitEvents(agent string, n int, types ...string) []*corev1.Event {
	e.t.Helper()
	var evs []*corev1.Event
	waitFor(e.t, types[0], func() bool {
		evs = e.events(agent, types...)
		return len(evs) >= n
	})
	return evs
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func data(t *testing.T, ev *corev1.Event) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(storetest.JSON(ev.Data)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}
