// SPDX-License-Identifier: AGPL-3.0-only

package lifecycletest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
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

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/instabox/instaboxfake"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
	rtservice "github.com/wenfengwang/paddock/internal/runtimesvc/service"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const wait = time.Minute

type apiFake struct {
	svcv1.ApiClient
	secrets *secretsFake
}

type secretsFake struct {
	mu   sync.Mutex
	list []*svcv1.SandboxSecret
}

func (f *secretsFake) set(list ...*svcv1.SandboxSecret) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list = list
}

func (apiFake) GetAgentSandboxSpec(context.Context, *svcv1.GetAgentSandboxSpecRequest, ...grpc.CallOption) (*svcv1.GetAgentSandboxSpecResponse, error) {
	return &svcv1.GetAgentSandboxSpecResponse{ProjectId: "prj_1", SandboxProvider: "e2b"}, nil
}

func (apiFake) GetSandboxProvider(context.Context, *svcv1.GetSandboxProviderRequest, ...grpc.CallOption) (*svcv1.GetSandboxProviderResponse, error) {
	return nil, status.Error(codes.NotFound, "no such sandbox provider")
}

func (a apiFake) GetSandboxSecrets(context.Context, *svcv1.GetSandboxSecretsRequest, ...grpc.CallOption) (*svcv1.GetSandboxSecretsResponse, error) {
	if a.secrets == nil {
		return &svcv1.GetSandboxSecretsResponse{}, nil
	}
	a.secrets.mu.Lock()
	defer a.secrets.mu.Unlock()
	return &svcv1.GetSandboxSecretsResponse{Secrets: a.secrets.list}, nil
}

func (apiFake) AllowUse(context.Context, *svcv1.AllowUseRequest, ...grpc.CallOption) (*svcv1.AllowUseResponse, error) {
	return &svcv1.AllowUseResponse{Allowed: true}, nil
}

func (apiFake) GetModelEndpoint(context.Context, *svcv1.GetModelEndpointRequest, ...grpc.CallOption) (*svcv1.GetModelEndpointResponse, error) {
	return &svcv1.GetModelEndpointResponse{}, nil
}

func (apiFake) RecordSandboxRun(context.Context, *svcv1.RecordSandboxRunRequest, ...grpc.CallOption) (*svcv1.RecordSandboxRunResponse, error) {
	return &svcv1.RecordSandboxRunResponse{}, nil
}

func (apiFake) GetAgentUsage(context.Context, *svcv1.GetAgentUsageRequest, ...grpc.CallOption) (*linkv1.AgentUsage, error) {
	return &linkv1.AgentUsage{}, nil
}

type services struct {
	gw      *gwservice.Service
	rt      *rtservice.Service
	db      *storetest.DB
	gateway *grpc.ClientConn
	runtime *grpc.ClientConn
	credKey signedtoken.Keys
}

func newServices(t *testing.T, p sandbox.Provider, daemonAddrs bool, api apiFake, log *slog.Logger, now func() time.Time, timings rtlifecycle.Timings) *services {
	t.Helper()
	ctx := context.Background()
	s := &services{db: storetest.Open(t), credKey: credentialKey(t)}
	gwLis, rtLis := bufconn.Listen(1<<20), bufconn.Listen(1<<20)
	s.gateway, s.runtime = dial(t, gwLis), dial(t, rtLis)
	var err error
	s.gw, err = gwservice.New(ctx, gwservice.Deps{Pool: s.db.Pool, Api: apiFake{}, Runtime: svcv1.NewRuntimeClient(s.runtime),
		RuntimeKeys: s.credKey.Verifier,
		Now:         now, Log: log}, gwservice.Config{DaemonRelease: &linkv1.DaemonRelease{Version: "0.1.0"}, Timings: gwservice.Timings{StorePoll: 200 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.gw.Stop(context.Background()) })
	cfg := rtservice.Config{Env: "test", Timings: timings}
	if daemonAddrs {
		cfg.Daemons = rtservice.Daemons{GatewayAddr: "gateway.example.com:443", ModelEndpoint: "https://models.example.com"}
	}
	providers := rtservice.NewProviders(rtservice.Daemons{}, nil)
	providers.Local = p
	s.rt, err = rtservice.New(ctx, rtservice.Deps{Pool: s.db.Pool, Providers: providers,
		Instances: []config.SandboxProvider{{Name: "e2b", Kind: config.SandboxLocal, IdleSleepSeconds: 600}},
		Gateway:   svcv1.NewSandboxesClient(s.gateway), Api: api, Keys: s.credKey, Now: now, Log: log}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.rt.Stop(context.Background()) })
	listen(t, gwLis, func(g grpc.ServiceRegistrar) {
		s.gw.Register(&host.Servers{HTTP: http.NewServeMux(), Internal: g, Daemon: g})
	})
	listen(t, rtLis, func(g grpc.ServiceRegistrar) { s.rt.Register(&host.Servers{Internal: g}) })
	return s
}

func listen(t *testing.T, lis *bufconn.Listener, register func(grpc.ServiceRegistrar)) {
	g := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
}

func dial(t *testing.T, lis *bufconn.Listener) *grpc.ClientConn {
	cc, err := grpc.NewClient("passthrough:///svc", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

const ensured = "supervisor started\nwake=0\n"

// provider is one sandbox provider against its fake; gateCreate, when the
// fake allows it, makes its next sandbox creation wait for the returned
// release, after signalling entered.
type provider struct {
	p           sandbox.Provider
	daemonAddrs bool
	gateCreate  func(entered chan<- struct{}) (release func())
}

func e2bProvider(t *testing.T) provider {
	f := e2bfake.New()
	t.Cleanup(f.Close)
	f.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		if strings.Contains(argv[len(argv)-1], " supervise") {
			return sandbox.RunResult{Stdout: ensured}, true
		}
		return sandbox.RunResult{}, false
	}
	return provider{p: f.Provider(), daemonAddrs: true, gateCreate: func(entered chan<- struct{}) func() {
		gate := make(chan struct{})
		f.Fail = func(op, id string) error {
			if op == "create" {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-gate
			}
			return nil
		}
		var once sync.Once
		release := func() { once.Do(func() { close(gate) }) }
		// A failed test must not leave the wake waiting.
		t.Cleanup(release)
		return release
	}}
}

func instaboxProvider(t *testing.T) provider {
	f := instaboxfake.New()
	t.Cleanup(f.Close)
	f.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		if strings.Contains(argv[len(argv)-1], " supervise") {
			return sandbox.RunResult{Stdout: ensured}, true
		}
		return sandbox.RunResult{}, false
	}
	return provider{p: f.Provider()}
}

func localProvider(t *testing.T) provider {
	dir := t.TempDir()
	script := filepath.Join(dir, "paddockd")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n[ \"$1\" = supervise ] && echo wake=0\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := local.New(local.Config{Home: filepath.Join(dir, "home"), Daemon: script, PathDirs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	return provider{p: p}
}

var user = control.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}

func ptr[T any](v T) *T { return &v }

// TestDeletedAgentPurgedOnceNoOperationRuns is the deletion of 263
// section 3.6: the delete returns at once, and the runtime purges the
// agent's log once no operation of the agent runs, an in-flight wake's
// create included, then deletes every sandbox of the agent.
func TestDeletedAgentPurgedOnceNoOperationRuns(t *testing.T) {
	for name, mk := range map[string]func(*testing.T) provider{"e2b": e2bProvider, "instabox": instaboxProvider, "local": localProvider} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pv := mk(t)
			svcs := newServices(t, pv.p, pv.daemonAddrs, apiFake{}, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, rtlifecycle.Timings{FilePoll: 10 * time.Millisecond})
			db, store, ctl, rt := svcs.db, svcs.gw.Store(), svcs.gw.Control(), svcs.rt.Lifecycle()
			metadata := func(agent string) map[string]string {
				return map[string]string{"paddock_agent_id": agent, "paddock_env": "test"}
			}
			create := func() string {
				agent := ids.New("agt")
				if _, err := ctl.CreateAgent(ctx, control.CreateAgent{AgentID: agent, EventID: ids.New("evt"),
					Commit: directorytest.Create(&linkv1.Definition{Harness: "claude-code"}), Requester: user}); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Pool.Exec(ctx, `INSERT INTO gw_receipts (scope, idem_key, fingerprint, seed, status, body, created_at)
VALUES ('prj_1/' || $1, 'K', 'f', 's', 200, '', now())`, agent); err != nil {
					t.Fatal(err)
				}
				return agent
			}
			purged := func(agent string) bool {
				_, _, err := store.Log(agent).Read(ctx, eventstore.ReadOptions{Limit: 1})
				return errors.Is(err, eventstore.ErrDeleted)
			}
			// deleted waits for the runtime to finish the delete, then
			// checks that the log is purged and no sandbox is left.
			deleted := func(agent string) {
				deadline := time.Now().Add(wait)
				for {
					r, err := rt.Record(ctx, agent)
					if err != nil {
						t.Fatal(err)
					}
					if r == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("record left: %+v", r)
					}
					time.Sleep(10 * time.Millisecond)
				}
				if !purged(agent) {
					t.Fatal("the log is not purged")
				}
				found, err := pv.p.List(ctx, metadata(agent))
				if err != nil || len(found) != 0 {
					t.Fatalf("sandboxes left: %v %v", found, err)
				}
				var n int
				if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM gw_receipts WHERE scope = 'prj_1/' || $1`, agent).Scan(&n); err != nil || n != 0 {
					t.Fatalf("%d receipts left after the purge: %v", n, err)
				}
			}
			// deleteSandbox deletes the agent, then hands its sandbox to
			// the runtime, which returns at once (section 3.6).
			deleteSandbox := func(agent string) {
				if _, err := ctl.DeleteAgent(ctx, agent, ids.New("evt"), user); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- rt.DeleteSandbox(ctx, agent) }()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("delete sandbox: %v", err)
					}
				case <-time.After(wait):
					t.Fatal("the delete waited")
				}
			}

			// An awake agent.
			agent := create()
			if err := rt.Wake(ctx, agent, "file", ""); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(wait)
			for {
				r, err := rt.Record(ctx, agent)
				if err != nil {
					t.Fatal(err)
				}
				if r != nil && r.State == rtlifecycle.Awake && r.Op == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("not awake: %+v", r)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if found, err := pv.p.List(ctx, metadata(agent)); err != nil || len(found) != 1 {
				t.Fatalf("sandboxes %v %v", found, err)
			}
			deleteSandbox(agent)
			deleted(agent)

			// An agent deleted while its first wake is creating its sandbox.
			if pv.gateCreate == nil {
				return
			}
			agent = create()
			entered := make(chan struct{}, 1)
			release := pv.gateCreate(entered)
			if err := rt.Wake(ctx, agent, "file", ""); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(wait):
				t.Fatal("the wake did not create a sandbox")
			}
			deleteSandbox(agent)
			time.Sleep(300 * time.Millisecond)
			if purged(agent) {
				t.Fatal("the log is purged while the wake creating a sandbox runs")
			}
			release()
			deleted(agent)
		})
	}
}
