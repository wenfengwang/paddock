// SPDX-License-Identifier: AGPL-3.0-only

package storetest

import (
	"context"
	"io/fs"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/jobs"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

type Migrations struct {
	Service string
	FS      fs.FS
}

type DB struct {
	URL     string
	Pool    *pgxpool.Pool
	Changes *changes.Changes
}

func Open(t testing.TB, extra ...Migrations) *DB {
	t.Helper()
	ctx := context.Background()
	url := pgtest.URL(t)
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	all := append([]Migrations{{Service: eventstore.MigrationService, FS: eventstore.Migrations()}}, extra...)
	for _, m := range all {
		if err := migrate.Apply(ctx, pool, m.Service, m.FS); err != nil {
			t.Fatal(err)
		}
	}
	if err := jobs.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	db := &DB{URL: url, Pool: pool}
	db.Listen(t)
	return db
}

// Listen gives the database another connection that listens for its changes, as each instance of a service has one.
func (d *DB) Listen(t testing.TB) {
	t.Helper()
	var err error
	if d.Changes, err = changes.New(context.Background(), d.Pool, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Changes.Close)
}

// AgentChanged tells that the agent changed in a way that no event records.
func (d *DB) AgentChanged(t testing.TB, agentID string) {
	t.Helper()
	if err := changes.BeginFunc(context.Background(), d.Pool, func(tx *changes.Tx) error {
		tx.Tell(eventstore.AgentTopic(agentID))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Store opens the store. Its hooks write what follows from events.
func (d *DB) Store(opts eventstore.Options, hooks ...eventstore.Hook) *eventstore.Store {
	opts.Hooks = append(opts.Hooks, hooks...)
	return eventstore.New(d.Pool, d.Pool, d.Changes, opts)
}

// Reader waits for each next item of a log.
type Reader struct {
	ctx    context.Context
	from   *eventstore.Follower
	signal <-chan struct{}
	wait   bool
	items  []eventstore.Item
}

func Read(ctx context.Context, t testing.TB, log eventstore.Log, after int64, f eventstore.Filter) *Reader {
	t.Helper()
	return &Reader{ctx: ctx, from: log.Follow(after, f), signal: log.Signal(ctx)}
}

func (r *Reader) Next() (eventstore.Item, error) {
	for len(r.items) == 0 {
		if r.wait {
			select {
			case <-r.ctx.Done():
				return eventstore.Item{}, r.ctx.Err()
			case <-r.signal:
			}
		}
		items, more, err := r.from.Look(r.ctx)
		if r.items, r.wait = items, !more && err == nil; err != nil {
			return eventstore.Item{}, err
		}
	}
	it := r.items[0]
	r.items = r.items[1:]
	return it, nil
}

// Rows is how many rows each table has of an agent.
func (d *DB) Rows(t testing.TB, agentID string) map[string]int {
	t.Helper()
	ctx, out := context.Background(), map[string]int{}
	rows, err := d.Pool.Query(ctx, `SELECT DISTINCT table_name::text FROM information_schema.columns WHERE column_name = 'agent_id' AND table_schema = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var n int
		if err := d.Pool.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE agent_id = $1`, agentID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			out[table] = n
		}
	}
	return out
}

// Fill gives an agent a row in every table that has rows of agents. A table that somebody adds gets one too.
func (d *DB) Fill(t testing.TB, agentID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := d.Pool.Exec(ctx, `DO $$ DECLARE c record; BEGIN
  FOR c IN SELECT conrelid::regclass AS t, conname FROM pg_constraint WHERE contype = 'c' AND connamespace = current_schema()::regnamespace AND conrelid <> 0 LOOP
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', c.t, c.conname);
  END LOOP;
END $$`); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Pool.Query(ctx, `SELECT table_name::text, jsonb_object_agg(column_name, CASE
  WHEN column_name = 'agent_id' THEN to_jsonb($1::text)
  WHEN data_type IN ('bigint', 'integer', 'double precision') THEN '1'
  WHEN data_type = 'boolean' THEN 'false'
  WHEN data_type = 'jsonb' THEN '{}'
  WHEN data_type = 'ARRAY' THEN '[]'
  WHEN data_type LIKE 'timestamp%' THEN to_jsonb(now())
  WHEN data_type = 'bytea' THEN '"\\x"'
  ELSE '"x"' END)
FROM information_schema.columns WHERE table_schema = current_schema() AND is_nullable = 'NO'
GROUP BY table_name HAVING bool_or(column_name = 'agent_id')`, agentID)
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ Table, Values string }
	filled, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil || len(filled) == 0 {
		t.Fatalf("%d tables have rows of agents: %v", len(filled), err)
	}
	for _, r := range filled {
		if _, err := d.Pool.Exec(ctx, `INSERT INTO `+r.Table+` SELECT (jsonb_populate_record(NULL::`+r.Table+`, $1)).* ON CONFLICT DO NOTHING`, r.Values); err != nil {
			t.Fatalf("a row of %s: %v", r.Table, err)
		}
	}
}

// Raise fences off whoever is connected, and returns the log's new epoch.
func Raise(t testing.TB, log eventstore.Log) (epoch int64) {
	t.Helper()
	if err := log.Change(context.Background(), func(tx *eventstore.Tx) error {
		err := tx.Raise(context.Background())
		epoch = tx.Epoch
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return epoch
}

// Append appends the events to a log and sets their offsets.
func Append(t testing.TB, log eventstore.Log, events ...*corev1.Event) {
	t.Helper()
	if err := log.Change(context.Background(), func(tx *eventstore.Tx) error { return tx.Append(context.Background(), events...) }); err != nil {
		t.Fatalf("append: %v", err)
	}
}

// Data is the data of an event of type typ, given as JSON.
func Data(typ, raw string) *corev1.EventData {
	d, err := corejson.UnmarshalEventData(typ, []byte(raw))
	if err != nil {
		panic(err)
	}
	return d
}

// JSON is how the log writes m.
func JSON(m proto.Message) string {
	b, err := corejson.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}
