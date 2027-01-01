// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/paddock"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

const (
	turnTimeout  = 6 * time.Minute
	sleepTimeout = 13 * time.Minute
	callTimeout  = 2 * time.Minute
)

var run = time.Now().UTC().Format("0102-150405")

type stack struct {
	c       *paddock.Client
	p       *paddock.ProjectHandle
	key     string
	ingress *url.URL
}

func setup(t *testing.T) *stack {
	t.Helper()
	if os.Getenv("PADDOCK_E2E") != "1" {
		t.Skip("set PADDOCK_E2E=1, PADDOCK_INGRESS_URL and PADDOCK_CREDENTIAL with a stack up, or run scripts/e2e-local.sh")
	}
	raw, key := strings.TrimRight(os.Getenv("PADDOCK_INGRESS_URL"), "/"), os.Getenv("PADDOCK_CREDENTIAL")
	if raw == "" || key == "" {
		t.Fatal("PADDOCK_E2E=1 needs PADDOCK_INGRESS_URL and PADDOCK_CREDENTIAL")
	}
	ingress, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("PADDOCK_INGRESS_URL: %v", err)
	}
	c, err := paddock.NewClient(paddock.Options{BaseURL: raw, Credential: key})
	if err != nil {
		t.Fatal(err)
	}
	project := os.Getenv("PADDOCK_PROJECT")
	if project == "" {
		page, err := c.Projects.ListPage(ctxFor(t, callTimeout), paddock.ListOptions{})
		if err != nil {
			t.Fatalf("list the key's projects: %v", err)
		}
		if len(page.Data) != 1 {
			t.Fatalf("the credential reaches %d projects; set PADDOCK_PROJECT", len(page.Data))
		}
		project = page.Data[0].ID
	}
	return &stack{c: c, p: c.Project(project), key: key, ingress: ingress}
}

func ctxFor(t testing.TB, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func createTemplate(t *testing.T, s *stack, name, doc string, files map[string]string) string {
	t.Helper()
	tree := map[string][]byte{agentdir.FileName: []byte(doc)}
	for name, content := range files {
		tree[name] = []byte(content)
	}
	bundle, err := agentdir.Pack(agentdir.Map(tree))
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.p.Templates.CreateVersion(ctxFor(t, callTimeout), name, paddock.CreateVersionRequest{Bundle: bundle})
	if err != nil {
		t.Fatalf("create template %s: %v", name, err)
	}
	return fmt.Sprintf("%s@%d", name, v.Version.Version)
}

func createAgent(t testing.TB, s *stack, label string, template *string) *agentLog {
	t.Helper()
	l, err := tryCreateAgent(t, s, label, template)
	if err != nil {
		t.Fatalf("[%s] create agent: %v", label, err)
	}
	return l
}

func tryCreateAgent(t testing.TB, s *stack, label string, template *string) (*agentLog, error) {
	t.Helper()
	return tryCreateAgentWith(t, s, label, paddock.CreateAgentRequest{Template: template})
}

func tryCreateAgentWith(t testing.TB, s *stack, label string, req paddock.CreateAgentRequest) (*agentLog, error) {
	t.Helper()
	c := s.c
	req.Metadata = map[string]any{"e2e": run}
	a, err := s.p.Agents.Create(ctxFor(t, callTimeout), req)
	if err != nil {
		return nil, err
	}
	t.Logf("[%s] agent %s", label, a.ID)
	l := follow(t, c, a.ID, label)
	t.Cleanup(func() {
		if t.Failed() {
			l.dump()
			l.daemonLog()
		}
		if err := c.Agent(a.ID).Delete(context.Background()); err != nil {
			t.Logf("[%s] delete agent %s: %v", label, a.ID, err)
		}
	})
	return l, nil
}

type agentLog struct {
	t      testing.TB
	c      *paddock.Client
	id     string
	label  string
	mu     sync.Mutex
	events []paddock.Event
	notify chan struct{}
	err    error
}

func follow(t testing.TB, c *paddock.Client, agentID, label string) *agentLog {
	ctx, cancel := context.WithCancel(context.Background())
	l := &agentLog{t: t, c: c, id: agentID, label: label, notify: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for f, err := range c.Agent(agentID).Events.Stream(ctx, paddock.StreamOptions{}) {
			if err != nil {
				if ctx.Err() == nil {
					l.add(nil, err)
				}
				return
			}
			if f.Kind == paddock.StreamFrameEvent {
				l.add(f.Event, nil)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return l
}

func (l *agentLog) add(e *paddock.Event, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e != nil {
		l.events = append(l.events, *e)
	}
	if err != nil {
		l.err = err
	}
	close(l.notify)
	l.notify = make(chan struct{})
}

func (l *agentLog) logf(format string, args ...any) {
	l.t.Helper()
	l.t.Logf("[%s] "+format, append([]any{l.label}, args...)...)
}

func (l *agentLog) fatalf(format string, args ...any) {
	l.t.Helper()
	l.t.Fatalf("[%s] "+format, append([]any{l.label}, args...)...)
}

func (l *agentLog) wait(what string, after int64, timeout time.Duration, match func(paddock.Event) bool) paddock.Event {
	l.t.Helper()
	deadline := time.After(timeout)
	next := 0
	for {
		l.mu.Lock()
		evs, ch, err := l.events[next:], l.notify, l.err
		next = len(l.events)
		l.mu.Unlock()
		for _, e := range evs {
			if e.Seq > after && match(e) {
				return e
			}
		}
		if err != nil {
			l.fatalf("%s: the stream failed: %v", what, err)
		}
		select {
		case <-ch:
		case <-deadline:
			l.fatalf("%s: not seen within %s", what, timeout)
		}
	}
}

func (l *agentLog) all(match func(paddock.Event) bool) []paddock.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []paddock.Event
	for _, e := range l.events {
		if match(e) {
			out = append(out, e)
		}
	}
	return out
}

func (l *agentLog) dump() {
	l.mu.Lock()
	evs := append([]paddock.Event(nil), l.events...)
	l.mu.Unlock()
	if len(evs) > 120 {
		evs = evs[len(evs)-120:]
	}
	var b strings.Builder
	for _, e := range evs {
		fmt.Fprintf(&b, "%d %s session=%s turn=%s %s\n", e.Seq, e.Type, deref(e.SessionID), deref(e.TurnID), truncate(string(e.Data), 400))
	}
	l.t.Logf("[%s] the log of %s:\n%s", l.label, l.id, b.String())
}

func (l *agentLog) daemonLog() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := l.c.Agent(l.id).Exec.Run(ctx, paddock.ExecRequest{Command: []string{"sh", "-c", `tail -n 150 "${PADDOCK_ROOT:-}"/var/lib/paddock/log/*`}})
	if err != nil {
		l.t.Logf("[%s] the daemon's log: %v", l.label, err)
		return
	}
	l.t.Logf("[%s] the daemon's log:\n%s%s", l.label, res.Stdout, res.Stderr)
}

func said(e *paddock.HarnessError) string {
	if e == nil {
		return "-"
	}
	return string(e.Type) + ": " + e.Message
}

func deref(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func is(typ paddock.EventType, session string) func(paddock.Event) bool {
	return func(e paddock.Event) bool {
		return e.Type == typ && (session == "" || e.SessionID != nil && *e.SessionID == session)
	}
}

func inTurn(typ paddock.EventType, turn string) func(paddock.Event) bool {
	return func(e paddock.Event) bool { return e.Type == typ && e.TurnID != nil && *e.TurnID == turn }
}

func decode[T any](l *agentLog, e paddock.Event) *T {
	l.t.Helper()
	d, err := e.Decode()
	if err != nil {
		l.fatalf("decode %s %d: %v", e.Type, e.Seq, err)
	}
	v, ok := d.(*T)
	if !ok {
		l.fatalf("%s %d decodes to %T", e.Type, e.Seq, d)
	}
	return v
}

type sessionTarget struct{ ID, ExternalID, Harness, Cwd *string }

func (l *agentLog) send(session sessionTarget, text string) *paddock.SendReceipt {
	l.t.Helper()
	ctx := ctxFor(l.t, callTimeout)
	if session.ID != nil {
		r, err := l.c.Session(*session.ID).Send(ctx, paddock.SessionMessage{Text: text})
		if err != nil {
			l.fatalf("send %q: %v", truncate(text, 60), err)
		}
		return r
	}
	res, err := l.c.Agent(l.id).Sessions.Create(ctx, paddock.CreateSessionRequest{ExternalID: session.ExternalID, Harness: session.Harness, Cwd: session.Cwd,
		Message: &paddock.SessionMessage{Text: text}})
	if err != nil {
		l.fatalf("send %q: %v", truncate(text, 60), err)
	}
	return &paddock.SendReceipt{MessageID: *res.MessageID, SessionID: res.Session.ID}
}

func (l *agentLog) turnOf(messageID string, after int64) string {
	l.t.Helper()
	accepted := l.wait("message.accepted of "+messageID, after, turnTimeout, func(e paddock.Event) bool {
		return e.Type == paddock.EventTypeMessageAccepted && strings.Contains(string(e.Data), messageID)
	})
	if accepted.TurnID == nil {
		l.fatalf("message.accepted %d has no turn", accepted.Seq)
	}
	return *accepted.TurnID
}

func (l *agentLog) ended(turn string, timeout time.Duration) (paddock.Event, *paddock.SessionTurnEndedData) {
	l.t.Helper()
	e := l.wait("session.turn.ended of "+turn, 0, timeout, inTurn(paddock.EventTypeSessionTurnEnded, turn))
	return e, decode[paddock.SessionTurnEndedData](l, e)
}

func (l *agentLog) completed(turn string) paddock.Event {
	l.t.Helper()
	e, d := l.ended(turn, turnTimeout)
	if d.Outcome != paddock.SessionTurnEndedDataOutcomeCompleted {
		l.fatalf("turn %s ended %s (reason %s, error %s)", turn, d.Outcome, deref(d.Reason), said(d.Error))
	}
	return e
}

func (l *agentLog) messages(turn string, kinds ...paddock.MessageKind) []paddock.Message {
	l.t.Helper()
	var out []paddock.Message
	for _, e := range l.all(inTurn(paddock.EventTypeMessageCreated, turn)) {
		d := decode[paddock.MessageCreatedData](l, e)
		if d.State == paddock.MessageCreatedDataStateComplete && slices.Contains(kinds, d.Message.Kind) {
			out = append(out, d.Message)
		}
	}
	return out
}

func (l *agentLog) reply(turn string) string {
	l.t.Helper()
	var b strings.Builder
	for _, m := range l.messages(turn, paddock.MessageKindAssistantText) {
		b.WriteString(m.Text + "\n")
	}
	return b.String()
}

func wantCode(t *testing.T, what string, err error, codes ...paddock.ErrorCode) {
	t.Helper()
	var apiErr *paddock.APIError
	if errors.As(err, &apiErr) {
		for _, c := range codes {
			if apiErr.Code == c {
				return
			}
		}
	}
	t.Fatalf("%s: %v, want %v", what, err, codes)
}
