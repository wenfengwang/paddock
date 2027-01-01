// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/commits"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type api struct {
	svcv1.UnimplementedApiServer
	mu        sync.Mutex
	key       string
	agents    map[string]bool
	tokens    map[string]*signedtoken.Claims
	sandboxes *sandboxes
	metadata  *structpb.Struct
	provider  string
	calls     []*svcv1.AuthorizeRequest
	answer    error
	bundles   map[string][]byte
}

// Authorize answers as the api does, for one key and the tokens of the test.
func (a *api) Authorize(_ context.Context, r *svcv1.AuthorizeRequest) (*svcv1.AuthorizeResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, r)
	c, err := route.Asked(r.GetRoute(), route.Target{Project: r.GetProjectId(), Agent: r.GetAgentId(), Session: r.GetSessionId()})
	if err != nil {
		return nil, err
	}
	h := http.Header{"Authorization": {r.GetAuthorization()}, authn.AuthorHeader: r.GetAuthor()}
	credential, err := authn.Credential(h)
	if err != nil {
		return nil, err
	}
	token := a.tokens[credential]
	author, refused := authn.Author(h)
	switch {
	case token == nil && strings.HasPrefix(credential, signedtoken.Prefix):
		return nil, apierror.Unauthenticated("malformed")
	case token == nil && credential != a.key:
		return nil, apierror.Unauthenticated("")
	case refused != nil:
		return nil, refused
	case token != nil && author != nil:
		return nil, apierror.Invalid(authn.AuthorHeader, "a client token writes as its own author")
	case token != nil && c.Options().GetGrant() == "":
		return nil, apierror.Forbidden("this route needs a deployment credential")
	case len(r.GetAgentIds()) > signedtoken.MaxAgents:
		return nil, apierror.Invalid("agent", "at most %d agents", signedtoken.MaxAgents)
	}
	for _, id := range append(r.GetAgentIds(), c.Agent) {
		if !a.agents[id] && (id != "" || c.Session != "") {
			return nil, c.NotFound()
		}
	}
	out := &svcv1.AuthorizeResponse{ProjectId: testProject, Actor: author}
	switch {
	case token != nil:
		c.Project, c.Token = testProject, token
		out.Actor = &corev1.Actor{Kind: "user", Id: &token.Author.ID, Name: token.Author.Name}
		out.Token = &svcv1.AuthorizeResponse_ClientToken{SessionId: token.Session, ExpiresAt: token.ExpiresAt}
		return out, c.TokenReaches()
	case author == nil:
		out.Actor = &corev1.Actor{Kind: "service", Id: ptr("idn_1"), Name: ptr("backend")}
	}
	return out, a.answer
}

// release publishes a template version with the paddock.yaml.
func (a *api) release(t testing.TB, yaml string) *svcv1.TemplateRelease {
	t.Helper()
	tree := agentdir.Map(map[string][]byte{agentdir.FileName: []byte(yaml)})
	bundle, err := agentdir.Pack(tree)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := agentdir.Digest(tree)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.bundles == nil {
		a.bundles = map[string][]byte{}
	}
	a.bundles[digest] = bundle
	return &svcv1.TemplateRelease{Name: "reviewer", Version: 1, Digest: digest, Message: "First version", CreatedAt: "2026-12-01T10:00:00.000Z"}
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

func (a *api) CheckDefinition(_ context.Context, r *svcv1.CheckDefinitionRequest) (*svcv1.CheckDefinitionResponse, error) {
	out := &svcv1.CheckDefinitionResponse{}
	for _, m := range r.GetModels() {
		if !strings.HasPrefix(m, "claude-") {
			out.Problems = append(out.Problems, fmt.Sprintf("no provider serves the model %q.", m))
		}
	}
	return out, nil
}

func (a *api) GetAgent(_ context.Context, r *svcv1.GetAgentRequest) (*publicv1.Agent, error) {
	a.mu.Lock()
	ok := a.agents[r.GetAgentId()]
	md := a.metadata
	provider := a.provider
	a.mu.Unlock()
	if provider == "" {
		provider = "e2b"
	}
	if !ok {
		return nil, status.Error(codes.NotFound, "no such agent")
	}
	st := "sleeping"
	if a.sandboxes != nil {
		a.sandboxes.mu.Lock()
		if v, found := a.sandboxes.states[r.GetAgentId()]; found {
			st = v
		}
		a.sandboxes.mu.Unlock()
	}
	if md == nil {
		md = &structpb.Struct{}
	}
	return &publicv1.Agent{Id: r.GetAgentId(), ProjectId: testProject, Metadata: md, SandboxProvider: provider,
		CreatedAt: "2026-12-08T00:00:00.000Z",
		Sandbox:   &publicv1.AgentSandbox{State: st, Provider: "e2b", Scope: "deployment", IdleSleepSeconds: 600}}, nil
}

type sandboxes struct {
	mu     sync.Mutex
	states map[string]string
}

// daemon tries a commit's inbox entries, as a daemon does.
type daemon struct {
	mu   sync.Mutex
	load func(*linkv1.CheckCommit) *linkv1.Reply
}

func (d *daemon) CheckCommit(_ context.Context, _ string, c *linkv1.CheckCommit, _ time.Time) (*linkv1.Reply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.load == nil {
		return nil, nil
	}
	return d.load(c), nil
}

type lifecycle struct {
	mu    sync.Mutex
	wakes []string
}

func (l *lifecycle) Wake(_ context.Context, agentID, _, _ string) {
	l.mu.Lock()
	l.wakes = append(l.wakes, agentID)
	l.mu.Unlock()
}

func (l *lifecycle) EventWaits(context.Context, string) {}

func (l *lifecycle) woken() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.wakes)
}

type env struct {
	t      testing.TB
	ctx    context.Context
	db     *storetest.DB
	store  *eventstore.Store
	ctl    *control.Service
	api    *api
	sb     *sandboxes
	rt     *runtime
	daemon *daemon
	life   *lifecycle
	clock  *clock
	srv    *httptest.Server
	agent  string
	schema *contract
	opts   public.Options
	dirs   *commits.Service

	services grpc.ClientConnInterface // the api and the runtime
}

const (
	key       = "deployment-secret-0123456789abcdefghijABCDEFGHIJ"
	publicURL = "https://paddock.example.com"
)

type envOptions struct {
	conns  int32
	tracer pgx.QueryTracer
}

func newEnv(t testing.TB, conns ...int32) *env {
	o := envOptions{}
	if len(conns) > 0 {
		o.conns = conns[0]
	}
	return newEnvWith(t, o)
}

func openStore(pool *pgxpool.Pool, db *storetest.DB, clk *clock) *eventstore.Store {
	return eventstore.New(pool, pool, db.Changes, eventstore.Options{Now: clk.Now, Hooks: []eventstore.Hook{projection.Apply}})
}

func newEnvWith(t testing.TB, o envOptions) *env {
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: livefacts.MigrationService, FS: livefacts.Migrations()},
		storetest.Migrations{Service: inbox.MigrationService, FS: inbox.Migrations()},
		storetest.Migrations{Service: public.MigrationService, FS: public.Migrations()},
	)
	pool := db.Pool
	if o.conns > 0 || o.tracer != nil {
		cfg := pool.Config()
		if o.conns > 0 {
			cfg.MaxConns = o.conns
		}
		cfg.ConnConfig.Tracer = o.tracer
		var err error
		if pool, err = pgxpool.NewWithConfig(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
	}
	clk := &clock{t: time.Now().UTC().Truncate(time.Millisecond)}
	store := openStore(pool, db, clk)
	e := &env{t: t, ctx: context.Background(), db: db, store: store,
		api:    &api{key: key, agents: map[string]bool{}, tokens: map[string]*signedtoken.Claims{}},
		sb:     &sandboxes{states: map[string]string{}},
		rt:     &runtime{files: map[string][]byte{}, state: "asleep"},
		daemon: &daemon{}, life: &lifecycle{},
		clock: clk,
		agent: ids.New("agt"), schema: loadContract(t),
	}
	e.api.sandboxes = e.sb
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	e.ctl = control.New(control.Options{Store: store, Pool: pool, Lifecycle: e.life,
		Purge: []func(context.Context, pgx.Tx, string) error{inbox.Purge, public.Purge}})
	in := inbox.New(inbox.Options{Store: store, Pool: pool, Lifecycle: &lifecycle{}, PublicURL: publicURL, Now: e.clock.Now})

	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	svcv1.RegisterApiServer(g, e.api)
	svcv1.RegisterRuntimeServer(g, e.rt)
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	cc, err := grpc.NewClient("passthrough:///api",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	e.services = cc

	repositories, err := directory.New(e.ctx, directory.Options{Pool: pool, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repositories.Close() })
	e.dirs = commits.New(commits.Options{Pool: pool, Directory: repositories, Control: e.ctl, Inbox: in, Api: svcv1.NewApiClient(cc),
		Link: e.daemon, Lifecycle: e.life, Now: e.clock.Now, Log: discard})

	t.Cleanup(public.SetTimings(200*time.Millisecond, 100*time.Millisecond))
	e.opts = public.Options{Store: store, Pool: pool, Writes: pool, Changes: db.Changes, Control: e.ctl, Commits: e.dirs, Inbox: in,
		Api: svcv1.NewApiClient(cc), Runtime: svcv1.NewRuntimeClient(cc), Poll: 100 * time.Millisecond, Now: e.clock.Now, Logger: discard}
	e.srv = httptest.NewServer(public.New(e.opts))
	t.Cleanup(e.srv.Close)
	return e
}

var testProject = ids.New("prj")

var user = control.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1"), Name: ptr("ada")}}

func ptr[T any](v T) *T { return &v }

func evt() string { return ids.New("evt") }

func (e *env) createAgent(bare bool) {
	e.t.Helper()
	r := &svcv1.CreateAgentRequest{AgentId: e.agent, ProjectId: testProject, EventId: evt(), Requester: &svcv1.Requester{Actor: user.Actor}}
	if !bare {
		r.Release = e.api.release(e.t, "harness: claude-code\nconfig:\n  model: claude-sonnet-5-5\n")
	}
	if _, err := e.dirs.CreateAgent(e.ctx, r); err != nil {
		e.t.Fatalf("create agent: %v", err)
	}
	e.api.mu.Lock()
	e.api.agents[e.agent] = true
	e.api.mu.Unlock()
}

func change(t testing.TB, agent, patch string) *svcv1.UpdateAgentConfigRequest {
	t.Helper()
	r := &svcv1.UpdateAgentConfigRequest{AgentId: agent, EventId: evt(), Requester: &svcv1.Requester{Actor: user.Actor}, Patch: &publicv1.ConfigPatch{}}
	if err := corejson.Unmarshal([]byte(patch), r.Patch); err != nil {
		t.Fatal(err)
	}
	return r
}

// change changes the agent's config with a commit of the developer's.
func (e *env) change(patch string) string {
	e.t.Helper()
	r, err := e.dirs.UpdateAgentConfig(e.ctx, change(e.t, e.agent, patch))
	if err != nil {
		e.t.Fatal(err)
	}
	return r.GetCommit()
}

func (e *env) token(session string, grants []string, expires time.Time) string {
	v := signedtoken.Prefix + ids.New("tok")
	if expires.IsZero() {
		expires = e.clock.Now().Add(time.Hour)
	}
	e.api.mu.Lock()
	e.api.tokens[v] = &signedtoken.Claims{Project: testProject, Agents: []string{e.agent}, Session: session, Grants: grants,
		Author: signedtoken.Author{ID: "usr_9", Name: ptr("browser")}, ExpiresAt: expires.Unix()}
	e.api.mu.Unlock()
	return v
}

func (e *env) daemonEvent(session, thread, turn string, d *corev1.EventData) string {
	e.t.Helper()
	ev := &corev1.Event{SessionId: &session, ThreadId: &thread, TurnId: &turn, Actor: &corev1.Actor{Kind: "agent"}, Data: d}
	e.append(ev)
	return ev.Id
}

func (e *env) startTurn(session, turn string) {
	e.t.Helper()
	e.daemonEvent(session, "main", turn, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}})
}

func (e *env) endTurn(session, turn string) {
	e.t.Helper()
	e.daemonEvent(session, "main", turn, &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{
		SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}})
}

func (e *env) ask(session, turn string) string {
	e.t.Helper()
	return e.daemonEvent(session, "main", turn, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
		SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{
			{Id: "q1", Prompt: "Which database?", Options: []*corev1.QuestionOption{{Id: "pg", Label: "Postgres"}, {Id: "my", Label: "MySQL"}}},
			{Id: "q2", Prompt: "Anything else?", FreeText: true},
		}}}})
}

func (e *env) head() int64 {
	e.t.Helper()
	h, err := e.store.Log(e.agent).Head(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return h.Offset
}

func (e *env) events() []*corev1.Event {
	e.t.Helper()
	evs, _, err := e.store.Log(e.agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	return evs
}

// last is the newest event of a session, of one of the types if any are given.
func (e *env) last(session string, types ...string) *corev1.Event {
	e.t.Helper()
	evs, _, err := e.store.Log(e.agent).Read(e.ctx, eventstore.ReadOptions{Before: math.MaxInt64, Limit: 1, Filter: eventstore.Filter{SessionID: &session, Types: types}})
	if err != nil || len(evs) == 0 {
		e.t.Fatalf("no event of %s: %v", session, err)
	}
	return evs[0]
}

type resp struct {
	status int
	header http.Header
	raw    []byte
	body   map[string]any
}

func (r resp) code() string {
	if e, ok := r.body["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

func (r resp) is(code string) bool {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	reason, _ := e["reason"].(string)
	return code == c || code == c+"("+reason+")"
}

func (r resp) str(k string) string {
	s, _ := r.body[k].(string)
	return s
}

func (r resp) session() string {
	s, _ := r.body["session"].(map[string]any)["id"].(string)
	return s
}

func (r resp) list() []any {
	l, _ := r.body["data"].([]any)
	return l
}

type opt func(*http.Request)

func bearer(v string) opt {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+v) }
}

func idem(k string) opt { return func(r *http.Request) { r.Header.Set("Idempotency-Key", k) } }

func header(k, v string) opt { return func(r *http.Request) { r.Header.Set(k, v) } }

var asKey = bearer(key)

func (e *env) do(method, path, body string, opts ...opt) resp {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	asKey(req)
	for _, o := range opts {
		o(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := resp{status: res.StatusCode, header: res.Header, raw: raw}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.body); err != nil {
			e.t.Fatalf("%s %s: the body is not a JSON object: %s", method, path, raw)
		}
	}
	if res.Header.Get("Request-Id") == "" {
		e.t.Errorf("%s %s: no Request-Id", method, path)
	}
	e.schema.check(e.t, method, path, res.StatusCode, res.Header.Get("Content-Type"), raw)
	return out
}

func (e *env) want(r resp, status int, code string) {
	e.t.Helper()
	if r.status != status || !r.is(code) {
		e.t.Fatalf("got %d %s, want %d %s: %s", r.status, r.code(), status, code, r.raw)
	}
}

type sseFrame struct {
	event, id string
	data      map[string]any
}

func (e *env) stream(ctx context.Context, path string, opts ...opt) (<-chan sseFrame, *http.Response) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	asKey(req)
	for _, o := range opts {
		o(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	ch := make(chan sseFrame, 100)
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(res.Body)
		e.schema.check(e.t, http.MethodGet, path, res.StatusCode, res.Header.Get("Content-Type"), raw)
		res.Body.Close()
		close(ch)
		return ch, res
	}
	e.schema.check(e.t, http.MethodGet, path, res.StatusCode, res.Header.Get("Content-Type"), nil)
	go func() {
		defer close(ch)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		var f sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if f.event != "" {
					ch <- f
				}
				f = sseFrame{}
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				f.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				data := []byte(strings.TrimPrefix(line, "data: "))
				e.schema.checkFrame(e.t, path, f.event, data)
				_ = json.NewDecoder(bytes.NewReader(data)).Decode(&f.data)
			}
		}
	}()
	return ch, res
}

func newEnvOn(t *testing.T, e *env) *env {
	pool, err := pgxpool.New(context.Background(), e.db.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	restarted := *e
	restarted.opts.Pool = pool
	restarted.opts.Store = openStore(pool, e.db, e.clock)
	restarted.srv = httptest.NewServer(public.New(restarted.opts))
	t.Cleanup(restarted.srv.Close)
	return &restarted
}

func next(t testing.TB, ch <-chan sseFrame) sseFrame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatal("the stream ended")
		}
		return f
	case <-time.After(time.Minute):
		t.Fatal("no frame")
	}
	return sseFrame{}
}

func (e *env) row(query string, args ...any) string {
	e.t.Helper()
	var out string
	if err := e.db.Pool.QueryRow(e.ctx, query, args...).Scan(&out); err != nil {
		e.t.Fatal(err)
	}
	return out
}
