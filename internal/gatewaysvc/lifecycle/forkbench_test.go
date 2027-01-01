// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func TestForkBench(t *testing.T) {
	total, _ := strconv.Atoi(os.Getenv("PADDOCK_FORK_BENCH"))
	if total == 0 {
		t.Skip("set PADDOCK_FORK_BENCH to the event count")
	}
	ctx := context.Background()
	db := storetest.Open(t,
		storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()},
		directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
	)
	store := db.Store(eventstore.Options{}, projection.Apply)
	cfg := db.Pool.Config()
	cfg.ConnConfig.RuntimeParams["application_name"] = "copy"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	copying := eventstore.New(pool, pool, db.Changes, eventstore.Options{Hooks: []eventstore.Hook{projection.Apply}})
	svc := lifecycle.New(lifecycle.Options{Store: copying, Pool: pool, Forked: func(context.Context, string, string) error { return nil }})
	source := ids.New("agt")
	rng := rand.New(rand.NewSource(1))
	actor, system := &corev1.Actor{Kind: "user", Id: ptr("usr_1")}, &corev1.Actor{Kind: "agent"}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ev := func(typ string, session, thread, turn *string, a *corev1.Actor, d *corev1.EventData) *corev1.Event {
		at = at.Add(time.Millisecond)
		return &corev1.Event{Id: ids.New("evt"), Type: typ, SessionId: session, ThreadId: thread, TurnId: turn, Actor: a, OccurredAt: corejson.FormatTime(at), Data: d}
	}
	text := func() string {
		sizes := []int{120, 400, 900, 1500, 2500, 4000}
		n := sizes[rng.Intn(len(sizes))]
		return strings.Repeat("lorem ipsum dolor sit amet ", n/27+1)[:n]
	}
	var batch []*corev1.Event
	var bytes int64
	count := 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		storetest.Append(t, store.Log(source), batch...)
		batch = nil
	}
	add := func(e *corev1.Event) {
		batch = append(batch, e)
		bytes += int64(proto.Size(e.Data))
		count++
		if len(batch) >= 2000 {
			flush()
		}
	}
	seedStart := time.Now()
	add(ev("agent.lifecycle.created", nil, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{
		AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{Metadata: &structpb.Struct{}}}}))
	main := projection.MainThread
	var sessions []string
	created, deleted, questions, runs := 0, 0, 0, 0
	for count < total {
		if len(sessions) == 0 || rng.Intn(20) == 0 {
			created++
			s := ids.New("ses")
			sessions = append(sessions, s)
			add(ev("session.lifecycle.created", &s, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{
				SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{Harness: "claude-code", Config: &corev1.LayerConfig{}, Metadata: &structpb.Struct{}}}}))
			hs := "hs-" + s
			add(ev("session.thread.started", &s, &main, nil, system, &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{
				SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "main", HarnessSessionId: &hs}}}))
		}
		if len(sessions) > 20 && rng.Intn(150) == 0 {
			i := rng.Intn(len(sessions))
			d := sessions[i]
			sessions = append(sessions[:i], sessions[i+1:]...)
			deleted++
			add(ev("session.lifecycle.deleted", &d, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleDeleted{SessionLifecycleDeleted: &corev1.SessionLifecycleDeletedData{}}}))
		}
		s := sessions[rng.Intn(len(sessions))]
		turn := ids.New("trn")
		m := &corev1.Message{Id: ids.New("msg"), Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text()}}, Metadata: &structpb.Struct{}}
		add(ev("message.queued", &s, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}))
		add(ev("session.turn.started", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
			SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}))
		add(ev("message.accepted", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: m.GetId()}}}))
		if rng.Intn(10) == 0 {
			asked := ev("session.question.asked", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
				SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{Id: "q1", Prompt: text(), FreeText: true}}}}})
			answer := ev("session.question.answered", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{
				SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{QuestionId: asked.Id, By: "user"}}})
			answer.Cause = &asked.Id
			add(asked)
			add(answer)
			questions++
		}
		if rng.Intn(10) == 0 {
			targets := make([]string, 1+rng.Intn(3))
			for i := range targets {
				targets[i] = sessions[rng.Intn(len(sessions))]
			}
			runs++
			add(ev("agent.inbox.handled", nil, nil, nil, system, &corev1.EventData{Data: &corev1.EventData_AgentInboxHandled{AgentInboxHandled: &corev1.AgentInboxHandledData{
				Name: "hook", Number: int64(runs), Run: 1, SessionIds: targets}}}))
		}
		for range 8 + rng.Intn(30) {
			out := &corev1.Message{Id: ids.New("msg"), Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: text()}}, Metadata: &structpb.Struct{}}
			add(ev("message.created", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_MessageCreated{MessageCreated: &corev1.MessageCreatedData{Message: out}}}))
		}
		add(ev("session.turn.ended", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{
			SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}}))
	}
	for i, s := range sessions[:min(20, len(sessions))] {
		m := &corev1.Message{Id: ids.New("msg"), Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text()}}, Metadata: &structpb.Struct{}}
		add(ev("message.queued", &s, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: m}}}))
		if i%2 == 0 {
			turn := ids.New("trn")
			add(ev("session.turn.started", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
				SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}))
			add(ev("message.accepted", &s, &main, &turn, system, &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: m.GetId()}}}))
		}
	}
	stopEvent := ev("agent.sandbox.rebooted", nil, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{
		AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "cold_boot"}}})
	add(stopEvent)
	flush()
	seed := time.Since(seedStart)

	var other string
	{
		other = ids.New("agt")
		e := ev("agent.lifecycle.created", nil, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{
			AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{Metadata: &structpb.Struct{}}}})
		storetest.Append(t, store.Log(other), e)
	}

	var peak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var ms goruntime.MemStats
		for {
			goruntime.ReadMemStats(&ms)
			if ms.HeapInuse > peak.Load() {
				peak.Store(ms.HeapInuse)
			}
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	goruntime.GC()
	var base goruntime.MemStats
	goruntime.ReadMemStats(&base)

	logOnly := ids.New("agt")
	if err := pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error { return eventstore.MarkPending(ctx, tx, logOnly, source) }); err != nil {
		t.Fatal(err)
	}
	logStart := time.Now()
	if err := copying.Log(logOnly).Fork(ctx, eventstore.ForkOptions{Source: source, Stop: stopEvent.Id,
		Check:  func(context.Context, pgx.Tx) error { return nil },
		Rename: func(e *corev1.Event) { view.Rename(e.ProtoReflect(), logOnly) },
		Copied: func(context.Context, *eventstore.Tx) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	logCopy := time.Since(logStart)

	probe := func(agent string, done <-chan struct{}) chan []time.Duration {
		out := make(chan []time.Duration, 1)
		go func() {
			var took []time.Duration
			for {
				select {
				case <-done:
					out <- took
					return
				case <-time.After(10 * time.Millisecond):
				}
				e := ev("agent.metadata.updated", nil, nil, nil, actor, &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{}}})
				start := time.Now()
				if err := store.Log(agent).Change(ctx, func(tx *eventstore.Tx) error { return tx.Append(ctx, e) }); err != nil {
					t.Error(err)
				}
				took = append(took, time.Since(start))
			}
		}()
		return out
	}
	type lockSample struct{ samples, seen, waiting, waitingOnCopy, rowsLockedByCopy int }
	sampleLocks := func(done <-chan struct{}) chan lockSample {
		out := make(chan lockSample, 1)
		go func() {
			var r lockSample
			for {
				select {
				case <-done:
					out <- r
					return
				case <-time.After(20 * time.Millisecond):
				}
				var pid *int32
				var xid *string
				var waiting, waitingOnCopy, rows int
				err := db.Pool.QueryRow(ctx, `WITH c AS (SELECT a.pid, a.backend_xid::text AS xid FROM pg_stat_activity a WHERE a.application_name = 'copy' AND a.xact_start IS NOT NULL LIMIT 1)
SELECT (SELECT pid FROM c), (SELECT xid FROM c),
  (SELECT count(*) FROM pg_locks WHERE NOT granted AND pid <> pg_backend_pid()),
  (SELECT count(*) FROM pg_locks w, c WHERE NOT w.granted AND c.pid = ANY(pg_blocking_pids(w.pid))),
  (SELECT count(*) FROM gw_agents g, c WHERE g.agent_id = ANY($1) AND g.xmax::text = c.xid)`, []string{source, other}).Scan(&pid, &xid, &waiting, &waitingOnCopy, &rows)
				if err != nil {
					t.Error(err)
					continue
				}
				r.samples++
				if pid != nil {
					r.seen++
				}
				r.waiting = max(r.waiting, waiting)
				r.waitingOnCopy = max(r.waitingOnCopy, waitingOnCopy)
				r.rowsLockedByCopy = max(r.rowsLockedByCopy, rows)
			}
		}()
		return out
	}
	quantiles := func(d []time.Duration) string {
		if len(d) == 0 {
			return "n=0"
		}
		slices.Sort(d)
		at := func(q int) time.Duration { return d[min(len(d)-1, len(d)*q/100)].Round(100 * time.Microsecond) }
		return fmt.Sprintf("n=%d,p50=%s,p99=%s,max=%s", len(d), at(50), at(99), d[len(d)-1].Round(100*time.Microsecond))
	}
	target := ids.New("agt")
	if err := svc.BeginFork(ctx, source, target, "op_bench", ""); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	otherTook, sourceTook, locks := probe(other, done), probe(source, done), sampleLocks(done)
	forkStart := time.Now()
	sessionMap, err := svc.CopyLog(ctx, source, target, "op_bench", stopEvent.Id)
	fork := time.Since(forkStart)
	close(done)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM gw_events WHERE agent_id = $1`, target).Scan(&n); err != nil {
		t.Fatal(err)
	}
	l, took := <-locks, quantiles(<-otherTook)+" append_source="+quantiles(<-sourceTook)
	done = make(chan struct{})
	otherTook, sourceTook = probe(other, done), probe(source, done)
	deleteStart := time.Now()
	if err := copying.Log(target).Delete(ctx, func(tx *eventstore.Tx) error { return projection.Purge(ctx, tx, target) }); err != nil {
		t.Fatal(err)
	}
	gone := time.Since(deleteStart)
	close(done)
	close(stop)
	fmt.Printf("FORKBENCH events=%d data_bytes=%d sessions_created=%d sessions_deleted=%d questions=%d runs=%d seed=%s log_copy_only=%s copylog_total=%s copied=%d sessions_mapped=%d heap_base=%dMiB peak_heap=%dMiB append_other=%s lock_samples=%d copy_seen=%d max_waiting_locks=%d max_waiting_on_copy=%d source_or_other_rows_locked_by_copy=%d delete=%s append_other=%s append_source=%s\n",
		count, bytes, created, deleted, questions, runs, seed.Round(time.Millisecond), logCopy.Round(time.Millisecond), fork.Round(time.Millisecond), n, len(sessionMap),
		base.HeapInuse>>20, peak.Load()>>20, took, l.samples, l.seen, l.waiting, l.waitingOnCopy, l.rowsLockedByCopy, gone.Round(time.Millisecond), quantiles(<-otherTook), quantiles(<-sourceTook))
}
