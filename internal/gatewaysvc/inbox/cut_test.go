// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type step func(e *env) error

func at(minute int, loop func(*inbox.Service, context.Context) error) step {
	return func(e *env) error { e.at(10, minute); return loop(e.svc, e.ctx) }
}

func commits(n int, loaded ...*linkv1.LoadedEntry) step {
	return func(e *env) error {
		_, err := inboxtest.TryCommit(e.ctx, e.opts.Store, e.svc, e.clock.Now(), inboxtest.Change(e.agent, n, loaded...))
		return err
	}
}

// connects is a daemon that has no run, and hangs up once it is sent what can run.
func connects(e *env) error {
	epoch := e.raiseEpoch()
	err := e.opts.Store.Log(e.agent).Change(e.ctx, func(tx *eventstore.Tx) error { return e.svc.Connected(e.ctx, tx, e.agent, nil, false) })
	if err != nil {
		return err
	}
	ctx, hangUp := context.WithCancel(e.ctx)
	defer hangUp()
	err = e.svc.Serve(ctx, e.agent, epoch, time.Time{}, func(*linkv1.GatewayFrame) bool { hangUp(); return true })
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func finishes(name string, number, run int64, results ...result) step {
	return func(e *env) error {
		ev := &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: name, Number: number, Run: run}, Commit: fmt.Sprintf("%040x", 1)}
		_, err := e.svc.FinishRun(e.ctx, e.agent, finished(ev, results...))
		return err
	}
}

// kept is what the log since seq and the inbox keep of an agent that is alone in its database, but for what is random.
func (e *env) kept(seq int64) string {
	e.t.Helper()
	all := e.row(`SELECT jsonb_build_array(
  (SELECT jsonb_agg(to_jsonb(t) - '{address,tokens,tokens_at}'::text[] ORDER BY name) FROM gw_inbox_entries t),
  (SELECT jsonb_agg(to_jsonb(t) || jsonb_build_object('changed', 0, 'request', length(request)) ORDER BY name, number) FROM gw_inbox_events t),
  (SELECT jsonb_agg(to_jsonb(t) ORDER BY name, key) FROM gw_inbox_ids t))::text`)
	for _, ev := range e.since(seq) {
		ev.RecordedAt = ev.OccurredAt
		all += "\n" + storetest.JSON(ev)
	}
	return regexp.MustCompile(`(agt|evt|msg|ses)_\w+`).ReplaceAllString(all, "$1")
}

// Two agents live the same life. The gateway of one dies in every step before its first statement, the next that tries it before
// the second, and so on until one gets through. No event is lost by it, and nothing happens twice.
func TestAGatewayThatDiesLosesNoEventAndRepeatsNone(t *testing.T) {
	lives, dies := newAgent(t), newAgent(t)
	pool, cut := dies.db.CutPool(t)
	dies.opts.Pool = pool
	dies.opts.Store = eventstore.New(pool, pool, dies.db.Changes, eventstore.Options{Now: dies.clock.Now, Hooks: []eventstore.Hook{projection.Apply}})
	dies.svc = inbox.New(dies.opts)
	cron := every("*/10 * * * *")
	posts := func(e *env) error { return e.tryPost("github", "1") }
	for i, s := range []struct {
		said string
		do   step
	}{
		{"agent.commit.accepted agent.inbox.opened agent.inbox.opened", commits(1, scheduled("cron", "d1", cron), webhook("github", "d1"))},
		{"agent.inbox.received", at(10, (*inbox.Service).Tick)},
		{"agent.inbox.dropped agent.inbox.received", at(20, (*inbox.Service).Tick)},
		{"agent.inbox.received", posts},
		{"", connects},
		{"agent.inbox.handled session.lifecycle.created message.queued session.lifecycle.created message.queued",
			finishes("github", 1, 1, sends("pr-1", "hello", ""), sends("pr-2", "hello", "x"), answers(200, "text/plain", "ok"))},
		{"agent.inbox.received", posts},
		{"", connects},
		{"agent.inbox.failed", finishes("cron", 2, 2, fails(typeError))},
		{"session.lifecycle.created message.queued", at(20, (*inbox.Service).Tell)},
		{"", func(e *env) error {
			_, err := e.svc.Rerun(e.ctx, e.agent, &linkv1.RerunInboxRequest{RequestId: "r1", Name: "github", Number: 1})
			return err
		}},
		{"agent.commit.accepted agent.inbox.closed agent.inbox.dropped agent.inbox.opened", commits(2, scheduled("cron", "d2", cron), webhook("new", "d1"))},
		{"agent.inbox.failed", finishes("github", 2, 1, fails(typeError))},
		{"agent.inbox.dropped", at(21, (*inbox.Service).Sweep)},
		{"", connects},
		{"agent.inbox.handled", finishes("cron", 2, 3)},
	} {
		seq, n := lives.head(), 0
		if err := s.do(lives); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		for cut.After(n); s.do(dies) != nil && cut.Off(); cut.After(n) {
			n++
		}
		cut.Off()
		got, want := dies.kept(seq), lives.kept(seq)
		if said := strings.Join(types(lives.since(seq)), " "); said != s.said || n == 0 || got != want {
			t.Fatalf("step %d says %q, want %q. Cut %d times it leaves\n%s\nwant\n%s", i, said, s.said, n, got, want)
		}
	}
}
