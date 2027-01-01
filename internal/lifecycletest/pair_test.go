// SPDX-License-Identifier: AGPL-3.0-only

package lifecycletest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon"
	daemonlink "github.com/wenfengwang/paddock/internal/daemon/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease/releasefake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	rtservice "github.com/wenfengwang/paddock/internal/runtimesvc/service"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

var (
	errCut  = errors.New("the process has ended")
	errDown = status.Error(codes.Unavailable, "no answer")
)

// pair is the gateway and the runtime of an agent whose sandbox has a paddockd. Each call from one to the other that changes
// something goes through call, where there may be trouble.
type pair struct {
	*testing.T
	db      *storetest.DB
	keys    signedtoken.Keys
	cloud   *e2bfake.Fake
	secrets secretsFake
	agent   string

	gw *gwservice.Service
	rt *rtservice.Service

	mu      sync.Mutex
	said    strings.Builder // what the two logged
	skipped time.Duration
	gateway *side
	runtime *side
	daemons map[string]*paddockd
	calls   []string
	at      string // the call at which there is trouble
	trouble func(p *pair, asks, asked *side, do func() error) error
	resumed func(d *paddockd) // what a paddockd does as soon as its sandbox runs again
	sent    []string
	sending atomic.Int64
}

// side is a process of one of the two.
type side struct {
	dead atomic.Bool
	cut  *storetest.Cut
	grpc *grpc.Server
	conn *grpc.ClientConn
	stop func()
}

// kill ends a process: from now on nothing that it does arrives anywhere.
func (s *side) kill() {
	if !s.dead.Swap(true) {
		s.cut.After(0)
		go s.grpc.Stop()
	}
}

func newPair(t *testing.T) *pair {
	p := &pair{T: t, db: storetest.Open(t), keys: credentialKey(t), cloud: e2bfake.New(), agent: ids.New("agt"), daemons: map[string]*paddockd{}}
	t.Cleanup(p.cloud.Close)
	p.cloud.OnRun = p.supervise
	p.startGateway()
	p.startRuntime()
	return p
}

func (p *pair) end() {
	for _, d := range p.paddockds() {
		d.freeze()
	}
	for _, s := range []*side{p.gateway, p.runtime} {
		s.kill()
		s.stop()
	}
	if p.Failed() {
		p.Logf("the calls: %v; what the two logged:\n%s", p.calls, &p.said)
	}
}

func (p *pair) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.said.Write(b)
}

func (p *pair) now() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Add(p.skipped)
}

func (p *pair) advance(d time.Duration) {
	p.mu.Lock()
	p.skipped += d
	p.mu.Unlock()
	p.cloud.Advance(d)
}

// begin gives a process its database and its address.
func (p *pair) begin(register func(grpc.ServiceRegistrar), pool interface{ Close() }, cut *storetest.Cut, stop func(context.Context) error) *side {
	s := &side{cut: cut, grpc: server.NewGRPCServer(slog.New(slog.DiscardHandler))}
	lis := bufconn.Listen(1 << 20)
	register(s.grpc)
	go s.grpc.Serve(lis)
	s.conn = dial(p.T, lis)
	s.stop = func() {
		s.grpc.Stop()
		s.conn.Close()
		_ = stop(context.Background())
		pool.Close()
	}
	return s
}

func (p *pair) startGateway() {
	pool, cut := p.db.CutPool(p.T)
	toRuntime := &between{p: p, to: &p.runtime}
	gw, err := gwservice.New(context.Background(), gwservice.Deps{Pool: pool, Api: apiFake{}, Runtime: svcv1.NewRuntimeClient(toRuntime),
		RuntimeKeys: p.keys.Verifier, Now: p.now, Log: slog.New(slog.NewTextHandler(p, nil))}, gwservice.Config{DaemonRelease: &linkv1.DaemonRelease{Version: "0.1.0"}})
	if err != nil {
		p.Fatal(err)
	}
	s := p.begin(func(g grpc.ServiceRegistrar) {
		gw.Register(&host.Servers{HTTP: http.NewServeMux(), Internal: g, Daemon: g})
	}, pool, cut, gw.Stop)
	toRuntime.from = s
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gw, p.gateway = gw, s
}

func (p *pair) startRuntime() {
	pool, cut := p.db.CutPool(p.T)
	toGateway := &between{p: p, to: &p.gateway}
	providers := rtservice.NewProviders(rtservice.Daemons{}, nil)
	providers.Local = e2b.NewProvider("key", e2bfake.Domain, &http.Client{Transport: p}, releasefake.Releases())
	rt, err := rtservice.New(context.Background(), rtservice.Deps{Pool: pool, Providers: providers,
		Instances: []config.SandboxProvider{{Name: "e2b", Kind: config.SandboxLocal, IdleSleepSeconds: 600}},
		Gateway:   svcv1.NewSandboxesClient(toGateway), Api: apiFake{secrets: &p.secrets}, Keys: p.keys, Now: p.now, Log: slog.New(slog.NewTextHandler(p, nil))},
		rtservice.Config{Env: "test", Daemons: rtservice.Daemons{GatewayAddr: "gateway.example.com:443"}})
	if err != nil {
		p.Fatal(err)
	}
	s := p.begin(func(g grpc.ServiceRegistrar) { rt.Register(&host.Servers{Internal: g}) }, pool, cut, rt.Stop)
	toGateway.from = s
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rt, p.runtime = rt, s
}

// between carries the calls of a process to the other one.
type between struct {
	p    *pair
	from *side
	to   **side
}

func (b *between) Invoke(ctx context.Context, method string, in, out any, opts ...grpc.CallOption) error {
	b.p.mu.Lock()
	to := *b.to
	b.p.mu.Unlock()
	do := func() error {
		if b.from != nil && b.from.dead.Load() {
			return errCut
		}
		return to.conn.Invoke(ctx, method, in, out, opts...)
	}
	switch name := path.Base(method); name {
	case "GetSandboxStates", "ListAwakeSandboxes", "ProbeSandbox":
		return do()
	default:
		return b.p.call(name, b.from, to, do)
	}
}

func (*between) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.ErrUnsupported
}

func (p *pair) call(name string, asks, asked *side, do func() error) error {
	p.mu.Lock()
	n := 1
	for slices.Contains(p.calls, fmt.Sprint(name, " ", n)) {
		n++
	}
	name = fmt.Sprint(name, " ", n)
	p.calls = append(p.calls, name)
	p.mu.Unlock()
	if name == p.at {
		return p.trouble(p, asks, asked, do)
	}
	return do()
}

// RoundTrip is what the runtime asks of the cloud. While a sandbox is paused its paddockd stands still.
func (p *pair) RoundTrip(r *http.Request) (*http.Response, error) {
	id := boxID.FindString(r.URL.Path)
	p.mu.Lock()
	d := p.daemons[id]
	p.mu.Unlock()
	if d != nil && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause") {
		d.supervised.Store(false)
		d.freeze()
	}
	res, err := p.cloud.RoundTrip(r)
	if d != nil && p.resumed != nil && strings.HasSuffix(r.URL.Path, "/connect") {
		p.resumed(d)
	}
	return res, err
}

var (
	boxID    = regexp.MustCompile(`sbx\d+`)
	wakeFlag = regexp.MustCompile(sandboxlayout.WakeIDEnv + `=(\S+) .*--wake=(\d+)`)
)

// supervise is the command with which the runtime starts paddockd in a sandbox.
func (p *pair) supervise(id, _ string, argv []string) (sandbox.RunResult, bool) {
	m := wakeFlag.FindStringSubmatch(argv[len(argv)-1])
	if m == nil {
		return sandbox.RunResult{}, false
	}
	wake, _ := strconv.ParseInt(m[2], 10, 64)
	found, err := daemon.SwapWake(daemon.Paths{Root: p.cloud.Root(id)}, wake, m[1])
	if err != nil {
		p.Error(err)
	}
	p.mu.Lock()
	d := p.daemons[id]
	if d == nil {
		d = p.newDaemon(p.cloud.Root(id))
		p.daemons[id] = d
	}
	p.mu.Unlock()
	d.thaw()
	d.supervised.Store(true)
	return sandbox.RunResult{Stdout: fmt.Sprintf("supervisor started\nwake=%d\n", found)}, true
}

// paddockd says hello, has nothing that runs, and does each message in a turn of its own.
type paddockd struct {
	p          *pair
	root       string
	link       *daemonlink.Client
	known      map[string]bool
	tokens     []string // the agent's secret TOKEN, as it was found for each message
	welcomes   []daemonlink.Welcome
	freeze     func()
	supervised atomic.Bool // since the last pause
}

func (p *pair) newDaemon(root string) *paddockd {
	d := &paddockd{p: p, root: root, known: map[string]bool{}, freeze: func() {}}
	d.link = daemonlink.New(daemonlink.Config{Client: linkv1.NewDaemonGatewayClient(d), Log: slog.New(slog.DiscardHandler),
		Hello: &linkv1.Hello{AgentId: p.agent, DaemonVersion: "0.1.0", InstanceId: ids.New("dmn"), Start: linkv1.Start_START_FIRST_BOOT}})
	return d
}

func (*paddockd) Invoke(context.Context, string, any, any, ...grpc.CallOption) error {
	return errors.ErrUnsupported
}

func (d *paddockd) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	token, err := d.p.keys.Issue(signedtoken.AudienceGateway, d.p.agent, "prj_1", d.p.now(), d.p.now().Add(time.Hour))
	if err != nil {
		return nil, err
	}
	d.p.mu.Lock()
	conn := d.p.gateway.conn
	d.p.mu.Unlock()
	return conn.NewStream(signedtoken.WithBearer(ctx, token), desc, method, opts...)
}

func (d *paddockd) thaw() {
	d.freeze()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.link.Run(ctx, d.hears)
	}()
	d.freeze = func() {
		cancel()
		<-done
	}
}

func (d *paddockd) hears(in daemonlink.Inbound) {
	switch x := in.(type) {
	case daemonlink.Welcome:
		d.welcomes = append(d.welcomes, x)
		for _, s := range x.Sessions {
			d.does(s.GetSessionId(), s.GetQueued()...)
		}
	case daemonlink.Frame:
		if s := x.Frame.GetSessionChanged().GetSession(); s != nil {
			d.does(s.GetSessionId(), s.GetQueued()...)
		}
		if r := x.Frame.GetRequest(); r != nil {
			d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{RequestId: r.GetRequestId(),
				Outcome: &linkv1.Reply_Result{Result: &linkv1.QueryResult{Result: &linkv1.QueryResult_Work{Work: &linkv1.Work{}}}}}}})
		}
	}
}

func (d *paddockd) does(session string, queued ...*linkv1.Queued) {
	for _, q := range queued {
		if d.known[q.GetEventId()] {
			continue
		}
		d.known[q.GetEventId()] = true
		secrets, err := secretenv.Read(secretenv.Path(d.root))
		if err != nil {
			d.p.Error(err)
		}
		d.tokens = append(d.tokens, secrets.Vars()["TOKEN"])
		turn, thread := ids.New("trn"), "main"
		var events []*linkv1.Event
		for _, e := range []struct{ typ, data string }{
			{"session.turn.started", `{"origin":"user","triggers":[]}`},
			{"message.accepted", `{"messageId":"` + q.GetMessage().GetId() + `"}`},
			{"session.turn.ended", `{"outcome":"completed"}`},
		} {
			events = append(events, &linkv1.Event{Id: ids.New("evt"), Type: e.typ, SessionId: &session, ThreadId: &thread, TurnId: &turn, Cause: &q.EventId,
				Actor: &corev1.Actor{Kind: "agent"}, OccurredAt: corejson.FormatTime(d.p.now()), Data: storetest.Data(e.typ, e.data)})
		}
		if err := d.link.Store(events...); err != nil {
			d.p.Error(err)
		}
	}
}

// send is an app that sends a message, again and again until it has an answer.
func (p *pair) send(text string) {
	p.mu.Lock()
	p.sent = append(p.sent, text)
	p.mu.Unlock()
	p.sending.Add(1)
	go func() {
		defer p.sending.Add(-1)
		m := &corev1.Message{Id: ids.New("msg"), Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}}
		for deadline := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
			p.mu.Lock()
			gw := p.gw
			p.mu.Unlock()
			_, err := gw.Inbox().Send(context.Background(), inbox.Send{AgentID: p.agent, Target: inbox.Target{ExternalID: ptr("work")}, Message: m, Actor: user.Actor})
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				p.Errorf("the message %q is not taken: %v", text, err)
				return
			}
		}
	}()
}

// settle lets time pass until the sandbox sleeps and nobody has anything to do. A process that ended is followed by another
// one, when the lease of its step has run out.
func (p *pair) settle() {
	p.Helper()
	ctx := context.Background()
	for range 300 {
		if p.gateway.dead.Load() {
			p.gateway.stop()
			p.advance(time.Minute)
			p.startGateway()
		}
		if p.runtime.dead.Load() {
			p.runtime.stop()
			p.advance(3 * time.Minute)
			p.startRuntime()
		}
		p.connected()
		p.beat()
		life := p.gw.Lifecycle()
		_ = life.SleepSweep(ctx)
		_ = life.WakeSweep(ctx)
		_ = life.HangSweep(ctx)
		p.rt.Lifecycle().Tick(ctx)
		p.rt.Lifecycle().Wait()
		if p.sending.Load() == 0 && p.alive() &&
			p.count(`SELECT count(*) FROM runtime_sandboxes WHERE agent_id = $1 AND due_at IS NOT NULL`) == 0 &&
			p.count(`SELECT count(*) FROM gw_view_objects WHERE agent_id = $1 AND open AND kind = 'item'`) == 0 {
			return
		}
		p.advance(time.Minute)
	}
	p.Fatal("it does not come to rest")
}

// connected waits for each paddockd that supervise has let go on since its sandbox was paused, if the runtime has written
// down that its files are those of this run.
func (p *pair) connected() {
	p.Helper()
	for id, d := range p.paddockds() {
		runs := func() bool {
			b := p.cloud.Box(id)
			return d.supervised.Load() && b != nil && b.State == e2b.StateRunning &&
				p.count(`SELECT count(*) FROM runtime_sandboxes WHERE agent_id = $1 AND record ? 'stale'`) == 0
		}
		for deadline := time.Now().Add(wait); !d.link.Connected() && p.alive() && runs(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				p.Fatal("paddockd does not connect")
			}
		}
	}
}

func (p *pair) alive() bool { return !p.gateway.dead.Load() && !p.runtime.dead.Load() }

// paddockds has the paddockd of each sandbox.
func (p *pair) paddockds() map[string]*paddockd {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.daemons)
}

// beat is what the gateway writes of a connected paddockd every 15 seconds, for all of the time that settle lets pass.
func (p *pair) beat() {
	p.Helper()
	if _, err := p.db.Pool.Exec(context.Background(), `UPDATE gw_links SET last_heard = $2 WHERE agent_id = $1 AND disconnected_since IS NULL`, p.agent, p.now()); err != nil {
		p.Fatal(err)
	}
}

func (p *pair) count(query string) (n int) {
	p.Helper()
	if err := p.db.Pool.QueryRow(context.Background(), query, p.agent).Scan(&n); err != nil {
		p.Fatal(err)
	}
	return n
}

// check says whether each message was done once, whether the log tells of each time that the sandbox was awake, and whether
// there is one sandbox, which sleeps.
func (p *pair) check() {
	p.Helper()
	events, _, err := p.db.Store(eventstore.Options{}).Log(p.agent).Read(context.Background(), eventstore.ReadOptions{Limit: 1000})
	if err != nil {
		p.Fatal(err)
	}
	var sandbox, done []string
	texts := map[string]string{}
	for _, e := range events {
		queued, accepted := e.GetData().GetMessageQueued(), e.GetData().GetMessageAccepted()
		switch name, is := strings.CutPrefix(e.GetType(), "agent.sandbox."); {
		case is:
			sandbox = append(sandbox, name)
		case queued != nil:
			texts[queued.GetMessage().GetId()] = queued.GetMessage().GetText().GetText()
		case accepted != nil:
			done = append(done, texts[accepted.GetMessageId()])
		}
	}
	slices.Sort(p.sent)
	slices.Sort(done)
	if !slices.Equal(done, p.sent) {
		p.Errorf("the messages %q were done, of %q", done, p.sent)
	}
	if n := len(sandbox) / 2; n < 2 || !slices.Equal(sandbox, slices.Repeat([]string{"woke", "slept"}, n)) {
		p.Errorf("the log says of the sandbox: %q", sandbox)
	}
	if boxes := p.cloud.Boxes(); len(boxes) != 1 || p.cloud.Box(boxes[0]).State != e2b.StatePaused {
		p.Errorf("the cloud has the sandboxes %v", boxes)
	}
}

func (p *pair) create() {
	p.Helper()
	ctx := context.Background()
	if _, err := p.gw.Control().CreateAgent(ctx, control.CreateAgent{AgentID: p.agent, EventID: ids.New("evt"),
		Commit: directorytest.Create(&linkv1.Definition{Harness: "claude-code"}), Requester: user}); err != nil {
		p.Fatal(err)
	}
}

// story is an agent that is written to twice, and sleeps after each time.
func (p *pair) story() {
	p.create()
	defer p.end()
	for _, text := range []string{"one", "two"} {
		p.send(text)
		p.settle()
	}
	p.check()
}

// What waits for an agent may be more than a message of the link holds. All of it comes before Welcome.
func TestAnyNumberOfSessionsAndMessagesWaits(t *testing.T) {
	p := newPair(t)
	p.create()
	defer p.end()
	p.send("one")
	p.settle()
	d := slices.Collect(maps.Values(p.paddockds()))[0]
	d.welcomes = nil
	p.runtime.kill()

	prompts := map[string]string{}
	for i := range 300 {
		id, prompt := ids.New("ses"), fmt.Sprint(i, strings.Repeat(" be brief", server.MaxMessage/1000))
		if _, err := p.gw.Control().CreateSession(context.Background(), control.CreateSession{AgentID: p.agent, SessionID: id, EventID: ids.New("evt"),
			SystemPrompt: &prompt, Requester: user}); err != nil {
			t.Fatal(err)
		}
		prompts[id] = prompt
	}
	for i := range 100 {
		p.send(fmt.Sprint(i, strings.Repeat("x", server.MaxMessage/90)))
	}
	for deadline := time.Now().Add(wait); p.sending.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	p.settle()

	if n := len(d.welcomes); n != 1 && n != 2 { // the staged wake ends a link that is there before it
		t.Fatalf("%d links for one wake", n)
	}
	size, messages := 0, map[string]bool{}
	for _, s := range d.welcomes[0].Sessions {
		if s.GetSystemPrompt() != prompts[s.GetSessionId()] {
			t.Errorf("the system prompt of %s has %d bytes, want %d", s.GetSessionId(), len(s.GetSystemPrompt()), len(prompts[s.GetSessionId()]))
		}
		delete(prompts, s.GetSessionId())
		for _, q := range s.GetQueued() {
			messages[q.GetEventId()] = true
		}
		size += proto.Size(s)
	}
	if n := len(d.welcomes[0].Sessions); n != 301 || len(prompts) != 0 || len(messages) != 100 || size < 3*server.MaxMessage {
		t.Errorf("%d sessions came, without %d of 300; %d of 100 messages; %d bytes in all", n, len(prompts), len(messages), size)
	}
	if n := p.count(`SELECT count(*) FROM gw_events WHERE agent_id = $1 AND type = 'message.accepted'`); n != 101 {
		t.Errorf("%d of 101 messages were done", n)
	}
}

// A paddockd that finds its connection dead says Hello before the runtime has written the files and the secrets of the wake.
func TestAHelloWhileTheSandboxWakes(t *testing.T) {
	for name, then := range map[string]func(p *pair){
		"the wake goes on": func(*pair) {},
		"the runtime ends": func(p *pair) { p.runtime.kill() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPair(t)
			p.create()
			defer p.end()
			p.secrets.set(&svcv1.SandboxSecret{Name: "TOKEN", Value: "before the sleep"})
			p.send("one")
			p.settle()
			p.secrets.set(&svcv1.SandboxSecret{Name: "TOKEN", Value: "set while it slept"})

			hellos := 0
			for _, c := range p.calls {
				if strings.HasPrefix(c, "GetSandboxWelcome ") {
					hellos++
				}
			}
			answered := make(chan error, 1)
			p.at, p.trouble = fmt.Sprint("GetSandboxWelcome ", hellos+1), func(_ *pair, _, _ *side, do func() error) error {
				err := do()
				answered <- err
				return err
			}
			var refused error
			p.resumed = func(d *paddockd) {
				p.resumed = nil
				d.thaw()
				select {
				case refused = <-answered:
				case <-time.After(wait):
				}
				const done = `SELECT count(*) FROM gw_events WHERE agent_id = $1 AND type = 'message.accepted'`
				for deadline := time.Now().Add(wait); refused == nil && p.count(done) < 2 && time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
				}
				then(p)
			}
			p.send("two")
			p.settle()
			p.check()
			d := slices.Collect(maps.Values(p.paddockds()))[0]
			if want := []string{"before the sleep", "set while it slept"}; refused == nil || !slices.Equal(d.tokens, want) {
				t.Errorf("the Hello was answered with %v, and the messages were done with the secrets %q, want %q", refused, d.tokens, want)
			}
		})
	}
}

var troubles = []struct {
	name string
	do   func(p *pair, asks, asked *side, do func() error) error
}{
	{"it does not arrive", func(*pair, *side, *side, func() error) error { return errDown }},
	{"its answer is lost", func(_ *pair, _, _ *side, do func() error) error {
		_ = do()
		return errDown
	}},
	{"who asks ends before it", func(_ *pair, asks, _ *side, _ func() error) error {
		asks.kill()
		return errCut
	}},
	{"who asks ends after it", func(_ *pair, asks, _ *side, do func() error) error {
		_ = do()
		asks.kill()
		return errCut
	}},
	{"who is asked ends after it", func(_ *pair, _, asked *side, do func() error) error {
		_ = do()
		asked.kill()
		return errDown
	}},
	{"a message comes meanwhile", func(p *pair, _, _ *side, do func() error) error {
		p.send("three")
		time.Sleep(20 * time.Millisecond)
		return do()
	}},
}

func TestTheGatewayAndTheRuntimeAtEveryCall(t *testing.T) {
	p := newPair(t)
	p.story()
	for _, trouble := range troubles {
		for _, at := range p.calls {
			t.Run(trouble.name+"/"+at, func(t *testing.T) {
				t.Parallel()
				p := newPair(t)
				p.at, p.trouble = at, trouble.do
				p.story()
			})
		}
	}
}
