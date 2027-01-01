// SPDX-License-Identifier: AGPL-3.0-only

package livefacts_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func open(t *testing.T) *storetest.DB {
	return storetest.Open(t, storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: livefacts.MigrationService, FS: livefacts.Migrations()})
}

func newSession(t *testing.T, db *storetest.DB) (agent, session string, log eventstore.Log) {
	agent, session = ids.New("agt"), ids.New("ses")
	log = db.Store(eventstore.Options{}, projection.Apply).Log(agent)
	storetest.Append(t, log, &corev1.Event{Data: storetest.Data("agent.lifecycle.created", `{"metadata":{}}`)},
		&corev1.Event{SessionId: &session, Data: storetest.Data("session.lifecycle.created", `{"harness":"codex","config":{},"metadata":{}}`)})
	return agent, session, log
}

func TestWhatAReportLeavesOutStays(t *testing.T) {
	ctx, db, now := t.Context(), open(t), time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	agent, session, log := newSession(t, db)
	event := &corev1.Event{SessionId: &session, Data: storetest.Data("session.metadata.updated", `{"changes":{}}`)}
	storetest.Append(t, log, event)
	read := func(list bool) view.Beside {
		t.Helper()
		b := &pgx.Batch{}
		out := livefacts.Queue(b, []string{session}, list, now)
		if err := db.Pool.SendBatch(ctx, b).Close(); err != nil {
			t.Fatal(err)
		}
		return out[session]
	}
	first, second := &corev1.LiveFacts{Model: proto.String("one")}, &corev1.LiveFacts{Model: proto.String("two")}
	model := &corev1.LiveWork{Threads: []*corev1.LiveThread{{Id: "sub_1", Model: proto.String("opus")}}}
	at := func(seconds int) string { return corejson.FormatTime(now.Add(time.Duration(seconds) * time.Second)) }
	var epoch int64
	for _, c := range []struct {
		what    string
		epoch   int64
		report  *linkv1.LiveReport
		changed bool
		facts   *corev1.LiveFacts
		at      string
		work    *corev1.LiveWork
	}{
		{"facts", 0, &linkv1.LiveReport{Facts: first, CheckedAt: at(1)}, true, first, at(1), nil},
		{"the same facts later", 0, &linkv1.LiveReport{Facts: first, CheckedAt: at(2)}, false, first, at(2), nil},
		{"work", 0, &linkv1.LiveReport{Work: model, AsOf: &event.Id}, true, first, at(2), model},
		{"the same work", 0, &linkv1.LiveReport{Work: model, AsOf: &event.Id}, false, first, at(2), model},
		{"other facts", 0, &linkv1.LiveReport{Facts: second, CheckedAt: at(3)}, true, second, at(3), model},
		{"facts from before", 0, &linkv1.LiveReport{Facts: first, CheckedAt: at(2)}, false, second, at(3), model},
		{"work of a daemon that has stored nothing of the session yet", 0, &linkv1.LiveReport{Work: &corev1.LiveWork{}}, false, second, at(3), model},
		{"work of an event that is not in the log", 0, &linkv1.LiveReport{Work: model, AsOf: proto.String("evt_next")}, true, second, at(3), nil},
		{"work of the next daemon", 1, &linkv1.LiveReport{Work: &corev1.LiveWork{}, AsOf: &event.Id}, true, second, at(3), &corev1.LiveWork{}},
		{"facts of the one before", 0, &linkv1.LiveReport{Facts: first, CheckedAt: at(9)}, false, second, at(3), &corev1.LiveWork{}},
	} {
		if c.epoch > epoch {
			epoch = storetest.Raise(t, log)
		}
		c.report.SessionId = session
		changed, err := livefacts.Report(ctx, db.Pool, agent, c.epoch, c.report)
		if err != nil || changed != c.changed {
			t.Errorf("%s: changed %v, want %v: %v", c.what, changed, c.changed, err)
		}
		got := read(false)
		if !proto.Equal(got.Live.GetFacts(), c.facts) || got.Live.GetCheckedAt() != c.at || !proto.Equal(got.Work, c.work) || (c.work != nil) != (got.AsOf == event.Seq) {
			t.Errorf("%s: read %v and %v of the event %d, want %v at %s and %v", c.what, got.Live, got.Work, got.AsOf, c.facts, c.at, c.work)
		}
	}
	if got := read(true); got.Live != nil || got.Work != nil || got.Away {
		t.Errorf("a list reads %v", got)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO gw_links (agent_id, gateway_instance, address, epoch, instance_id, last_heard) VALUES ($1, 'gw', '', 1, 'inst', $2)`,
		agent, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if one, listed := read(false), read(true); !one.Away || !listed.Away || one.Live == nil {
		t.Errorf("with a daemon that is away: %v, in a list %v", one, listed)
	}
}

func TestADaemonIsAwayWhenNobodyHearsIt(t *testing.T) {
	now := time.Now()
	ago := func(seconds int) *time.Time {
		at := now.Add(-time.Duration(seconds) * time.Second)
		return &at
	}
	for _, c := range []struct {
		what                string
		disconnected, heard *time.Time
		away                bool
	}{
		{"no link yet", nil, nil, false},
		{"linked", nil, ago(45), false},
		{"linked to a gateway that is gone", nil, ago(46), true},
		{"on its way to another gateway", ago(5), ago(5), false},
		{"disconnected", ago(6), ago(6), true},
	} {
		if got := livefacts.Away(c.disconnected, c.heard, now); got != c.away {
			t.Errorf("%s: away %v, want %v", c.what, got, c.away)
		}
	}
}

func TestAReportDuringADeletionLeavesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := open(t)
	count := func(query string, args ...any) (n int) {
		if err := db.Pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	kept := func(agent string) int {
		return count(`SELECT (SELECT count(*) FROM gw_session_live WHERE agent_id = $1) + (SELECT count(*) FROM gw_agent_harness WHERE agent_id = $1)`, agent)
	}
	for name, report := range map[string]func(agent, session string) error{
		"of a session": func(agent, session string) error {
			_, err := livefacts.Report(ctx, db.Pool, agent, 0, &linkv1.LiveReport{SessionId: session, Facts: &corev1.LiveFacts{}, CheckedAt: corejson.FormatTime(time.Now())})
			return err
		},
		"of a harness": func(agent, _ string) error {
			return livefacts.ReportHarness(ctx, db.Pool, agent, 0, "codex", &publicv1.AgentHarness{}, time.Now())
		},
	} {
		agent, session, log := newSession(t, db)
		if err := report(agent, session); err != nil || kept(agent) != 1 {
			t.Fatalf("a report %s is not kept: %v", name, err)
		}
		done := make(chan error, 1)
		if err := log.Delete(ctx, func(tx *eventstore.Tx) error {
			err := livefacts.Purge(ctx, tx, agent)
			go func() { done <- report(agent, session) }()
			for len(done) == 0 && count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
				time.Sleep(time.Millisecond)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil || kept(agent) != 0 {
			t.Errorf("a report %s that came while its agent was deleted left %d rows: %v", name, kept(agent), err)
		}
	}
}
