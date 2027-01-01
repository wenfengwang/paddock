// SPDX-License-Identifier: AGPL-3.0-only

package link_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// awake is a sandbox that is always there.
type awake struct{}

func (awake) Wake(context.Context, string, string, string) {}
func (awake) EventWaits(context.Context, string)           {}

// instance is the inbox of one gateway instance, which can die around a transaction.
type instance struct {
	*inbox.Service
	http *httptest.Server
	// mute loses the frames of events: the instance dies after it marked them as running.
	mute atomic.Bool
	// refuse fails results before their transaction, lose their answers after it.
	refuse, lose atomic.Bool
	// deafen has it hear of no change any more.
	deafen func()
}

var errGone = status.Error(codes.Unavailable, "the instance is gone")

func (i *instance) Serve(ctx context.Context, agentID string, epoch int64, heard time.Time, send func(*linkv1.GatewayFrame) bool) error {
	return i.Service.Serve(ctx, agentID, epoch, heard, func(f *linkv1.GatewayFrame) bool {
		return (i.mute.Load() && f.GetInboxEvent() != nil) || send(f)
	})
}

func (i *instance) FinishRun(ctx context.Context, agentID string, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
	if i.refuse.Load() {
		return nil, errGone
	}
	resp, err := i.Service.FinishRun(ctx, agentID, r)
	if i.lose.Load() {
		return nil, errGone
	}
	return resp, err
}

// inboxes is an agent with the entry github and two gateway instances, gw-1 and gw-2.
type inboxes struct {
	*env
	at      map[string]*instance
	address string
	head    int64
}

func newInboxes(t *testing.T) *inboxes {
	e := newEnv(t)
	n := &inboxes{env: e, at: map[string]*instance{}}
	directorytest.Accept(t, e.db.Pool, e.agent, &linkv1.Definition{Harness: "claude-code"})
	for _, gw := range []string{"gw-1", "gw-2"} {
		db := *e.db
		db.Listen(t)
		in := &instance{deafen: db.Changes.Close}
		in.Service = inbox.New(inbox.Options{Store: db.Store(eventstore.Options{Now: e.clock.Now}, projection.Apply), Pool: e.db.Pool, Lifecycle: awake{}, PublicURL: "https://paddock.example.com", Poll: 200 * time.Millisecond, Now: e.clock.Now})
		in.http = httptest.NewServer(in.Service)
		t.Cleanup(in.http.Close)
		n.at[gw] = in
		e.gatewayWith(gw, func(o *link.Options) {
			o.Inbox = in
			o.Identify = func(context.Context) (string, error) { return e.agent, nil }
		})
	}
	n.commit(1, inboxtest.Webhook("github", "d1"))
	list, err := n.at["gw-1"].Entries(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		t.Fatal(err)
	}
	n.address = strings.TrimPrefix(list[0].GetUrl(), "https://paddock.example.com")
	n.head = e.head().Offset
	return n
}

func (n *inboxes) commit(number int, loaded ...*linkv1.LoadedEntry) {
	n.t.Helper()
	inboxtest.Commit(n.t, n.store, n.at["gw-1"].Service, n.clock.Now(), inboxtest.Change(n.agent, number, loaded...))
}

// post sends body to github at an instance, and returns what the sender gets.
func (n *inboxes) post(gw, body string) chan string {
	n.t.Helper()
	return n.postUntil(n.ctx, gw, body)
}

func (n *inboxes) postUntil(ctx context.Context, gw, body string) chan string {
	n.t.Helper()
	got := make(chan string, 1)
	stored := len(n.of("agent.inbox.received"))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.at[gw].http.URL+n.address, strings.NewReader(body))
	if err != nil {
		n.t.Fatal(err)
	}
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		got <- fmt.Sprintf("%d %s", resp.StatusCode, b)
	}()
	for deadline := time.Now().Add(wait); len(n.of("agent.inbox.received")) == stored; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			answer := "nothing"
			if len(got) > 0 {
				answer = <-got
			}
			n.t.Fatalf("the request was not stored, and the sender got %s", answer)
		}
	}
	return got
}

func (n *inboxes) of(typ string) []string {
	n.t.Helper()
	var out []string
	for _, ev := range n.events(n.head) {
		if ev.Type == typ {
			out = append(out, ev.Id)
		}
	}
	return out
}

func (n *inboxes) connect(gw, instance string, start linkv1.Start, runs ...*linkv1.InboxRunRef) *daemon {
	n.t.Helper()
	h := hello(n.agent, instance, start)
	h.InboxRuns = runs
	d, _ := n.env.connect(gw, h)
	return d
}

func isInboxEvent(f *linkv1.GatewayFrame) bool { return f.GetInboxEvent() != nil }

func (d *daemon) event(number, run int64) *linkv1.InboxEvent {
	d.t.Helper()
	ev := d.next(isInboxEvent).GetInboxEvent()
	if r := ev.GetRef(); r.GetName() != "github" || r.GetNumber() != number || r.GetRun() != run {
		d.t.Fatalf("event %v came, want run %d of event %d", r, run, number)
	}
	return ev
}

// result is what the function gives for an event: one message, and an answer.
func result(ev *linkv1.InboxEvent) *linkv1.FinishInboxRunRequest {
	return &linkv1.FinishInboxRunRequest{Ref: ev.GetRef(), Commit: ev.GetCommit(), StartedAt: corejson.FormatTime(time.Now()), DurationMs: 5,
		Response: &linkv1.InboxResponse{Status: 200, Body: []byte("handled")},
		Messages: []*linkv1.InboxMessage{{Session: "pr-57", Text: "Fix the CI of PR 57"}}}
}

func (n *inboxes) finish(gw string, ev *linkv1.InboxEvent) (*linkv1.FinishInboxRunResponse, error) {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(n.ctx, wait)
	defer cancel()
	return linkv1.NewDaemonGatewayClient(n.conn(gw)).FinishInboxRun(ctx, result(ev))
}

func (n *inboxes) finished(gw string, ev *linkv1.InboxEvent) {
	n.t.Helper()
	resp, err := n.finish(gw, ev)
	if err != nil || resp.GetStale() || resp.GetError() != "" || len(resp.GetDeliveries()) != 1 {
		n.t.Fatalf("the result of %v = %v, %v", ev.GetRef(), resp, err)
	}
}

func (n *inboxes) unanswered(gw string, ev *linkv1.InboxEvent) {
	n.t.Helper()
	if resp, err := n.finish(gw, ev); status.Code(err) != codes.Unavailable {
		n.t.Fatalf("the result of %v = %v, %v, want no answer", ev.GetRef(), resp, err)
	}
}

const (
	first   = linkv1.Start_START_FIRST_BOOT
	crash   = linkv1.Start_START_CRASH
	restart = linkv1.Start_START_RESTART
)

func TestAnEventCutAtAnyStepIsHandledOnce(t *testing.T) {
	for name, cut := range map[string]func(t *testing.T, n *inboxes){
		"nowhere": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			got := n.post("gw-1", "{}")
			n.finished("gw-1", d.event(1, 1))
			if s := <-got; s != "200 handled" {
				t.Errorf("the sender got %q", s)
			}
		},
		"the daemon is linked to another instance than the sender": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-2", "one", first)
			got := n.post("gw-1", "{}")
			n.finished("gw-2", d.event(1, 1))
			if s := <-got; s != "200 handled" {
				t.Errorf("the sender got %q", s)
			}
		},
		"the event is stored and no daemon is there": func(t *testing.T, n *inboxes) {
			n.post("gw-1", "{}")
			d := n.connect("gw-2", "one", first)
			n.finished("gw-2", d.event(1, 1))
		},
		"the sender hangs up once the event is stored": func(t *testing.T, n *inboxes) {
			ctx, hangUp := context.WithCancel(n.ctx)
			n.postUntil(ctx, "gw-1", "{}")
			hangUp()
			d := n.connect("gw-1", "one", first)
			n.finished("gw-1", d.event(1, 1))
		},
		"the signal that the event is stored is lost": func(t *testing.T, n *inboxes) {
			n.at["gw-2"].deafen()
			d := n.connect("gw-2", "one", first)
			d.none(isInboxEvent)
			n.post("gw-1", "{}")
			n.finished("gw-2", d.event(1, 1))
		},
		"the sandbox goes to sleep before the event is sent": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.setPaused(true)
			n.post("gw-1", "{}")
			d.none(isInboxEvent)
			d.close()
			d = n.connect("gw-2", "two", linkv1.Start_START_REBOOT)
			n.finished("gw-2", d.event(1, 1))
		},
		"the instance dies with the event marked as running": func(t *testing.T, n *inboxes) {
			n.at["gw-1"].mute.Store(true)
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			n.running(1)
			d.close()
			d = n.connect("gw-2", "one", restart)
			n.finished("gw-2", d.event(1, 2))
		},
		"the link moves while the function runs": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			ev := d.event(1, 1)
			next := n.connect("gw-2", "one", restart, ev.GetRef())
			n.finished("gw-2", ev)
			next.none(isInboxEvent)
		},
		"the link drops while the function runs, and the result comes first": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			ev := d.event(1, 1)
			d.close()
			n.finished("gw-2", ev)
			n.connect("gw-2", "one", restart).none(isInboxEvent)
		},
		"the daemon crashes while the function runs": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			d.event(1, 1)
			d.close()
			d = n.connect("gw-1", "two", crash)
			n.finished("gw-1", d.event(1, 2))
		},
		"the daemon crashes once and again": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			d.event(1, 1)
			d.close()
			d = n.connect("gw-2", "two", crash)
			d.event(1, 2)
			d.close()
			d = n.connect("gw-1", "three", crash)
			n.finished("gw-1", d.event(1, 3))
		},
		"the instance dies before it takes the result": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			ev := d.event(1, 1)
			n.at["gw-1"].refuse.Store(true)
			n.unanswered("gw-1", ev)
			d.close()
			next := n.connect("gw-2", "one", restart, ev.GetRef())
			n.finished("gw-2", ev)
			next.none(isInboxEvent)
		},
		"the instance dies after it took the result": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			ev := d.event(1, 1)
			n.at["gw-1"].lose.Store(true)
			n.unanswered("gw-1", ev)
			d.close()
			next := n.connect("gw-2", "one", restart, ev.GetRef())
			n.finished("gw-2", ev)
			next.none(isInboxEvent)
		},
		"the answer to the result is lost and the daemon crashes": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			n.at["gw-1"].lose.Store(true)
			n.unanswered("gw-1", d.event(1, 1))
			d.close()
			n.connect("gw-2", "two", crash).none(isInboxEvent)
		},
		"a frozen daemon comes back after another took over": func(t *testing.T, n *inboxes) {
			d := n.connect("gw-1", "one", first)
			n.post("gw-1", "{}")
			old := d.event(1, 1)
			d.close()
			d = n.connect("gw-2", "two", crash)
			ev := d.event(1, 2)
			if resp, err := n.finish("gw-1", old); err != nil || !resp.GetStale() {
				t.Fatalf("the result of the run that was replaced = %v, %v", resp, err)
			}
			n.finished("gw-2", ev)
			if resp, err := n.finish("gw-1", old); err != nil || !resp.GetStale() {
				t.Fatalf("the result of the run that was replaced, once more = %v, %v", resp, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newInboxes(t)
			cut(t, n)
			if got := n.states(); got != "1 done" {
				t.Errorf("the entry's events are %q", got)
			}
			for typ, want := range map[string]int{"agent.inbox.received": 1, "agent.inbox.handled": 1, "session.lifecycle.created": 1, "message.queued": 1} {
				if got := len(n.of(typ)); got != want {
					t.Errorf("the log has %d %s, want %d", got, typ, want)
				}
			}
		})
	}
}

func (n *inboxes) states() string {
	n.t.Helper()
	list, err := n.at["gw-1"].Events(n.ctx, n.db.Pool, inbox.EventQuery{AgentID: n.agent, Name: "github", Limit: 100})
	if err != nil {
		n.t.Fatal(err)
	}
	slices.Reverse(list)
	var out []string
	for _, ev := range list {
		out = append(out, fmt.Sprintf("%d %s", ev.Number, ev.Status))
	}
	return strings.Join(out, ", ")
}

func (n *inboxes) running(number int) {
	n.t.Helper()
	want := fmt.Sprintf("%d running", number)
	for deadline := time.Now().Add(wait); n.states() != want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			n.t.Fatalf("the events are %q, want %q", n.states(), want)
		}
	}
}

func TestTheMessageOfAnEventReachesTheDaemon(t *testing.T) {
	n := newInboxes(t)
	d := n.connect("gw-1", "one", first)
	n.post("gw-2", "{}")
	n.finished("gw-2", d.event(1, 1))
	opened := d.next(changed).GetSessionChanged().GetSession()
	to, q := d.queued()
	if to != opened.GetSessionId() || q.GetMessage().GetText().GetText() != "Fix the CI of PR 57" || q.GetActor().GetKind() != "external" {
		t.Fatalf("session %v got %v", opened, q)
	}
}

func TestTheDaemonLearnsWhatStartedATurn(t *testing.T) {
	n := newInboxes(t)
	d := n.connect("gw-1", "one", first)
	n.post("gw-1", "{}")
	n.finished("gw-1", d.event(1, 1))
	n.post("gw-1", "{}")
	n.finished("gw-1", d.event(2, 1))
	opened := d.next(changed).GetSessionChanged().GetSession()
	_, one := d.queued()
	_, two := d.queued()
	if opened.GetName() != "pr-57" || one.GetInboxEvent() != 1 || two.GetInboxEvent() != 2 {
		t.Fatalf("the session %q got %v and %v", opened.GetName(), one, two)
	}
	state := func() *linkv1.SessionState {
		var w *welcome
		d, w = n.env.connect("gw-1", hello(n.agent, ids.New("dmn"), crash))
		if len(w.GetSessions()) != 1 || w.GetSessions()[0].GetName() != "pr-57" {
			t.Fatalf("the welcome has %v", w.GetSessions())
		}
		return w.GetSessions()[0]
	}
	if got := state().GetQueued(); len(got) != 2 || !proto.Equal(got[0], one) || !proto.Equal(got[1], two) {
		t.Fatalf("the welcome queues %v, want %v and %v", got, one, two)
	}
	notice := dev("message.queued", queuedData(systemNotice("change_not_live")), inSession(opened.GetSessionId()), byActor("system"))
	d.appended(notice)
	for _, c := range []struct {
		origin string
		cause  *string
		want   *linkv1.Opener
	}{
		{"user", &two.EventId, &linkv1.Opener{Actor: &corev1.Actor{Kind: "external", Id: ptr("github")}, InboxEvent: ptr(int64(2))}},
		{"system", &notice.Id, &linkv1.Opener{Actor: &corev1.Actor{Kind: "system"}, Notice: ptr("change_not_live")}},
		{"harness", nil, nil},
	} {
		turn := onTurn("main", ids.New("trn"))
		started := dev("session.turn.started", turnStarted(c.origin, nil), inSession(opened.GetSessionId()), turn)
		started.Cause = c.cause
		d.appended(started, dev("session.turn.ended", turnEnded("completed", nil), inSession(opened.GetSessionId()), turn))
		st := state()
		if got := st.GetMainTurn().GetOpener(); !proto.Equal(got, c.want) {
			t.Errorf("a turn of origin %s was started by %v, want %v", c.origin, got, c.want)
		}
		if got := st.GetQueued(); len(got) != 3 || !proto.Equal(got[1], two) || got[2].GetEventId() != notice.Id {
			t.Errorf("before the turn of origin %s takes a message, the queue is %v", c.origin, got)
		}
	}
}

func (n *inboxes) sendToSession(gw string, r *linkv1.SendToSessionRequest) (*linkv1.SendToSessionResponse, error) {
	n.t.Helper()
	return linkv1.NewDaemonGatewayClient(n.conn(gw)).SendToSession(n.ctx, r)
}

func TestASendRepeatedOverAnotherConnectionIsSentOnce(t *testing.T) {
	n := newInboxes(t)
	r := &linkv1.SendToSessionRequest{EventId: ids.New("evt"), SessionId: n.createSession(), Target: "pr-57", Text: "Look at PR 57"}
	var to string
	for _, gw := range []string{"gw-1", "gw-1", "gw-2"} {
		resp, err := n.sendToSession(gw, r)
		if err != nil || resp.GetError() != "" || !ids.Valid("ses", resp.GetSessionId()) || to != "" && resp.GetSessionId() != to {
			t.Fatalf("the send over %s = %v, %v; the one before went to %q", gw, resp, err, to)
		}
		to = resp.GetSessionId()
	}
	if got := n.of("message.queued"); !slices.Equal(got, []string{r.GetEventId()}) {
		t.Fatalf("the log has the messages %v, want the one of %s", got, r.GetEventId())
	}
}

func TestWhatASendToASessionNeeds(t *testing.T) {
	n := newInboxes(t)
	from, taken := n.createSession(), n.events(0)[0].GetId()
	send := func(event, session string) (*linkv1.SendToSessionResponse, error) {
		return n.sendToSession("gw-1", &linkv1.SendToSessionRequest{EventId: event, SessionId: session, Target: "pr-57", Text: "Look at PR 57"})
	}
	before := n.env.head()
	for what, c := range map[string]struct {
		event, session string
		code           codes.Code
	}{
		"no id":                   {"", from, codes.InvalidArgument},
		"an id that is no ULID":   {"evt_1", from, codes.InvalidArgument},
		"no sender":               {ids.New("evt"), "", codes.InvalidArgument},
		"the id of another event": {taken, from, codes.AlreadyExists},
	} {
		if resp, err := send(c.event, c.session); status.Code(err) != c.code {
			t.Errorf("%s: %v, %v, want %s", what, resp, err, c.code)
		}
	}
	if after := n.env.head(); after != before {
		t.Fatalf("refused sends moved the log from %v to %v", before, after)
	}
	if resp, err := send(ids.New("evt"), from); err != nil || !ids.Valid("ses", resp.GetSessionId()) {
		t.Fatalf("a send = %v, %v", resp, err)
	}
}

func TestWelcomeHasTheLimitsOfARun(t *testing.T) {
	n := newInboxes(t)
	_, w := n.env.connect("gw-1", hello(n.agent, "one", first))
	if l := w.GetRunLimits(); l.GetDurationMs() != 60_000 || l.GetResponseBytes() != 1<<20 || l.GetMessages() != 20 || l.GetMessageBytes() != 256<<10 || l.GetOutputBytes() != 64<<10 {
		t.Fatalf("the limits are %v", l)
	}
}

func TestANewSandboxLoadsEveryEntryAgain(t *testing.T) {
	for name, c := range map[string]struct {
		start linkv1.Start
		loads bool
	}{
		"a new sandbox":         {start: first, loads: true},
		"a daemon that crashed": {start: crash},
		"a rebooted sandbox":    {start: linkv1.Start_START_REBOOT},
	} {
		t.Run(name, func(t *testing.T) {
			n := newInboxes(t)
			n.connect("gw-1", "one", first).close()
			if err := n.at["gw-1"].ReportEntries(n.ctx, n.agent, &linkv1.ReportInboxEntriesRequest{Commit: fmt.Sprintf("%040x", 1),
				Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{inboxtest.Webhook("github", "d1")}}}); err != nil {
				t.Fatal(err)
			}
			n.connect("gw-1", "two", c.start)
			list, err := n.at["gw-1"].VersionEntries(n.ctx, n.db.Pool, n.agent)
			if err != nil || len(list) != 1 || (list[0].GetDigest() == "") != c.loads {
				t.Fatalf("the version has %v, %v; want it loaded again: %v", list, err, c.loads)
			}
		})
	}
}

func TestALargeRequestAndALargeResultPassTheLink(t *testing.T) {
	n := newInboxes(t)
	d := n.connect("gw-1", "one", first)
	n.post("gw-1", strings.Repeat("x", 5<<20))
	ev := d.event(1, 1)
	if len(ev.GetRequest().GetBody()) != 5<<20 {
		t.Fatalf("the body came with %d bytes", len(ev.GetRequest().GetBody()))
	}
	r := result(ev)
	r.Response.Body = make([]byte, 1<<20)
	r.Messages = nil
	for i := range 20 {
		r.Messages = append(r.Messages, &linkv1.InboxMessage{Session: fmt.Sprintf("s-%d", i), Text: strings.Repeat("x", 256<<10)})
	}
	resp, err := linkv1.NewDaemonGatewayClient(n.conn("gw-1")).FinishInboxRun(n.ctx, r)
	if err != nil || len(resp.GetDeliveries()) != 20 {
		t.Fatalf("a result at every limit = %v, %v", resp, err)
	}
}

func TestAReplacedLinkEndsAsFenced(t *testing.T) {
	n := newInboxes(t)
	d := n.connect("gw-1", "one", first)
	storetest.Raise(t, n.log())
	n.post("gw-2", "{}")
	if err := d.ended(); status.Code(err) != codes.Aborted {
		t.Fatalf("a link whose epoch is over ended with %v", err)
	}
	if got := n.states(); got != "1 queued" {
		t.Fatalf("the event is %q", got)
	}
}
