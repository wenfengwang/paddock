// SPDX-License-Identifier: AGPL-3.0-only

package viewstore

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func appendOne(t *testing.T, log eventstore.Log, session *string, thread, turn *string, d *corev1.EventData) int64 {
	t.Helper()
	ev := &corev1.Event{SessionId: session, ThreadId: thread, TurnId: turn, Actor: &corev1.Actor{Kind: "user"}, Data: d}
	storetest.Append(t, log, ev)
	return ev.Seq
}

type smallPool struct {
	ctx   context.Context
	pool  *pgxpool.Pool
	log   eventstore.Log
	store *Store
	sess  Session
}

func newSmallPool(t *testing.T, conns int32) *smallPool {
	ctx := context.Background()
	db := storetest.Open(t, storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()}, directorytest.Migrations(),
		storetest.Migrations{Service: link.MigrationService, FS: link.Migrations()},
		storetest.Migrations{Service: livefacts.MigrationService, FS: livefacts.Migrations()})
	cfg, err := pgxpool.ParseConfig(db.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = conns
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	es := eventstore.New(pool, pool, db.Changes, eventstore.Options{Hooks: []eventstore.Hook{projection.Apply}})
	agent, session := ids.New("agt"), ids.New("ses")
	log := es.Log(agent)
	appendOne(t, log, nil, nil, nil, &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{
		TemplateVersion: proto.Int64(1), Metadata: &structpb.Struct{}}}})
	created := appendOne(t, log, &session, nil, nil, &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: &corev1.SessionLifecycleCreatedData{
		Harness: "claude-code", Config: &corev1.LayerConfig{}, Metadata: &structpb.Struct{}}}})
	main, turn := "main", "trn_1"
	appendOne(t, log, &session, &main, &turn, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{
		Origin: proto.String("user")}}})
	if err := log.Publish(ctx, 0, eventstore.LiveFrame{Key: "msg_1", Event: &corev1.Event{SessionId: &session, ThreadId: &main, TurnId: &turn, Actor: &corev1.Actor{Kind: "agent"},
		Data: &corev1.EventData{Data: &corev1.EventData_MessagePartial{MessagePartial: &corev1.MessagePartialData{MessageId: "msg_1", Kind: "assistant.text", Text: "so far"}}}}}); err != nil {
		t.Fatal(err)
	}
	return &smallPool{ctx: ctx, pool: pool, log: log, store: New(es, pool, Options{}), sess: Session{AgentID: agent, ID: session, CreatedSeq: created}}
}

func TestConcurrentLiveReadsAndAnAppendFinishOnATwoConnectionPool(t *testing.T) {
	p := newSmallPool(t, 2)
	s, sess, log := p.store, p.sess, p.log
	ctx, cancel := context.WithTimeout(p.ctx, time.Minute)
	defer cancel()
	const readers, rounds = 8, 10
	errs := make(chan error, 2*readers*rounds+1)
	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for range rounds {
				errs <- s.View(ctx, sess, true, func(*view.Fold) error { return nil })
				errs <- s.Watch(sess).Start(ctx, 0, func(*view.Fold, int64, []view.Change, bool) error { return nil })
			}
		})
	}
	wg.Go(func() {
		errs <- log.Change(ctx, func(tx *eventstore.Tx) error {
			return tx.Append(ctx, &corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{
				Changes: map[string]*corev1.FieldChange{"n": {To: structpb.NewNumberValue(1)}}}}}})
		})
	})
	start := time.Now()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("after %s: %v", time.Since(start).Round(time.Millisecond), err)
		}
	}
}

func TestStoreTransactionsLeaveConnectionsToTheRest(t *testing.T) {
	p := newSmallPool(t, 4)
	ctx, cancel := context.WithTimeout(p.ctx, time.Minute)
	defer cancel()
	release := make(chan struct{})
	var inside, most atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Go(func() {
			errs <- p.store.View(ctx, p.sess, true, func(*view.Fold) error {
				n := inside.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				select {
				case <-release:
				case <-ctx.Done():
				}
				inside.Add(-1)
				return nil
			})
		})
	}
	for inside.Load() < 2 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	var conns []*pgxpool.Conn
	for range 2 {
		c, err := p.pool.Acquire(ctx)
		if err != nil {
			cancel()
			wg.Wait()
			t.Fatalf("with every slot of the store taken, the rest of the gateway got no connection: %v", err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Release()
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := most.Load(); got != 2 {
		t.Fatalf("%d of the store's transactions ran at once on a pool of 4, want 2", got)
	}
}
