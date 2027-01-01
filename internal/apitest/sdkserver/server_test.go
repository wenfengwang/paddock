// SPDX-License-Identifier: AGPL-3.0-only

package sdkserver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wenfengwang/paddock/internal/agentdir"
	apiservice "github.com/wenfengwang/paddock/internal/apisvc/service"
	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	inboxhost "github.com/wenfengwang/paddock/internal/daemon/functions"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/modelcatalog/catalogtest"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	platform "github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/providerfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
	rtservice "github.com/wenfengwang/paddock/internal/runtimesvc/service"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

type server struct {
	t          *testing.T
	ctx        context.Context
	log        *slog.Logger
	home       string
	gateway    *grpc.ClientConn
	runtime    *rtlifecycle.Service
	credential signedtoken.Keys
	project    string

	mu      sync.Mutex
	daemons map[string]context.CancelFunc
	wg      sync.WaitGroup
}

func listen(t *testing.T, lis *bufconn.Listener, opts []grpc.ServerOption, register func(grpc.ServiceRegistrar)) {
	g := platform.NewGRPCServer(slog.New(slog.DiscardHandler), opts...)
	register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
}

func dial(t *testing.T, lis *bufconn.Listener) *grpc.ClientConn {
	cc, err := grpc.NewClient("passthrough:///svc",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(platform.MaxMessage), grpc.MaxCallSendMsgSize(platform.MaxMessage)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

func buildPaddockd(t *testing.T) string {
	_, file, _, _ := runtime.Caller(0)
	repo := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
	bin := filepath.Join(t.TempDir(), "paddockd")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/paddockd")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build paddockd: %v\n%s", err, out)
	}
	return bin
}

type gateway struct {
	svcv1.GatewayClient
	s *server
}

func (g gateway) CreateAgent(ctx context.Context, in *svcv1.CreateAgentRequest, opts ...grpc.CallOption) (*svcv1.CreateAgentResponse, error) {
	out, err := g.GatewayClient.CreateAgent(ctx, in, opts...)
	if err == nil {
		g.s.startDaemon(in.GetAgentId())
	}
	return out, err
}

type credentialed struct {
	grpc.ClientConnInterface
	token string
}

func (c credentialed) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	return c.ClientConnInterface.Invoke(signedtoken.WithBearer(ctx, c.token), method, args, reply, opts...)
}

func (c credentialed) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.ClientConnInterface.NewStream(signedtoken.WithBearer(ctx, c.token), desc, method, opts...)
}

func (s *server) startDaemon(agentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.daemons[agentID]; ok {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.daemons[agentID] = cancel
	socket := local.SocketPath(local.SocketDir(os.Getenv), filepath.Join(s.home, "sandboxes"), agentID, local.RolePlatform)
	os.Remove(socket)
	holds, err := net.Listen("unix", socket)
	if err != nil {
		s.log.Error("listen for hold reports", "agent", agentID, "err", err)
		holds = nil
	}
	token, err := s.credential.Issue(signedtoken.AudienceGateway, agentID, s.project, time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		s.log.Error("sign the gateway credential", "agent", agentID, "err", err)
		return
	}
	tools, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.log.Error("listen for the tool server", "agent", agentID, "err", err)
		return
	}
	toolKey := make([]byte, 32)
	rand.Read(toolKey)
	user, paths := account.Current(), daemon.Paths{Root: filepath.Join(s.home, "daemons", agentID)}
	if err := os.MkdirAll(paths.Memory(), 0o755); err != nil {
		s.log.Error("make the agent's directory", "agent", agentID, "err", err)
		return
	}
	gw := linkv1.NewDaemonGatewayClient(credentialed{s.gateway, token})
	inbox := inboxhost.New(inboxhost.Options{Gateway: gw, User: user, Home: paths.UserHome(), Dir: paths.Functions(), State: paths.InboxState(),
		Env: os.Environ(), Secrets: secretenv.Path(paths.Root), GitCredential: "paddockd", Log: s.log})
	d := daemon.New(daemon.Config{User: user, AgentID: agentID, Version: "0.1.0", Start: linkv1.Start_START_FIRST_BOOT, Gateway: gw,
		Open: newOpener().Open, Workspace: filepath.Join(local.AgentsDir(filepath.Join(s.home, "sandboxes")), agentID, "home/user/workspace"), Log: s.log, Holds: holds,
		HomeRoot: paths.Sessions(), Memory: paths.Memory(), Tools: tools, ToolKey: toolKey, Functions: inbox,
		Directory: directory.New(directory.Options{AgentID: agentID, Copy: paths.PaddockHome(), Dir: paths.AgentDir(), Hook: "paddockd", User: user, Gateway: gw, Functions: inbox, Log: s.log})})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer inbox.Close()
		if err := d.Run(ctx); err != nil && ctx.Err() == nil {
			s.log.Info("daemon ended", "agent", agentID, "err", err)
		}
	}()
}

func (s *server) close() {
	s.mu.Lock()
	agents := make([]string, 0, len(s.daemons))
	for id, cancel := range s.daemons {
		cancel()
		agents = append(agents, id)
	}
	s.mu.Unlock()
	s.wg.Wait()
	for _, id := range agents {
		if err := s.runtime.DeleteSandbox(context.Background(), id); err != nil {
			s.log.Info("delete the sandbox", "agent", id, "err", err)
		}
	}
}

func newOpener() *fakeadapter.Opener {
	caps := fakeadapter.AllCaps
	caps.Attachments = []types.NativeAttachment{{MediaType: "image/png"}}
	op := fakeadapter.NewOpener(caps)
	op.OnOpen = script
	return op
}

func script(a *fakeadapter.Adapter) {
	var once sync.Once
	var holding atomic.Bool
	a.OnStart = func(msgs []fakeadapter.Input) error {
		go func() {
			once.Do(func() {
				hs := "hs_" + ids.New("x")
				a.Emit(fakeadapter.Conversation(hs))
			})
			turn(a, msgs, &holding)
		}()
		return nil
	}
	a.OnDeliver = func(fakeadapter.Input) error {
		if holding.Load() {
			return &types.RefusedError{Reason: "hold"}
		}
		return nil
	}
}

func text(m fakeadapter.Input) string { return cmp.Or(m.GetText().GetText(), m.GetSystem().GetText()) }

func say(a *fakeadapter.Adapter, s string) {
	key := ids.New("stream")
	a.Emit(fakeadapter.On(types.MainThreadID, &corev1.MessagePartialData{MessageId: key, Kind: "assistant.text", Text: s}))
	a.Emit(fakeadapter.Finished(types.MainThreadID, fakeadapter.Text(key, s)))
}

func waitFor(f func() bool) bool {
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		if f() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func turn(a *fakeadapter.Adapter, msgs []fakeadapter.Input, holding *atomic.Bool) {
	stops := a.Stops()
	answers := len(a.Answers())
	a.Emit(fakeadapter.Began(types.OriginUser))
	prompt := text(msgs[len(msgs)-1])
	if rest, ok := strings.CutPrefix(prompt, "plan "); ok {
		plan := &corev1.PlanContent{}
		for i, t := range strings.Split(rest, "|") {
			status := types.PlanPending
			if i == 0 {
				status = types.PlanCompleted
			}
			plan.Items = append(plan.Items, &corev1.PlanItem{Text: strings.TrimSpace(t), Status: string(status)})
		}
		a.Emit(fakeadapter.Finished(types.MainThreadID, &corev1.Message{Id: ids.New("plan"), Kind: string(types.KindAssistantPlan), Content: &corev1.Message_Plan{Plan: plan}}))
		say(a, "planned")
		a.Emit(fakeadapter.Over(types.MainThreadID, types.OutcomeCompleted))
		return
	}
	switch prompt {
	case "ask":
		asked := fakeadapter.On(types.MainThreadID, &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{
			{Id: "q1", Prompt: "Which database?", Options: []*corev1.QuestionOption{{Id: "pg", Label: "Postgres"}, {Id: "my", Label: "MySQL"}}},
			{Id: "q2", Prompt: "Anything else?", FreeText: true},
		}})
		asked.Request = ids.New("req")
		a.Emit(asked)
		waitFor(func() bool { return len(a.Answers()) > answers || a.Stops() > stops || a.Closed() })
		if got := a.Answers(); len(got) > answers {
			say(a, "answered "+got[len(got)-1].JSON())
		}
	case "wait", "hold":
		holding.Store(prompt == "hold")
		waitFor(func() bool { return a.Stops() > stops || a.Closed() })
		holding.Store(false)
		a.Emit(fakeadapter.Over(types.MainThreadID, types.OutcomeStopped))
		return
	default:
		say(a, "echo: "+prompt)
	}
	a.Emit(fakeadapter.On(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "completed", Summary: &corev1.TurnStats{Usage: &corev1.Usage{InputTokens: 3, OutputTokens: 5}}}))
}

func templateBundle(t *testing.T) []byte {
	t.Helper()
	b, err := agentdir.Pack(agentdir.Map(map[string][]byte{agentdir.FileName: []byte(`name: sdk
description: Helps.
harness: claude-code
instructions: AGENTS.md
config:
  model: claude-sonnet-5-5
  permission_mode: bypass
`), "AGENTS.md": []byte("Help.")}))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestServe(t *testing.T) {
	out := os.Getenv("PADDOCK_SDK_SERVER")
	if out == "" {
		t.Skip("PADDOCK_SDK_SERVER names no file to write the server's address to")
	}
	if runtime.GOOS != "linux" {
		t.Skip("the local sandbox provider's PTYs and file watch need Linux")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	db := storetest.Open(t)
	sqlDB := stdlib.OpenDBFromPool(db.Pool)
	t.Cleanup(func() { sqlDB.Close() })

	tokenKeys, err := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	secretKey := bytes.Repeat([]byte{7}, 32)
	credKey, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := signedtoken.ParseKeys(credKey)
	if err != nil {
		t.Fatal(err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + lis.Addr().String()
	project := ids.New("prj")
	s := &server{t: t, ctx: ctx, log: log, home: t.TempDir(), daemons: map[string]context.CancelFunc{}, credential: credential, project: project}

	apiLis, gwLis, rtLis := bufconn.Listen(1<<20), bufconn.Listen(1<<20), bufconn.Listen(1<<20)
	apiConn, gwConn, rtConn := dial(t, apiLis), dial(t, gwLis), dial(t, rtLis)
	api := svcv1.NewApiClient(apiConn)
	gw, err := gwservice.New(ctx, gwservice.Deps{Pool: db.Pool, Api: api, Runtime: svcv1.NewRuntimeClient(rtConn),
		RuntimeKeys: credential.Verifier, Log: log},
		gwservice.Config{PublicURL: base, DaemonRelease: &linkv1.DaemonRelease{Version: "0.1.0"},
			Timings: gwservice.Timings{StorePoll: 100 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := local.New(local.Config{Home: filepath.Join(s.home, "sandboxes"), Daemon: buildPaddockd(t), PathDirs: []string{"/usr/bin", "/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	providers := providerfake.Start(t).Providers()
	providers.Local = provider
	rt, err := rtservice.New(ctx, rtservice.Deps{Pool: db.Pool, Providers: providers,
		Instances: []config.SandboxProvider{{Name: "local", Kind: config.SandboxLocal, Default: true, IdleSleepSeconds: 600}},
		Gateway:   svcv1.NewSandboxesClient(gwConn), Api: api, Keys: credential, Log: log},
		rtservice.Config{Env: "test", Timings: rtlifecycle.Timings{FilePoll: 20 * time.Millisecond, FileWait: 30 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	models := modelcatalog.FromFile(catalogtest.Models(t,
		modelcatalog.Provider{Name: "anthropic", Protocols: []string{"anthropic"}, Models: []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}},
		modelcatalog.Provider{Name: "openai", Protocols: []string{"openai"}, Models: []string{"gpt-5.5"}},
	))
	apiSvc, err := apiservice.New(ctx, apiservice.Options{DB: db.Pool, Gateway: gateway{GatewayClient: svcv1.NewGatewayClient(gwConn), s: s},
		Runtime: svcv1.NewRuntimeClient(rtConn), Log: log, TokenKeys: tokenKeys, SecretKey: secretKey, Plugin: oneProject(project), DeploymentModels: models})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	listen(t, gwLis, []grpc.ServerOption{grpc.MaxRecvMsgSize(platform.MaxMessage), grpc.MaxSendMsgSize(platform.MaxMessage)}, func(g grpc.ServiceRegistrar) { gw.Register(&host.Servers{HTTP: mux, Internal: g, Daemon: g}) })
	listen(t, rtLis, nil, func(g grpc.ServiceRegistrar) { rt.Register(&host.Servers{Internal: g}) })
	listen(t, apiLis, nil, func(g grpc.ServiceRegistrar) {
		apiSvc.Register(&host.Servers{HTTP: mux, Internal: g, Health: func(string, func(context.Context) error) {}})
	})
	s.runtime, s.gateway = rt.Lifecycle(), gwConn
	for _, svc := range []interface{ Start(context.Context) error }{gw, rt, apiSvc} {
		if err := svc.Start(ctx); err != nil {
			t.Fatal(err)
		}
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(lis)
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
		srv.Close()
		s.close()
		apiSvc.Stop(shutdown)
		rt.Stop(shutdown)
		gw.Stop(shutdown)
	}()

	if _, err := sqlDB.ExecContext(ctx, `INSERT INTO api_projects (id, name, created_at) VALUES ($1, 'sdk', now())`, project); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"baseUrl": base, "credential": sdkCredential, "project": project, "templateBundle": base64.StdEncoding.EncodeToString(templateBundle(t))})
	if err := os.WriteFile(out+".tmp", b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(out+".tmp", out); err != nil {
		t.Fatal(err)
	}

	stdin := make(chan struct{})
	go func() {
		io.Copy(io.Discard, os.Stdin)
		close(stdin)
	}()
	select {
	case <-stdin:
	case <-ctx.Done():
	}
}

type oneProject string

const sdkCredential = "sdk-test-credential"

func (p oneProject) Authenticate(_ context.Context, cred string) (authz.Identity, error) {
	if cred != sdkCredential {
		return authz.Identity{}, authz.ErrUnauthenticated
	}
	return authz.Identity{ID: "sdk", Name: "sdk"}, nil
}

func (p oneProject) Allow(_ context.Context, r authz.Request) (bool, string, error) {
	switch r.Action {
	case authz.ProjectsCreate, authz.ProjectsDelete:
		return false, "", nil
	}
	return slices.Contains(authz.Actions, r.Action) && r.Project == string(p), "", nil
}

func (p oneProject) Projects(context.Context, authz.Identity) (authz.Projects, error) {
	return authz.Projects{IDs: []string{string(p)}}, nil
}
