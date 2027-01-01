// SPDX-License-Identifier: AGPL-3.0-only

package service_test

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/service"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

type api struct{ svcv1.UnimplementedApiServer }

func (a *api) GetAgentSandboxSpec(context.Context, *svcv1.GetAgentSandboxSpecRequest) (*svcv1.GetAgentSandboxSpecResponse, error) {
	return &svcv1.GetAgentSandboxSpecResponse{ProjectId: "prj_1", SandboxProvider: "e2b"}, nil
}

func (a *api) GetSandboxSecrets(context.Context, *svcv1.GetSandboxSecretsRequest) (*svcv1.GetSandboxSecretsResponse, error) {
	return &svcv1.GetSandboxSecretsResponse{}, nil
}

type gateway struct {
	svcv1.SandboxesClient
	staged chan string
}

func (g gateway) StageWake(_ context.Context, in *svcv1.StageWakeRequest, _ ...grpc.CallOption) (*svcv1.StageWakeResponse, error) {
	g.staged <- in.GetEvent().GetType()
	return &svcv1.StageWakeResponse{}, nil
}

func (g gateway) SetInstanceIdleSleep(context.Context, *svcv1.SetInstanceIdleSleepRequest, ...grpc.CallOption) (*svcv1.SetInstanceIdleSleepResponse, error) {
	return &svcv1.SetInstanceIdleSleepResponse{}, nil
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

func key(t *testing.T) signedtoken.Keys {
	enc, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := signedtoken.ParseKeys(enc)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestLoopStartsADueWake(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := e2bfake.New()
	t.Cleanup(f.Close)
	f.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		return sandbox.RunResult{Stdout: "supervisor started\nwake=0\n"}, strings.Contains(argv[len(argv)-1], " supervise")
	}
	apiConn := serve(t, func(g grpc.ServiceRegistrar) { svcv1.RegisterApiServer(g, &api{}) })
	gw := gateway{staged: make(chan string, 1)}
	providers := service.NewProviders(service.Daemons{}, nil)
	providers.Local = f.Provider()
	rt, err := service.New(ctx, service.Deps{Pool: pool, Providers: providers, Instances: []config.SandboxProvider{{Name: "e2b", Kind: config.SandboxLocal}},
		Gateway: gw, Api: svcv1.NewApiClient(apiConn), Keys: key(t)},
		service.Config{Daemons: service.Daemons{GatewayAddr: "gateway.example.com:443"}, Env: "test", Tick: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO runtime_sandboxes (agent_id, record, due_at) VALUES ('agt_1', '{"wake": {"trigger": "message"}}', now())`); err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Stop(context.Background()) })
	select {
	case typ := <-gw.staged:
		if typ != "agent.sandbox.woke" || len(f.Boxes()) != 1 {
			t.Fatalf("staged %s with sandboxes %v", typ, f.Boxes())
		}
	case <-time.After(time.Minute):
		t.Fatal("the loop did not run the due wake")
	}
}
