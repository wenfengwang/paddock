// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const wait = time.Minute

func newAgent(t *testing.T) *env {
	e := newEnv(t)
	e.createAgent()
	return e
}

var webhook, scheduled = inboxtest.Webhook, inboxtest.Schedule

// change is a commit after which paddock.yaml lists what was loaded.
func (e *env) change(loaded ...*linkv1.LoadedEntry) inbox.Change {
	return inboxtest.Change(e.agent, e.commits+1, loaded...)
}

func (e *env) plan(c inbox.Change) *inbox.Plan {
	e.t.Helper()
	p, err := e.svc.Plan(e.ctx, e.db.Pool, c)
	if err != nil {
		e.t.Fatalf("plan: %v", err)
	}
	return p
}

func (e *env) commit(c inbox.Change) *inbox.Plan {
	e.t.Helper()
	p := inboxtest.Commit(e.t, e.store, e.svc, e.clock.Now(), c)
	e.live = c.Commit
	e.commits++
	return p
}

type entry struct {
	URL, Status, Commit, Error string
	NextRunAt                  *time.Time
	Queued, Failed             int64
}

func (e *env) entries() map[string]entry {
	e.t.Helper()
	list, err := e.svc.Entries(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]entry{}
	for _, en := range list {
		got := entry{URL: en.GetUrl(), Status: en.Status, Commit: en.Commit, Error: en.GetError(), Queued: en.QueuedEvents, Failed: en.FailedEvents}
		if en.NextRunAt != nil {
			at, err := corejson.ParseTime(*en.NextRunAt)
			if err != nil {
				e.t.Fatal(err)
			}
			got.NextRunAt = &at
		}
		out[en.Name] = got
	}
	return out
}

func (e *env) url(name string) string {
	e.t.Helper()
	u := e.entries()[name].URL
	if !strings.HasPrefix(u, publicURL+"/v1/inbox/") {
		e.t.Fatalf("inbox %s has the address %q", name, u)
	}
	return u
}

func (e *env) eventsOf(name string) []*publicv1.InboxEvent {
	e.t.Helper()
	list, err := e.svc.Events(e.ctx, e.db.Pool, inbox.EventQuery{AgentID: e.agent, Name: name, Limit: 1000})
	if err != nil {
		e.t.Fatal(err)
	}
	slices.Reverse(list)
	return list
}

// states are an entry's events in order, such as "1 done, 2 failed".
func (e *env) states(name string) string {
	e.t.Helper()
	var out []string
	for _, ev := range e.eventsOf(name) {
		out = append(out, fmt.Sprintf("%d %s", ev.Number, ev.Status))
	}
	return strings.Join(out, ", ")
}

// post sends an event to an entry and returns its number.
func (e *env) post(name, body string) int64 {
	e.t.Helper()
	if err := e.tryPost(name, body); err != nil {
		e.t.Fatal(err)
	}
	list := e.eventsOf(name)
	return list[len(list)-1].Number
}

// tryPost sends body to an entry and hangs up.
func (e *env) tryPost(name, body string) error {
	ctx, hangUp := context.WithCancel(e.ctx)
	r, w := io.Pipe()
	defer r.Close()
	go func() { io.WriteString(w, body); hangUp(); w.Close() }()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, e.url(name), r)
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if e.svc.ServeHTTP(rec, req); rec.Code != http.StatusOK {
		return fmt.Errorf("a post to %s = %d", name, rec.Code)
	}
	return nil
}

// daemon is the agent's daemon as the inbox sees it: what the link sends it, and the calls it makes.
type daemon struct {
	e      *env
	svc    *inbox.Service
	frames chan *linkv1.GatewayFrame
	states []*linkv1.InboxState
	end    chan error
	cancel context.CancelFunc
}

func (e *env) connect(runs ...*linkv1.InboxRunRef) *daemon { return e.connectTo(e.svc, false, runs...) }

func (e *env) connectTo(svc *inbox.Service, fresh bool, runs ...*linkv1.InboxRunRef) *daemon {
	e.t.Helper()
	epoch := e.raiseEpoch()
	if err := e.store.Log(e.agent).Change(e.ctx, func(tx *eventstore.Tx) error {
		return svc.Connected(e.ctx, tx, e.agent, runs, fresh)
	}); err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	d := &daemon{e: e, svc: svc, frames: make(chan *linkv1.GatewayFrame, 1024), end: make(chan error, 1), cancel: cancel}
	go func() {
		d.end <- svc.Serve(ctx, e.agent, epoch, time.Time{}, func(f *linkv1.GatewayFrame) bool {
			select {
			case d.frames <- f:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	e.t.Cleanup(d.close)
	return d
}

func (e *env) raiseEpoch() int64 {
	e.t.Helper()
	return storetest.Raise(e.t, e.store.Log(e.agent))
}

func (d *daemon) close() {
	d.cancel()
	err := <-d.end
	d.end <- err
}

func (d *daemon) next(within time.Duration) *linkv1.InboxEvent {
	timeout := time.After(within)
	for {
		select {
		case f := <-d.frames:
			if st := f.GetInboxState(); st != nil {
				d.states = append(d.states, st)
				continue
			}
			return f.GetInboxEvent()
		case <-timeout:
			return nil
		}
	}
}

// run waits for the next event it is to run.
func (d *daemon) run() *linkv1.InboxEvent {
	d.e.t.Helper()
	ev := d.next(wait)
	if ev == nil {
		d.e.t.Fatalf("no event came within %v", wait)
	}
	return ev
}

func (d *daemon) runs(refs ...string) []*linkv1.InboxEvent {
	d.e.t.Helper()
	var out []*linkv1.InboxEvent
	var got []string
	for range refs {
		ev := d.run()
		out = append(out, ev)
		got = append(got, refString(ev.GetRef()))
	}
	slices.Sort(got)
	slices.Sort(refs)
	if !slices.Equal(got, refs) {
		d.e.t.Fatalf("the daemon got the runs %v, want %v", got, refs)
	}
	return out
}

func (d *daemon) idle() {
	d.e.t.Helper()
	if ev := d.next(200 * time.Millisecond); ev != nil {
		d.e.t.Fatalf("an event came that should wait: %s", refString(ev.GetRef()))
	}
}

// refString is a run as entry/event/run.
func refString(r *linkv1.InboxRunRef) string {
	return fmt.Sprintf("%s/%d/%d", r.GetName(), r.GetNumber(), r.GetRun())
}

type result func(*linkv1.FinishInboxRunRequest)

func sends(session, text, id string) result {
	return func(r *linkv1.FinishInboxRunRequest) {
		r.Messages = append(r.Messages, &linkv1.InboxMessage{Session: session, Text: text, Id: id})
	}
}

func answers(status int32, contentType, body string) result {
	return func(r *linkv1.FinishInboxRunRequest) {
		r.Response = &linkv1.InboxResponse{Status: status, Body: []byte(body)}
		if contentType != "" {
			r.Response.Headers = []*linkv1.HttpHeader{{Name: "content-type", Value: contentType}}
		}
	}
}

func fails(message string) result {
	return func(r *linkv1.FinishInboxRunRequest) {
		r.Error = &linkv1.InboxError{Message: message, File: "inbox/github.ts", Line: 10, Column: 43}
	}
}

func finished(ev *linkv1.InboxEvent, results ...result) *linkv1.FinishInboxRunRequest {
	r := &linkv1.FinishInboxRunRequest{Ref: ev.GetRef(), Commit: ev.GetCommit(), StartedAt: corejson.FormatTime(time.Now()), DurationMs: 12}
	for _, f := range results {
		f(r)
	}
	return r
}

func (d *daemon) finish(ev *linkv1.InboxEvent, results ...result) *linkv1.FinishInboxRunResponse {
	d.e.t.Helper()
	resp, err := d.svc.FinishRun(d.e.ctx, d.e.agent, finished(ev, results...))
	if err != nil {
		d.e.t.Fatalf("finish %s: %v", refString(ev.GetRef()), err)
	}
	return resp
}

// messages are the texts queued since seq, each after the session that got it, as its external id or its own.
func (e *env) messages(seq int64) []string {
	e.t.Helper()
	var out []string
	for _, ev := range e.since(seq) {
		if ev.Type != "message.queued" {
			continue
		}
		var name string
		if err := e.db.Pool.QueryRow(e.ctx, `SELECT coalesce(key, session_id) FROM gw_sessions WHERE session_id = $1`, *ev.SessionId).Scan(&name); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, name+": "+ev.GetData().GetMessageQueued().GetMessage().GetText().GetText())
	}
	return out
}

func ofType(evs []*corev1.Event, typ string) []*corev1.Event {
	return slices.DeleteFunc(slices.Clone(evs), func(ev *corev1.Event) bool { return ev.Type != typ })
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Pool.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) sweep() {
	e.t.Helper()
	if err := e.svc.Sweep(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) report(r *linkv1.ReportInboxEntriesRequest) {
	e.t.Helper()
	if r.Commit == "" {
		r.Commit = e.live
	}
	if err := e.svc.ReportEntries(e.ctx, e.agent, r); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) purge() {
	e.t.Helper()
	if err := pgx.BeginFunc(e.ctx, e.db.Pool, func(tx pgx.Tx) error { return inbox.Purge(e.ctx, tx, e.agent) }); err != nil {
		e.t.Fatal(err)
	}
}

func mustID(t *testing.T, kind, id string) {
	t.Helper()
	if !ids.Valid(kind, id) {
		t.Fatalf("%q is no %s id", id, kind)
	}
}
