// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	gwlifecycle "github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// process is one gateway after another. A step is a call that it makes to another service, or a commit; at one of
// them it ends, before it or behind it, and nothing that it does from then on arrives anywhere.
type process struct {
	*env
	pub  *public.Server
	pool *pgxpool.Pool
	life context.Context
	end  context.CancelFunc

	steps  []string
	at     int
	behind bool
}

var errEnded = errors.New("the process has ended")

func (p *process) start() {
	p.life, p.end = context.WithCancel(context.Background())
	life, cfg := p.life, p.db.Pool.Config()
	cfg.MaxConns, cfg.ConnConfig.Tracer = 4, p
	cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) { return true, life.Err() }
	var err error
	if p.pool, err = pgxpool.NewWithConfig(context.Background(), cfg); err != nil {
		p.t.Fatal(err)
	}
	o := p.opts
	o.Pool, o.Store = p.pool, openStore(p.pool, p.db, p.clock)
	o.Control = control.New(control.Options{Store: o.Store, Pool: o.Pool, Lifecycle: p})
	o.Inbox = inbox.New(inbox.Options{Store: o.Store, Pool: o.Pool, Lifecycle: p, PublicURL: publicURL, Now: p.clock.Now})
	o.Api, o.Runtime = svcv1.NewApiClient(p), svcv1.NewRuntimeClient(p)
	p.pub = public.New(o)
}

func (p *process) restart() {
	p.end()
	p.pool.Close()
	p.start()
}

func (p *process) reach(step string) error {
	if p.life.Err() == nil {
		p.steps = append(p.steps, step)
		p.cut(false)
	}
	return p.life.Err()
}

func (p *process) cut(behind bool) {
	if len(p.steps) == p.at && p.behind == behind {
		p.at = 0
		p.end()
	}
}

func (p *process) step(name string, do func() error) error {
	if p.reach(name) != nil {
		return errEnded
	}
	err := do()
	if p.cut(true); p.life.Err() != nil {
		return errEnded
	}
	return err
}

func (p *process) TraceQueryStart(ctx context.Context, conn *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if q.SQL == "commit" && p.reach("commit") != nil {
		conn.PgConn().Conn().Close()
	}
	return ctx
}

func (p *process) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) { p.cut(true) }

func (p *process) Lock(context.Context, string) (func(), error) { return func() {}, nil }

func (p *process) Wake(context.Context, string, string, string) {
	_ = p.step("Wake", func() error { return nil })
}

func (p *process) EventWaits(context.Context, string) {}

func (p *process) Invoke(ctx context.Context, method string, in, out any, opts ...grpc.CallOption) error {
	return p.step(path.Base(method), func() error { return p.services.Invoke(ctx, method, in, out, opts...) })
}

func (p *process) NewStream(ctx context.Context, d *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	s := sending{p: p}
	err := p.step(path.Base(method), func() (err error) {
		s.ClientStream, err = p.services.NewStream(ctx, d, method, opts...)
		return err
	})
	return s, err
}

type sending struct {
	grpc.ClientStream
	p *process
}

func (s sending) SendMsg(m any) error {
	return s.p.step("a part", func() error { return s.ClientStream.SendMsg(m) })
}

func (sending) CloseSend() error { return nil }

func (s sending) RecvMsg(m any) error {
	return s.p.step("the end", func() error { return cmp.Or(s.ClientStream.CloseSend(), s.ClientStream.RecvMsg(m)) })
}

// request gives no answer when the process has ended meanwhile.
func (p *process) request(method, path, mediaType, body string) string {
	p.t.Helper()
	r, w := httptest.NewRequestWithContext(p.life, method, path, strings.NewReader(body)), httptest.NewRecorder()
	asKey(r)
	r.Header.Set("Content-Type", mediaType)
	p.pub.ServeHTTP(w, r)
	if p.life.Err() != nil {
		return ""
	}
	if w.Code != 200 {
		p.t.Fatalf("%s %s behind %v: %d %s", method, path, p.steps, w.Code, w.Body)
	}
	return w.Body.String()
}

// deliver has a client write two files and then what names them. A request without an answer is made again, or the
// client begins anew with its first one.
func (p *process) deliver(files, send, rest, messageID string, anew bool) string {
	p.t.Helper()
	parts := []part{{"a.txt", "text/plain", []byte("the first file")}, {"b.txt", "text/plain", []byte("the second")}}
	for {
		var facts []string
		for len(facts) < len(parts) {
			f := parts[len(facts)]
			if fact := p.request("PUT", files+messageID+"/attachments/"+f.name, f.mediaType, string(f.data)); fact != "" {
				facts = append(facts, fact)
				continue
			}
			if p.restart(); anew {
				facts = nil
			}
		}
		body := `{` + rest + `"message":{"messageId":"` + messageID + `","text":"x","attachments":[` + strings.Join(facts, ",") + `]}}`
		answer := p.request("POST", send, "application/json", body)
		for answer == "" {
			if p.restart(); anew {
				break
			}
			answer = p.request("POST", send, "application/json", body)
		}
		if answer != "" {
			return answer
		}
	}
}

// asleep is the runtime of agents whose sandboxes all sleep.
type asleep struct {
	svcv1.RuntimeClient
	woken []string
}

func (a *asleep) GetSandboxStates(context.Context, *svcv1.GetSandboxStatesRequest, ...grpc.CallOption) (*svcv1.GetSandboxStatesResponse, error) {
	return &svcv1.GetSandboxStatesResponse{}, nil
}

func (a *asleep) Wake(_ context.Context, r *svcv1.WakeRequest, _ ...grpc.CallOption) (*svcv1.WakeResponse, error) {
	a.woken = append(a.woken, r.GetAgentId())
	return &svcv1.WakeResponse{}, nil
}

// TestAMessageWithFilesSurvivesACutAtEveryCall ends the gateway before and behind every step of a send and of two
// creates, and the client gets what it gets without a cut. A cut behind a step leaves what one before the next
// step leaves, so each of the two has one of the ways in which a client goes on.
func TestAMessageWithFilesSurvivesACutAtEveryCall(t *testing.T) {
	e := newEnv(t)
	var agents []string
	run := func(t *testing.T, flow string, at int, behind bool) []string {
		e.t, e.agent = t, ids.New("agt")
		e.createAgent(true)
		agents = append(agents, e.agent)
		sessions := "/v1/agents/" + e.agent + "/sessions"
		files, send, rest, session := "/v1/agents/"+e.agent+"/messages/", sessions, `"externalId":"k","harness":"pi",`, ""
		if flow != "a create" {
			session = e.do("POST", sessions, `{"externalId":"k","harness":"pi"}`).session()
		}
		if flow == "a send" {
			files = "/v1/sessions/" + session + "/messages/"
			send, rest = strings.TrimSuffix(files, "/"), ""
		}
		p := &process{env: e, at: at, behind: behind}
		p.start()
		defer func() { p.end(); p.pool.Close() }()
		msg := ids.New("msg")
		var got struct {
			MessageID string
			Created   bool
			Session   struct{ ID string }
		}
		answer := p.deliver(files, send, rest, msg, behind)
		if err := json.Unmarshal([]byte(answer), &got); err != nil {
			t.Fatal(err)
		}

		var said []string
		there, _, _ := e.rt.snapshot()
		for _, ev := range e.events() {
			switch m := ev.GetData().GetMessageQueued().GetMessage(); {
			case ev.Type == "session.lifecycle.created":
				said, session = append(said, "a session"), cmp.Or(session, ev.GetSessionId())
			case m != nil && ev.GetSessionId() == session && m.GetId() == msg:
				said = append(said, "the message")
				for _, a := range m.GetText().GetAttachments() {
					if data, ok := there[a.GetPath()]; ok && sum(data) == a.GetSha256() && int64(len(data)) == a.GetSize() {
						said = append(said, a.GetName())
					}
				}
			}
		}
		if s := strings.Join(said, ", "); s != "a session, the message, a.txt, b.txt" {
			t.Fatalf("the log and the workspace have %s", s)
		}
		commit := slices.Index(p.steps, "commit") + 1
		created := flow == "a create" && (at < commit || at == commit && !behind)
		if got.MessageID != msg || got.Created != created || flow != "a send" && got.Session.ID != session {
			t.Fatalf("the client got %s, want the message %s in %s, created %v", answer, msg, session, created)
		}
		return p.steps
	}
	for _, flow := range []string{"a send", "a create", "a create under the external id of a session"} {
		t.Run(flow, func(t *testing.T) {
			steps := run(t, flow, 0, false)
			t.Logf("the steps: %v", steps)
			for i, step := range steps {
				t.Run("before "+step+", then the request again", func(t *testing.T) { run(t, flow, i+1, false) })
				t.Run("behind "+step+", then all of them", func(t *testing.T) { run(t, flow, i+1, true) })
			}
		})
	}
	rt := &asleep{}
	if err := gwlifecycle.New(gwlifecycle.Options{Pool: e.db.Pool, Runtime: rt}).WakeSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	slices.Sort(rt.woken)
	slices.Sort(agents)
	if !slices.Equal(rt.woken, agents) {
		t.Fatalf("a sweep wakes %d of the %d agents with a message", len(rt.woken), len(agents))
	}
}
