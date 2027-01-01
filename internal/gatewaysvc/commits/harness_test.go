// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const publicURL = "https://paddock.example.com"

// api knows the models of claude-* and has a value for the secret GITHUB_TOKEN.
type api struct {
	mu      sync.Mutex
	bundles map[string][]byte
	latest  *svcv1.TemplateRelease
	looks   int
	asked   []*svcv1.CheckDefinitionRequest
	down    error
}

func (a *api) GetLatestTemplate(context.Context, *svcv1.GetLatestTemplateRequest, ...grpc.CallOption) (*svcv1.TemplateRelease, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.looks++
	switch {
	case a.down != nil:
		return nil, a.down
	case a.latest == nil:
		return nil, status.Error(codes.NotFound, "no template")
	}
	return a.latest, nil
}

func (a *api) CheckDefinition(_ context.Context, r *svcv1.CheckDefinitionRequest, _ ...grpc.CallOption) (*svcv1.CheckDefinitionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down != nil {
		return nil, a.down
	}
	a.asked = append(a.asked, r)
	out := &svcv1.CheckDefinitionResponse{}
	for _, m := range r.GetModels() {
		if !strings.HasPrefix(m, "claude-") {
			out.Problems = append(out.Problems, fmt.Sprintf("no provider serves the model %q.", m))
		}
	}
	for _, s := range r.GetSecrets() {
		if s != "GITHUB_TOKEN" {
			out.UnsetSecrets = append(out.UnsetSecrets, s)
		}
	}
	return out, nil
}

func (a *api) questions() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.asked)
}

type chunks struct {
	grpc.ClientStream
	data []byte
}

func (c *chunks) Recv() (*svcv1.TemplateBundleChunk, error) {
	if len(c.data) == 0 {
		return nil, io.EOF
	}
	n := min(len(c.data), 100)
	part := c.data[:n]
	c.data = c.data[n:]
	return &svcv1.TemplateBundleChunk{Data: part}, nil
}

func (a *api) GetTemplateBundle(_ context.Context, r *svcv1.GetTemplateBundleRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[svcv1.TemplateBundleChunk], error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, ok := a.bundles[r.GetDigest()]
	if !ok {
		return nil, errors.New("no such bundle")
	}
	return &chunks{data: slices.Clone(b)}, nil
}

// sandbox is the agent's sandbox: once it is woken, it answers what load finds
// in a commit.
type sandbox struct {
	mu     sync.Mutex
	awake  bool
	deaf   bool
	wakes  []string
	checks []*linkv1.CheckCommit
	load   func(*linkv1.CheckCommit) *linkv1.LoadedEntries
}

func (s *sandbox) Wake(_ context.Context, _, trigger, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awake = !s.deaf
	s.wakes = append(s.wakes, trigger)
}

func (s *sandbox) EventWaits(context.Context, string) {}

func (s *sandbox) CheckCommit(_ context.Context, _ string, c *linkv1.CheckCommit, _ time.Time) (*linkv1.Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.awake {
		return nil, nil
	}
	s.checks = append(s.checks, c)
	return &linkv1.Reply{Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_LoadedEntries{LoadedEntries: s.load(c)}}}}, nil
}

func (s *sandbox) loads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.checks)
}

type env struct {
	t       *testing.T
	ctx     context.Context
	db      *storetest.DB
	store   *eventstore.Store
	ctl     *control.Service
	inbox   *inbox.Service
	svc     *commits.Service
	api     *api
	sandbox *sandbox
	agent   string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: inbox.MigrationService, FS: inbox.Migrations()},
	)
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := &env{t: t, ctx: t.Context(), db: db, store: db.Store(eventstore.Options{}, projection.Apply),
		api: &api{bundles: map[string][]byte{}}, sandbox: &sandbox{}, agent: ids.New("agt")}
	e.ctl = control.New(control.Options{Store: e.store, Pool: db.Pool})
	e.inbox = inbox.New(inbox.Options{Store: e.store, Pool: db.Pool, Lifecycle: e.sandbox, PublicURL: publicURL,
		Poll: 200 * time.Millisecond, Log: discard})
	e.svc = e.instance()
	return e
}

// instance is another gateway instance, with repositories of its own.
func (e *env) instance() *commits.Service {
	e.t.Helper()
	cache, err := directory.New(e.ctx, directory.Options{Pool: e.db.Pool, Dir: e.t.TempDir()})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cache.Close() })
	return commits.New(commits.Options{Pool: e.db.Pool, Directory: cache, Control: e.ctl, Inbox: e.inbox, Api: e.api, Link: e.sandbox,
		Lifecycle: e.sandbox, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func ptr[T any](v T) *T { return &v }

var developer = control.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1"), Name: ptr("ada")}}

type files map[string]string

const gone = "\x00gone"

func (f files) bytes() map[string][]byte {
	out := map[string][]byte{}
	for path, content := range f {
		out[path] = []byte(content)
		if content == gone {
			out[path] = nil
		}
	}
	return out
}

// release publishes a version of the template support-bot.
func (e *env) release(version int64, f files) *svcv1.TemplateRelease {
	e.t.Helper()
	return e.publish(version, agentdir.Map(f.bytes()))
}

func (e *env) publish(version int64, tree agentdir.Tree) *svcv1.TemplateRelease {
	e.t.Helper()
	bundle, err := agentdir.Pack(tree)
	if err != nil {
		e.t.Fatal(err)
	}
	digest, err := agentdir.Digest(tree)
	if err != nil {
		e.t.Fatal(err)
	}
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	e.api.bundles[digest] = bundle
	e.api.latest = &svcv1.TemplateRelease{Name: "support-bot", Version: version, Digest: digest, Message: "Answer faster", CreatedAt: "2026-12-01T10:00:00.000Z"}
	return e.api.latest
}

func (e *env) request(change func(*svcv1.CreateAgentRequest)) *svcv1.CreateAgentRequest {
	r := &svcv1.CreateAgentRequest{AgentId: e.agent, ProjectId: "prj_1", EventId: ids.New("evt"), Requester: &svcv1.Requester{Actor: developer.Actor}}
	if change != nil {
		change(r)
	}
	return r
}

// create makes the agent, without a template unless change gives one, and
// answers its live version.
func (e *env) create(change func(*svcv1.CreateAgentRequest)) *directory.Version {
	e.t.Helper()
	if _, err := e.svc.CreateAgent(e.ctx, e.request(change)); err != nil {
		e.t.Fatalf("create the agent: %v", err)
	}
	return e.live()
}

func (e *env) live() *directory.Version {
	e.t.Helper()
	v, err := directory.Live(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

func (e *env) versions() []*directory.Version {
	e.t.Helper()
	list, err := e.svc.List(e.ctx, e.agent, 0, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return list
}

func (e *env) read(path string) string {
	e.t.Helper()
	content := gone
	if err := e.svc.ReadLive(e.ctx, e.agent, func(t agentdir.Tree) error {
		b, ok, err := agentdir.Open(t, path)
		if ok {
			content = string(b)
		}
		return err
	}); err != nil {
		e.t.Fatalf("read %s: %v", path, err)
	}
	return content
}

func commitOf(e *env, message string, f files) commits.Commit {
	return commits.Commit{AgentID: e.agent, Message: message, Files: f.bytes(), Requester: developer}
}

func (e *env) commit(message string, f files) (*directory.Version, error) {
	return e.svc.Commit(e.ctx, commitOf(e, message, f))
}

func (e *env) develop(message string, f files) *directory.Version {
	e.t.Helper()
	v, err := e.commit(message, f)
	if err != nil {
		e.t.Fatalf("%s: %v", message, err)
	}
	return v
}

func config(t *testing.T, body string) *publicv1.LayerConfigInput {
	t.Helper()
	c := &publicv1.LayerConfigInput{}
	if err := corejson.Unmarshal([]byte(body), c); err != nil {
		t.Fatal(err)
	}
	return c
}

// configure sends a patch as a request has it.
func (e *env) configure(patch map[string]any, more ...func(*svcv1.UpdateAgentConfigRequest)) (*svcv1.UpdateAgentConfigResponse, error) {
	r := &svcv1.UpdateAgentConfigRequest{AgentId: e.agent, EventId: ids.New("evt"), Requester: &svcv1.Requester{Actor: developer.Actor}, Patch: &publicv1.ConfigPatch{}}
	body, err := json.Marshal(patch)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := corejson.Unmarshal(body, r.Patch); err != nil {
		return nil, apierror.BadJSON(err)
	}
	for _, m := range more {
		m(r)
	}
	return e.svc.UpdateAgentConfig(e.ctx, r)
}

func (e *env) session(own *corev1.LayerConfig) string {
	e.t.Helper()
	id := ids.New("ses")
	if _, err := e.ctl.CreateSession(e.ctx, control.CreateSession{AgentID: e.agent, SessionID: id, EventID: ids.New("evt"), Harness: "claude-code",
		Config: own, Requester: developer}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) clone() *directorytest.Clone {
	e.t.Helper()
	return directorytest.NewClone(e.t, e.db.Pool, e.agent)
}

// push pushes what c's branch has over the live version, as the daemon does.
func (e *env) push(c *directorytest.Clone, more ...func(*linkv1.PushCommit)) (*linkv1.PushCommitResponse, error) {
	e.t.Helper()
	head := c.Git("rev-parse", "HEAD")
	p := &linkv1.PushCommit{Commit: head}
	for _, m := range more {
		m(p)
	}
	return e.svc.Push(e.ctx, e.agent, p, bytes.NewReader(c.Pack(head, "origin/main")))
}

func (e *env) pushed(c *directorytest.Clone, more ...func(*linkv1.PushCommit)) *linkv1.PushCommitResponse {
	e.t.Helper()
	r, err := e.push(c, more...)
	if err != nil || !r.GetLive() {
		e.t.Fatalf("the push was not accepted: %v %v", r, err)
	}
	return r
}

func from(session string) func(*linkv1.PushCommit) {
	return func(p *linkv1.PushCommit) { p.SessionId = session }
}

func loaded(entries ...*linkv1.LoadedEntry) func(*linkv1.PushCommit) {
	return func(p *linkv1.PushCommit) { p.Loaded = &linkv1.LoadedEntries{Entries: entries} }
}

type logged struct {
	Type    string
	Actor   string
	Cause   string
	ID      string
	Session string
	Data    map[string]any
}

// log is what the agent's log has of the types.
func (e *env) log(types ...string) []logged {
	e.t.Helper()
	evs, _, err := e.store.Log(e.agent).Read(e.ctx, eventstore.ReadOptions{Limit: 1000, Filter: eventstore.Filter{Types: types}})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []logged
	for _, ev := range evs {
		l := logged{Type: ev.Type, ID: ev.Id, Actor: ev.GetActor().GetKind()}
		if err := json.Unmarshal([]byte(storetest.JSON(ev.Data)), &l.Data); err != nil {
			e.t.Fatal(err)
		}
		if ev.Cause != nil {
			l.Cause = *ev.Cause
		}
		if ev.SessionId != nil {
			l.Session = *ev.SessionId
		}
		out = append(out, l)
	}
	return out
}

func (e *env) exec(query string) {
	e.t.Helper()
	if _, err := e.db.Pool.Exec(e.ctx, query); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
}

func (e *env) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.Pool.QueryRow(e.ctx, query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) url(entry string) string {
	e.t.Helper()
	list, err := e.inbox.Entries(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, en := range list {
		if en.Name == entry {
			return en.GetUrl()
		}
	}
	e.t.Fatalf("there is no entry %s", entry)
	return ""
}

func (e *env) selfEdit(on bool) {
	e.t.Helper()
	if err := e.ctl.UpdateAgent(e.ctx, &svcv1.UpdateAgentRequest{AgentId: e.agent, EventId: ids.New("evt"), SelfEdit: &on,
		Requester: &svcv1.Requester{Actor: developer.Actor}}); err != nil {
		e.t.Fatal(err)
	}
}

func reasons(t *testing.T, err error) []string {
	t.Helper()
	var r *commits.Refused
	if !errors.As(err, &r) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	return r.Reasons
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
