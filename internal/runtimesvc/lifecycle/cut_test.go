// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle/sandboxfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

// world is an agent, what its sandbox needs, and one process of the runtime at a time. Every call that the process makes
// to the provider, the gateway, the api or a sandbox goes through call, where something may happen instead.
type world struct {
	*testing.T
	db        *database
	opts      lifecycle.Options
	kit       *kit
	clock     *clock
	gw        *gateway
	runs      *runsFake
	checks    *checksFake
	secrets   *secretsFake
	deleted   sync.Map // the agents that the api knows no more
	sandboxes *sandboxfake.Fake

	agent, copy, stop, request string

	// The process. Its life ends when it is cut, and when it is stopped.
	svc  *lifecycle.Service
	life context.Context
	end  context.CancelFunc

	mu     sync.Mutex
	secret string // the value of the agents' secrets
	calls  []string
	most   int
	at     nth
	came   int // the place of that call among the calls, once it has come
	what   func(ctx context.Context, w *world, do func() error) error

	// silent is a call that gets no answer until then.
	silent string
	until  time.Time

	// trouble is what may go wrong at any call.
	trouble func(ctx context.Context, name string, do func() error) error
}

// nth is a call of the process: the nth of that name, for some are made at the same time and come in any order.
type nth struct {
	name string
	n    int
}

var (
	errCut  = errors.New("the process has ended")
	errDown = status.Error(codes.Unavailable, "no answer")
)

// database is what the processes of a flow have in common. The one that is cut reads and writes nothing there.
type database struct {
	*pgxpool.Pool
	cut, silent atomic.Bool
}

func newDatabase(t *testing.T) *database {
	db := &database{}
	cfg, err := pgxpool.ParseConfig(pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	cfg.PrepareConn = func(ctx context.Context, _ *pgx.Conn) (bool, error) {
		if db.cut.Load() {
			return true, errCut
		}
		if db.silent.Load() {
			<-ctx.Done()
			return true, ctx.Err()
		}
		return true, nil
	}
	if db.Pool, err = pgxpool.NewWithConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := migrate.Apply(t.Context(), db.Pool, lifecycle.MigrationService, lifecycle.Migrations()); err != nil {
		t.Fatal(err)
	}
	return db
}

func newWorld(t *testing.T, db *database) *world {
	w := &world{T: t, db: db, kit: e2bKit(t), clock: &clock{t: time.Now().UTC().Truncate(time.Millisecond)},
		gw: &gateway{paused: map[string]bool{}}, runs: &runsFake{}, checks: &checksFake{}, secrets: &secretsFake{}, sandboxes: sandboxfake.New(),
		agent: ids.New("agt"), copy: ids.New("agt"), stop: ids.New("evt"), request: ids.New("evt")}
	t.Cleanup(w.sandboxes.Close)
	w.newSecret()
	run := w.kit.e2b.OnRun
	w.kit.e2b.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		switch cmd := argv[len(argv)-1]; {
		case strings.Contains(cmd, "paddockd sandbox"):
			return sandbox.RunResult{}, true
		case wakeFlag.MatchString(cmd):
			w.gw.hello(w.kit.e2b.Box(id).Metadata[sandboxlayout.AgentIDMetadata])
		}
		return run(id, user, argv)
	}
	w.opts = lifecycle.Options{
		Pool: db.Pool, Deployment: map[string]lifecycle.Instance{deployName: {Kind: "e2b"}}, Check: noChecks,
		Open: func(string, string) (lifecycle.Opened, error) {
			p := e2b.NewProvider("key", e2bfake.Domain, &http.Client{Transport: w}, releasefake.Releases())
			return lifecycle.Opened{Provider: p, Kind: "e2b", BaseImage: "paddock-claude-code"}, nil
		},
		Gateway:   svcv1.NewSandboxesClient(client{w, served{w.gw}}),
		Api:       svcv1.NewApiClient(client{w, served{apiFake{secrets: w.secrets, runs: w.runs, checks: w.checks, deleted: &w.deleted}}}),
		Sandboxes: w, Env: "test", Keys: testKeys(t), DaemonGatewayAddr: "gateway.example.com:443",
		ModelEndpoint: "https://models.example.com", Now: w.clock.Now,
		Timings: lifecycle.Timings{FilePoll: time.Millisecond, FileWait: 15 * time.Second},
	}
	w.start()
	return w
}

func (w *world) start() {
	svc, err := lifecycle.New(w.opts)
	if err != nil {
		w.Fatal(err)
	}
	w.svc = svc
	w.life, w.end = context.WithCancel(context.Background())
}

func (w *world) close() {
	w.end()
	w.svc.Close()
	w.db.cut.Store(false)
}

// restart has another process begin once the leases of the one that ended have run out.
func (w *world) restart() {
	w.close()
	w.advance(3 * time.Minute)
	w.start()
}

func (w *world) call(ctx context.Context, name string, do func() error) error {
	if w.db.cut.Load() {
		return errCut
	}
	w.mu.Lock()
	w.calls = append(w.calls, name)
	n, most, silent := len(w.calls), w.most, name == w.silent && w.clock.Now().Before(w.until)
	comes := w.at == nth{name, count(w.calls, name)}
	if comes {
		w.came = n
	}
	w.mu.Unlock()
	if most > 0 && n > most {
		w.kill()
		return errCut
	}
	if comes {
		return w.what(ctx, w, do)
	}
	if silent {
		return errDown
	}
	if w.trouble != nil {
		return w.trouble(ctx, name, do)
	}
	return do()
}

func (w *world) made() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.calls)
}

func count(calls []string, name string) (n int) {
	for _, c := range calls {
		if c == name {
			n++
		}
	}
	return n
}

// kill ends the process: nothing that it does arrives anywhere from now on.
func (w *world) kill() {
	w.db.cut.Store(true)
	w.end()
}

var boxID = regexp.MustCompile(`sbx\d+`)

func (w *world) RoundTrip(r *http.Request) (res *http.Response, err error) {
	name := r.Method + " " + boxID.ReplaceAllString(r.URL.Path, "-") + command(r)
	if strings.HasSuffix(name, "/") || strings.Contains(name, "//") {
		w.Errorf("a request for the sandbox without an id: %s", name)
	}
	err = w.call(r.Context(), name, func() error {
		res, err = w.kit.e2b.RoundTrip(r)
		return err
	})
	if a, answered := errors.AsType[*sandbox.Answer](err); answered {
		body := fmt.Sprintf(`{"code": %d, "message": %q}`, a.Status, a.Message)
		return &http.Response{StatusCode: a.Status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// command is what a request to run something in a sandbox runs.
func command(r *http.Request) string {
	if !strings.HasSuffix(r.URL.Path, "/Start") {
		return ""
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	for _, what := range []string{"sync", "sha256sum", "install", "supervise", "restart", "sandbox", "sh"} {
		if bytes.Contains(body, []byte(what)) {
			return " " + what
		}
	}
	return " " + string(body)
}

// client makes the calls of the process to another one.
type client struct {
	w  *world
	to grpc.ClientConnInterface
}

func (c client) Invoke(ctx context.Context, method string, in, out any, opts ...grpc.CallOption) error {
	return c.w.call(ctx, path.Base(method), func() error { return c.to.Invoke(ctx, method, in, out, opts...) })
}

func (c client) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (s grpc.ClientStream, err error) {
	err = c.w.call(ctx, path.Base(method), func() error {
		s, err = c.to.NewStream(ctx, desc, method, opts...)
		return err
	})
	return s, err
}

func (w *world) Conn(ctx context.Context, id string) (grpc.ClientConnInterface, error) {
	c, err := w.sandboxes.Conn(ctx, id)
	return client{w, c}, err
}

// served is the connection to a fake.
type served struct{ fake any }

func (s served) Invoke(ctx context.Context, method string, in, out any, _ ...grpc.CallOption) error {
	got := reflect.ValueOf(s.fake).MethodByName(path.Base(method)).Call([]reflect.Value{reflect.ValueOf(ctx), reflect.ValueOf(in)})
	if err, _ := got[1].Interface().(error); err != nil {
		return err
	}
	proto.Merge(out.(proto.Message), got[0].Interface().(proto.Message))
	return nil
}

func (served) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.ErrUnsupported
}

func (w *world) boxes(agent string) []*e2bfake.Box {
	found, err := w.kit.e2b.Provider().List(context.Background(), map[string]string{sandboxlayout.AgentIDMetadata: agent})
	if err != nil {
		w.Fatal(err)
	}
	var out []*e2bfake.Box
	for _, id := range found {
		out = append(out, w.kit.e2b.Box(id))
	}
	return out
}

// advance lets time pass. E2B pauses a sandbox whose run ends.
func (w *world) advance(d time.Duration) {
	w.clock.Advance(d)
	w.kit.e2b.Advance(d)
	for _, agent := range []string{w.agent, w.copy} {
		for _, b := range w.boxes(agent) {
			if !b.EndAt.After(w.clock.Now()) {
				w.kit.e2b.Expire(b.ID)
			}
		}
	}
}

// do makes a request and lets time pass until nothing is left to do. Another process follows one that ended, and the
// caller repeats a request that was not answered.
func (w *world) do(request func(w *world) error) error {
	err := request(w)
	for i := 0; i < 400 && (w.most == 0 || w.made() <= w.most); i++ {
		w.svc.Tick(w.life)
		w.svc.Wait()
		if w.life.Err() != nil {
			w.restart()
			continue
		}
		if repeats(err) {
			w.advance(time.Minute)
			err = request(w)
			continue
		}
		at, waits, e := w.svc.Waits(context.Background())
		if e != nil {
			w.Fatal(e)
		}
		if !waits {
			return err
		}
		w.advance(max(0, at.Sub(w.clock.Now())))
	}
	w.Errorf("it does not come to rest; the last calls: %v", w.calls[max(0, len(w.calls)-20):])
	return err
}

func repeats(err error) bool {
	if _, refused := errors.AsType[*lifecycle.RunRefusedError](err); err == nil || refused || status.Code(err) == codes.NotFound {
		return false
	}
	for _, final := range []error{lifecycle.ErrNotFound, lifecycle.ErrLost, lifecycle.ErrNotLost, lifecycle.ErrInvalid} {
		if errors.Is(err, final) {
			return false
		}
	}
	return true
}

func (w *world) newSecret() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.secret = "dummy-" + ids.New("sec")
	w.secrets.set(deployToken(w.secret), &svcv1.SandboxSecret{Name: "PLAIN", Value: w.secret})
}

// change gives the agents another secret as the api does: it writes it down, and then has the sandboxes read it.
func (w *world) change() error {
	w.newSecret()
	ctx := context.Background()
	return errors.Join(w.svc.SetSecrets(ctx, w.agent), w.svc.SetSecrets(ctx, w.copy))
}

// current says whether a sandbox has the agents' secrets as they stand, and nothing of what they came in.
func (w *world) current(b *e2bfake.Box) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	root := w.kit.root(b.ID)
	left, _ := filepath.Glob(filepath.Join(root, sandboxlayout.CredentialsDir, "*"))
	got, err := secretenv.Read(secretenv.Path(root))
	return err == nil && got.Vars()["PLAIN"] == w.secret && b.Rules["metrics.example.com"]["X-Api-Key"] == w.secret && left == nil
}

// state is what is left of an agent: what a client sees, its sandboxes at the provider, and what its log was told.
func (w *world) state(agent string) string {
	ctx := context.Background()
	states, err := w.svc.SandboxStates(ctx, []string{agent})
	if err != nil {
		w.Fatal(err)
	}
	r, err := w.svc.View(ctx, agent)
	if err != nil {
		w.Fatal(err)
	}
	out := cmp.Or(states[agent], "none")
	boxes := w.boxes(agent)
	if len(boxes) == 0 {
		out += ", no sandbox"
	}
	for _, b := range boxes {
		out += ", " + b.State
		if r == nil || r.SandboxID != b.ID {
			out += " but not known"
		}
		if states[agent] == lifecycle.Awake && b.State == e2b.StateRunning && !w.current(b) {
			out += " with other secrets"
		}
	}
	w.gw.mu.Lock()
	defer w.gw.mu.Unlock()
	if r != nil && (states[agent] == "" || r.OpID != "" || r.Owed > 0) {
		out += ", left as it is"
	}
	if w.gw.fork.holds[agent] != "" {
		out += ", held"
	}
	if w.gw.paused[agent] && states[agent] == lifecycle.Awake {
		out += ", hears nothing"
	}
	if r != nil && r.RunStartedAt.IsZero() == (r.State == lifecycle.Awake) {
		out += ", counted wrongly"
	}
	if w.gw.unknown(agent) != nil {
		out += ", purged"
	}
	var told []string
	for _, e := range w.gw.logs[agent] {
		d := e.GetData()
		why := d.GetAgentSandboxWoke().GetTrigger() + d.GetAgentSandboxRebooted().GetReason() + d.GetAgentSandboxFailed().GetReason()
		told = append(told, strings.TrimSpace(strings.TrimPrefix(e.GetType(), "agent.sandbox.")+" "+why))
	}
	if len(told) > 0 {
		out += ": " + strings.Join(told, ", ")
	}
	return out
}

const silence = 10 * time.Minute

type happening struct {
	name string
	do   func(ctx context.Context, w *world, do func() error) error
}

// happenings are what may happen at a call. What is said before the colon is how flow.ends calls it.
var happenings = []happening{
	{"cut: the process ends before it", func(_ context.Context, w *world, _ func() error) error {
		w.kill()
		return errCut
	}},
	{"cut: the process ends after it", func(_ context.Context, w *world, do func() error) error {
		do()
		w.kill()
		return errCut
	}},
	{"cut: the process is stopped", func(ctx context.Context, w *world, do func() error) error {
		w.end()
		svc, stopped := w.svc, make(chan struct{})
		go func() {
			svc.Close()
			close(stopped)
		}()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stopped:
			return do()
		}
	}},
	{"error: once", func(context.Context, *world, func() error) error { return errDown }},
	{"error: for " + silence.String(), func(_ context.Context, w *world, _ func() error) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.silent, w.until = w.at.name, w.clock.Now().Add(silence)
		return errDown
	}},
	{"delete", func(_ context.Context, w *world, do func() error) error {
		return errors.Join(w.delete(w.agent), do())
	}},
	{"delete the copy", func(_ context.Context, w *world, do func() error) error {
		return errors.Join(w.delete(w.copy), do())
	}},
	{"message", func(_ context.Context, w *world, do func() error) error {
		w.svc.Wake(context.Background(), w.agent, "inbox", "")
		return do()
	}},
	{"new secrets", func(_ context.Context, w *world, do func() error) error { return errors.Join(w.change(), do()) }},
}

// flow is one of the things that a sandbox goes through: a request, and how it ends. ends has the ends that are not the
// same, by what happens, or by what happens at which call.
type flow struct {
	name        string
	before, ask func(w *world) error
	end         string
	ends        map[string]string
}

const (
	deleted = "none, no sandbox, purged"
	pause   = " at POST /sandboxes/-/pause"

	copied     = " | copy awake, running: woke fork"
	copyLost   = " | copy lost, no sandbox: lost"
	forkedFrom = "sleeping, paused: rebooted cold_boot, slept"
)

var flows = []flow{
	{"a first message", nothing, (*world).wake, "awake, running: woke message", nil},
	{"a wake", all((*world).wake, (*world).sleep), (*world).wake, "awake, running: woke message", nil},
	{"a wake that fails at first", all((*world).wake, (*world).sleep, failOnce), (*world).wake, "awake, running: woke message", nil},
	{"a wake to an older snapshot", all((*world).wake, (*world).sleep, (*world).wake, (*world).sleep, func(w *world) error {
		return os.WriteFile(wakeFile(w.kit.root(w.boxes(w.agent)[0].ID)), []byte("1"), 0o644)
	}), (*world).wake, "awake, running: rolled_back", nil},
	{"a refused wake", all((*world).wake, (*world).sleep, refuse), (*world).wake, "sleeping, paused: failed refused", map[string]string{
		"error at AllowUse":             "awake, running: woke message",
		"message at AppendSandboxEvent": "sleeping, paused: failed refused, failed refused",
	}},
	{"a sleep", (*world).wake, (*world).sleep, "sleeping, paused: slept", map[string]string{
		"error" + pause: "awake, running",
		"message":       "awake, running: slept, woke inbox",
	}},
	{"a rotation", all(func(w *world) error {
		w.kit.e2b.SetCap(time.Hour)
		return nil
	}, (*world).wake), later(56 * time.Minute), "awake, running", nil},
	{"a renewal", (*world).wake, later(31 * time.Minute), "awake, running", nil},
	{"a reboot", (*world).wake, (*world).reboot, "awake, running: rebooted daemon_hung", nil},
	{"a reboot too many", all((*world).wake, (*world).reboot, (*world).reboot, (*world).reboot), (*world).reboot,
		"sleeping, paused: failed daemon_hung", map[string]string{"message": "awake, running: failed daemon_hung, woke inbox"}},
	{"a loss", (*world).wake, lose, "lost, no sandbox: lost", nil},
	{"a loss that a wake finds", all((*world).wake, (*world).sleep, lose), (*world).wake, "lost, no sandbox: lost", nil},
	{"a recreate", all((*world).wake, lose), (*world).recreate, "awake, running: recreated", nil},
	{"a refused recreate", all((*world).wake, lose, refuse), (*world).recreate, "lost, no sandbox: failed refused", map[string]string{
		"cut":               "lost, no sandbox: failed refused, failed refused",
		"error at AllowUse": "awake, running: recreated",
	}},
	{"a delete", (*world).wake, (*world).remove, deleted, nil},
	{"a fork", (*world).wake, (*world).fork, forkedFrom + copied, nil},
	{"a fork of a sleeping agent", all((*world).wake, (*world).sleep), (*world).fork, "sleeping, paused: rebooted cold_boot" + copied, nil},
	{"a fork that fails", all((*world).wake, func(w *world) error {
		w.sandboxes.Sandbox(w.boxes(w.agent)[0].ID).SetTree([][]byte{[]byte("ho")}, nil, errors.New("too large"))
		return nil
	}), (*world).fork, forkedFrom + copyLost, nil},
}

// all does one request after the other.
func all(requests ...func(w *world) error) func(w *world) error {
	return func(w *world) error {
		for _, r := range requests {
			if err := w.do(r); err != nil {
				return err
			}
		}
		return nil
	}
}

func nothing(*world) error { return nil }

func later(d time.Duration) func(w *world) error {
	return func(w *world) error {
		w.advance(d)
		return nil
	}
}

func lose(w *world) error {
	for _, b := range w.boxes(w.agent) {
		w.kit.e2b.Delete(b.ID)
	}
	w.advance(11 * time.Minute)
	return nil
}

func refuse(w *world) error {
	w.checks.set("no", nil)
	return nil
}

func failOnce(w *world) error {
	run, failed := w.kit.e2b.OnRun, false
	w.kit.e2b.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		if !failed && wakeFlag.MatchString(argv[len(argv)-1]) {
			failed = true
			return sandbox.RunResult{ExitCode: 1, Stderr: "it did not start"}, true
		}
		return run(id, user, argv)
	}
	return nil
}

func (w *world) wake() error { return w.svc.Wake(w.life, w.agent, "message", "") }

func (w *world) sleep() error { return w.rest(w.agent) }

// rest is what the gateway decides: from then on it delivers nothing to the agent.
func (w *world) rest(agent string) error {
	w.gw.mu.Lock()
	defer w.gw.mu.Unlock()
	err := w.svc.Sleep(context.Background(), agent)
	if err == nil {
		w.gw.paused[agent] = true
	}
	return err
}

func (w *world) reboot() error { return w.svc.Reboot(w.life, w.agent, "daemon_hung") }

func (w *world) recreate() error { return w.replace(w.agent, w.request) }

func (w *world) replace(agent, request string) error {
	ctx, cancel := context.WithTimeout(w.life, time.Second)
	defer cancel()
	by := &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: proto.String("u1")}}
	return w.svc.RecreateSandbox(ctx, agent, request, by)
}

func (w *world) fork() error { return w.svc.ForkAgent(w.life, w.agent, w.copy, w.request, w.stop) }

func (w *world) remove() error { return w.delete(w.agent) }

// delete is what the api does with a deleted agent.
func (w *world) delete(agent string) error {
	err := w.svc.DeleteSandbox(context.Background(), agent)
	if err == nil {
		w.deleted.Store(agent, true)
	}
	return err
}

// states is the state of the agent, and of its copy if there is one.
func (w *world) states() string {
	out, other := w.state(w.agent), w.state(w.copy)
	if other == "none, no sandbox" {
		return out
	}
	return out + " | copy " + other
}

// may lists how the flow may end when what happens at the last one of these calls.
func (f flow) may(what string, calls []string) []string {
	what, how, _ := strings.Cut(what, ":")
	call, before := calls[len(calls)-1], calls[:len(calls)-1]
	if end := cmp.Or(f.ends[what+" at "+call], f.ends[what]); end != "" {
		return []string{end}
	}
	source, _, forks := strings.Cut(f.end, " | ")
	copied := strings.TrimPrefix(f.end, source)
	begun, complete := slices.Contains(before, "BeginFork"), slices.Contains(before, "WriteTree")
	was, stopped := "awake, running", source
	if !strings.HasSuffix(source, "slept") {
		if was = "sleeping, paused"; !slices.Contains(calls, "AppendSandboxEvent") {
			stopped = was
		}
	}
	switch {
	case what == "delete" && !forks:
		return []string{deleted}
	case what == "delete" && !begun:
		return []string{deleted, deleted + copyLost}
	case what == "delete" && !complete:
		return []string{deleted + copyLost, deleted + copied}
	case what == "delete":
		return []string{deleted + copied}
	case what == "delete the copy" && !begun:
		return []string{was + " | copy " + deleted}
	case what == "delete the copy":
		return []string{source + " | copy " + deleted}
	case what == "message" && forks:
		return []string{strings.Replace(source, "sleeping, paused", "awake, running", 1) + ", woke inbox" + copied}
	case what == "cut" && begun && !complete:
		return []string{stopped + copyLost}
	case what == "error" && begun && !complete && how != " once":
		return []string{stopped + copyLost, source + copyLost, f.end}
	case what == "error" && begun && !complete:
		return []string{stopped + copyLost, f.end}
	}
	return []string{f.end}
}

// run lets the flow go on to its end, while something happens at one of its calls.
func (f flow) run(t *testing.T, db *database, what func(context.Context, *world, func() error) error, at nth, most int) *world {
	if _, err := db.Exec(t.Context(), `TRUNCATE runtime_sandboxes, runtime_usage_runs`); err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, db)
	if err := w.do(f.before); err != nil {
		t.Fatalf("before: %v", err)
	}
	w.gw.logs, w.calls = nil, nil
	w.what, w.at, w.most = what, at, most
	w.do(f.ask)
	return w
}

// credential checks that the sandbox can still reach the gateway after a time.
func (w *world) credential(b *e2bfake.Box, after time.Duration) error {
	token := strings.TrimPrefix(b.Rules["gateway.example.com"]["Authorization"], "Bearer ")
	_, err := w.opts.Keys.Verify(token, signedtoken.AudienceGateway, w.clock.Now().Add(after))
	return err
}

// goOn lets each agent that is left sleep and wake, and says what is wrong: nothing of what happened may show then.
func (w *world) goOn() (wrong []string) {
	w.at, w.most, w.silent = nth{}, 0, ""
	w.checks.set("", nil)
	for _, agent := range []string{w.agent, w.copy} {
		w.agent, w.gw.logs = agent, nil
		want := "awake, running: woke message"
		switch state, _, _ := strings.Cut(w.state(agent), ","); state {
		case lifecycle.Lost:
			continue
		case "none":
			if _, gone := w.deleted.Load(agent); !gone {
				continue
			}
			want = deleted
		case lifecycle.Awake:
			boxes := w.boxes(agent)
			if len(boxes) == 0 {
				wrong = append(wrong, "it is awake without a sandbox")
				continue
			}
			if err := w.credential(boxes[0], 29*time.Minute); err != nil {
				wrong = append(wrong, "its credentials were not renewed: "+err.Error())
			}
			want = "awake, running: slept, woke message"
			w.do((*world).sleep)
		}
		w.do((*world).wake)
		if got := w.state(agent); got != want {
			wrong = append(wrong, got)
		}
	}
	return append(wrong, w.usage()...)
}

// usage says which runs that the api was told of an agent overlap or go backwards.
func (w *world) usage() (wrong []string) {
	last := map[string]*svcv1.RecordSandboxRunRequest{}
	for _, r := range w.runs.got() {
		before := last[r.GetAgentId()]
		if from := r.GetStartedAt().AsTime(); !proto.Equal(before, r) &&
			(before.GetEndedAt().AsTime().After(from) || !from.Before(r.GetEndedAt().AsTime())) {
			wrong = append(wrong, fmt.Sprintf("the api got the run %v after %v", r, before))
		}
		last[r.GetAgentId()] = r
	}
	return wrong
}

// TestACutAtEveryCall runs each flow as it is, and then again for each call that it makes, with something happening there.
func TestACutAtEveryCall(t *testing.T) {
	for _, f := range flows {
		for _, h := range happenings {
			if h.name == "delete the copy" && !strings.Contains(f.end, "copy") {
				continue
			}
			t.Run(f.name+"/"+h.name, func(t *testing.T) {
				t.Parallel()
				db := newDatabase(t)
				w := f.run(t, db, nil, nth{}, 0)
				if got := w.states(); got != f.end {
					t.Fatalf("it ends as\n%s\nwant\n%s", got, f.end)
				}
				w.close()
				calls, most := w.calls, 2*len(w.calls)+35
				lasts := strings.HasSuffix(h.name, silence.String())
				if lasts {
					most += 3 * int(silence/(5*time.Second))
				}
				for i, name := range calls {
					at := nth{name, count(calls[:i+1], name)}
					if lasts && at.n > 1 {
						continue
					}
					w := f.run(t, db, h.do, at, most)
					if w.came == 0 {
						t.Errorf("%v did not come; the calls: %v", at, w.calls)
						w.close()
						continue
					}
					got, may := w.states(), f.may(h.name, w.calls[:w.came])
					if !slices.Contains(may, got) {
						t.Errorf("at %v it ends as\n%s\nwant\n%s", at, got, strings.Join(may, "\nor\n"))
					}
					if wrong := w.goOn(); wrong != nil {
						t.Errorf("at %v it ends as\n%s\nand then\n%s", at, got, strings.Join(wrong, "\n"))
					}
					w.close()
				}
			})
		}
	}
}

func TestUpkeepWhileTheGatewayIsAway(t *testing.T) {
	w := newWorld(t, newDatabase(t))
	w.kit.e2b.SetCap(time.Hour)
	if err := w.do(all((*world).wake, (*world).sleep)); err != nil {
		t.Fatal(err)
	}
	w.gw.logs = nil
	w.gw.failStage(errDown)
	if err := w.wake(); err != nil {
		t.Fatal(err)
	}
	w.svc.Wait()
	w.gw.failIdle(errDown)
	before := w.boxes(w.agent)[0].StartedAt
	for minutes := 0; minutes <= 120; minutes += 5 {
		w.svc.Tick(w.life)
		w.svc.Wait()
		b := w.boxes(w.agent)[0]
		if err := w.credential(b, 0); err != nil || b.State != e2b.StateRunning {
			t.Fatalf("after %d minutes the sandbox is %s, its credential: %v", minutes, b.State, err)
		}
		if minutes == 30 {
			if err := os.WriteFile(wakeFile(w.kit.root(b.ID)), []byte("1"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		w.advance(5 * time.Minute)
	}
	if b := w.boxes(w.agent)[0]; !b.StartedAt.After(before) {
		t.Fatalf("the sandbox was not rotated: %+v", b)
	}
	if got := w.state(w.agent); got != "sleeping, running, left as it is" {
		t.Fatalf("before the gateway is back: %s", got)
	}
	w.gw.failStage(nil)
	w.gw.failIdle(nil)
	if err := w.do(nothing); err != nil {
		t.Fatal(err)
	}
	if got := w.state(w.agent); got != "awake, running: woke message, rolled_back" {
		t.Fatalf("after the gateway is back: %s", got)
	}
	w.close()
}

func TestALeaseThatCannotBeRenewedEndsInTime(t *testing.T) {
	for name, renew := range map[string]time.Duration{"the database does not answer": 100 * time.Millisecond, "the next try is later": time.Hour} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, newDatabase(t))
			w.close()
			w.opts.Now, w.opts.Timings.LeaseRenew = nil, renew
			w.start()
			defer w.close()
			w.db.silent.Store(true)
			ctx, cancel := context.WithTimeout(t.Context(), wait)
			defer cancel()
			until := time.Now().Add(500 * time.Millisecond)
			if err := w.svc.HoldLease(ctx, w.agent, until); ctx.Err() != nil || time.Now().Before(until) {
				t.Errorf("the lease until %s ended at %s: %v", until, time.Now(), err)
			}
		})
	}
}

func TestAStepEndsWithItsLease(t *testing.T) {
	w := newWorld(t, newDatabase(t))
	w.close()
	w.opts.Timings.LeaseRenew = 10 * time.Millisecond
	w.start()
	ended := false
	w.at, w.what = nth{"PUT /sandboxes/-/network", 1}, func(ctx context.Context, w *world, do func() error) error {
		w.db.cut.Store(true)
		defer w.db.cut.Store(false)
		for deadline := time.Now().Add(wait); !ended && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			w.clock.Advance(time.Minute)
			ended = ctx.Err() != nil
		}
		return errors.Join(ctx.Err(), do())
	}
	if err := w.do((*world).wake); err != nil {
		t.Fatal(err)
	}
	if got := w.state(w.agent); !ended || got != "awake, running: woke message" {
		t.Fatalf("the step of a process without its database ended: %v, then %s", ended, got)
	}
	w.close()
}
