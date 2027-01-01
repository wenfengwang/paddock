// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestQuestionTimeoutIsUniqueByArgs(t *testing.T) {
	ctx := context.Background()
	db := pgtest.Pool(t)
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	ins, err := river.NewClient(riverpgxv5.New(db), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Minute)
	insert := func(args QuestionTimeoutArgs) (int64, bool) {
		t.Helper()
		var id int64
		var dup bool
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		res, err := ins.InsertTx(ctx, tx, args, nil)
		if err != nil {
			t.Fatal(err)
		}
		id, dup = res.Job.ID, res.UniqueSkippedAsDuplicate
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return id, dup
	}
	first, dup := insert(QuestionTimeoutArgs{AgentID: "agt_1", QuestionID: "evt_1", TimeoutAt: at})
	if dup {
		t.Fatal("the first timeout was a duplicate")
	}
	again, dup := insert(QuestionTimeoutArgs{AgentID: "agt_1", QuestionID: "evt_1", TimeoutAt: at})
	if !dup || again != first {
		t.Fatalf("a second insert of the same timeout: id %d dup %v", again, dup)
	}
	if _, dup := insert(QuestionTimeoutArgs{AgentID: "agt_1", QuestionID: "evt_1", TimeoutAt: at.Add(time.Minute)}); dup {
		t.Fatal("a timeout at another time was a duplicate")
	}
	var state, queue string
	var scheduled time.Time
	if err := db.QueryRow(ctx, "SELECT state, queue, scheduled_at FROM river_job WHERE id = $1", first).Scan(&state, &queue, &scheduled); err != nil {
		t.Fatal(err)
	}
	if state != "scheduled" || queue != "default" || !scheduled.Equal(at) {
		t.Fatalf("timeout job %s %s %v", state, queue, scheduled)
	}
	tx, _ := db.Begin(ctx)
	if _, err := ins.InsertTx(ctx, tx, QuestionTimeoutArgs{AgentID: "agt_2", QuestionID: "evt_1", TimeoutAt: at}, nil); err != nil {
		t.Fatal(err)
	}
	tx.Rollback(ctx)
	var left int
	if err := db.QueryRow(ctx, "SELECT COUNT(*) FROM river_job WHERE args->>'agentId' = 'agt_2'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("a rolled-back transaction left %d jobs (%v)", left, err)
	}
}
