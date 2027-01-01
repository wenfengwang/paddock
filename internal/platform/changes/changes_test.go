// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/platform/pgdb"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// A trace calls after when a statement that starts with sql has ended.
type trace struct {
	sql   string
	after func(conn *pgx.Conn)
}

type traced struct{}

func (tr *trace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, traced{}, tr.after != nil && strings.HasPrefix(q.SQL, tr.sql))
}

func (tr *trace) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	if ctx.Value(traced{}).(bool) {
		tr.after(conn)
	}
}

type db struct {
	*testing.T
	url   string
	pool  *pgxpool.Pool
	trace trace
	heard *pgx.Conn
}

// open gives a database with a table and a connection that hears what is told in it.
func open(t *testing.T) *db {
	t.Helper()
	d := &db{T: t, url: pgtest.URL(t)}
	limited, err := pgdb.OpenPool(t.Context(), d.url)
	d.check(err)
	config := limited.Config()
	limited.Close()
	config.ConnConfig.Tracer = &d.trace
	d.pool, err = pgxpool.NewWithConfig(t.Context(), config)
	d.check(err)
	t.Cleanup(d.pool.Close)
	d.heard, err = pgx.Connect(t.Context(), d.url)
	d.check(err)
	t.Cleanup(func() { d.heard.Close(context.Background()) })
	d.exec(`CREATE TABLE facts (n int UNIQUE DEFERRABLE INITIALLY DEFERRED)`)
	_, err = d.heard.Exec(t.Context(), "LISTEN "+channel)
	d.check(err)
	return d
}

func (d *db) check(err error) {
	d.Helper()
	if err != nil {
		d.Fatal(err)
	}
}

func (d *db) exec(sql string, args ...any) {
	d.Helper()
	_, err := d.pool.Exec(d.Context(), sql, args...)
	d.check(err)
}

// told is what has been told since the last time.
func (d *db) told() (topics []string) {
	d.Helper()
	d.exec(`SELECT pg_notify($1, 'the end')`, channel)
	for {
		n, err := d.heard.WaitForNotification(d.Context())
		d.check(err)
		if n.Payload == "the end" {
			return topics
		}
		topics = append(topics, n.Payload)
	}
}

func (d *db) facts() (n int) {
	d.Helper()
	d.check(d.pool.QueryRow(d.Context(), `SELECT count(*) FROM facts`).Scan(&n))
	return n
}

func (d *db) listen() *Changes {
	d.Helper()
	c, err := New(d.Context(), d.pool, slog.New(slog.DiscardHandler))
	d.check(err)
	d.Cleanup(c.Close)
	return c
}

func (d *db) tell(topics ...string) {
	d.Helper()
	d.check(BeginFunc(d.Context(), d.pool, func(tx *Tx) error {
		tx.Tell(topics...)
		return nil
	}))
}

func add(ctx context.Context, tx *Tx, n int, topic string) error {
	tx.Tell(topic)
	_, err := tx.Exec(ctx, `INSERT INTO facts VALUES ($1)`, n)
	return err
}

func TestATransactionTellsAfterItsCommit(t *testing.T) {
	d := open(t)
	var early []string
	d.trace = trace{"commit", func(*pgx.Conn) { d.trace.after = nil; early = d.told() }}
	d.check(BeginFunc(t.Context(), d.pool, func(tx *Tx) error {
		return errors.Join(add(t.Context(), tx, 1, "a"), add(t.Context(), tx, 2, "b"), add(t.Context(), tx, 3, "a"))
	}))
	if told := d.told(); early != nil || !slices.Equal(told, []string{"a", "b"}) || d.facts() != 3 {
		t.Errorf("told %q with the commit and %q after it; want each topic once, after it", early, told)
	}
	d.check(BeginFunc(t.Context(), d.pool, func(tx *Tx) error {
		_, err := tx.Exec(t.Context(), `INSERT INTO facts VALUES (4)`)
		return err
	}))
	if told := d.told(); told != nil {
		t.Errorf("told %q, want nothing of a transaction that notes nothing", told)
	}
}

func TestATransactionBeginsAsItIsAsked(t *testing.T) {
	d := open(t)
	var level string
	d.check(BeginTxFunc(t.Context(), d.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx *Tx) error {
		return tx.QueryRow(t.Context(), `SHOW transaction_isolation`).Scan(&level)
	}))
	if level != "repeatable read" {
		t.Errorf("the transaction is %s, want repeatable read", level)
	}
}

func TestATransactionThatIsNotCommittedTellsNothing(t *testing.T) {
	d := open(t)
	refused := errors.New("refused")
	if err := BeginFunc(t.Context(), d.pool, func(tx *Tx) error {
		return errors.Join(add(t.Context(), tx, 1, "a"), refused)
	}); !errors.Is(err, refused) {
		t.Errorf("a function that fails: %v", err)
	}
	if err := BeginFunc(t.Context(), d.pool, func(tx *Tx) error {
		return errors.Join(add(t.Context(), tx, 1, "a"), add(t.Context(), tx, 1, "a"))
	}); err == nil {
		t.Error("a commit that the database refuses succeeded")
	}
	ctx, cancel := context.WithCancel(t.Context())
	if err := BeginFunc(ctx, d.pool, func(tx *Tx) error {
		defer cancel()
		return add(ctx, tx, 1, "a")
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancel before the commit: %v", err)
	}
	if told := d.told(); told != nil || d.facts() != 0 {
		t.Errorf("told %q of %d facts, want nothing", told, d.facts())
	}
	if n := d.pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("%d connections are not back in the pool", n)
	}
}

func TestACancelAfterTheCommitDoesNotStopTheTelling(t *testing.T) {
	d := open(t)
	ctx, cancel := context.WithCancel(t.Context())
	d.trace = trace{"commit", func(*pgx.Conn) { cancel() }}
	d.check(BeginFunc(ctx, d.pool, func(tx *Tx) error { return add(ctx, tx, 1, "a") }))
	d.trace.after = nil
	if told := d.told(); ctx.Err() == nil || !slices.Equal(told, []string{"a"}) {
		t.Errorf("told %q, want a", told)
	}
}

func TestAConnectionThatBreaksAfterTheCommitLosesOnlyTheSignal(t *testing.T) {
	d := open(t)
	d.trace = trace{"commit", func(conn *pgx.Conn) { conn.Close(t.Context()) }}
	if err := BeginFunc(t.Context(), d.pool, func(tx *Tx) error { return add(t.Context(), tx, 1, "a") }); err != nil {
		t.Errorf("Commit = %v, although the transaction is committed", err)
	}
	d.trace.after = nil
	if told := d.told(); told != nil || d.facts() != 1 {
		t.Errorf("told %q of %d facts, want nothing of one", told, d.facts())
	}
}

func signalled(t *testing.T, w <-chan struct{}) {
	t.Helper()
	select {
	case <-w:
	case <-time.After(time.Minute):
		t.Fatal("no signal")
	}
}

func TestWatchersAreSignalledOfTheirTopics(t *testing.T) {
	d := open(t)
	c := d.listen()
	ctx, cancel := context.WithCancel(t.Context())
	a, too, b := c.Watch(ctx, "a"), c.Watch(ctx, "a"), c.Watch(ctx, "b")
	both, last := c.Watch(ctx, "a", "b"), c.Watch(ctx, "last")
	for range 10 {
		d.tell("a", "nobody's")
	}
	d.tell("last")
	signalled(t, last)
	if len(a) != 1 || len(too) != 1 || len(b) != 0 || len(both) != 1 {
		t.Errorf("signals %d, %d, %d and %d, want one for each that watches a", len(a), len(too), len(b), len(both))
	}
	<-both
	d.tell("b")
	signalled(t, both)
	signalled(t, b)
	cancel()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		left := len(c.watchers)
		c.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d topics are still watched after the end", left)
		}
	}
}

func TestALostConnectionSignalsEverybodyOnceItIsBack(t *testing.T) {
	d := open(t)
	u, err := url.Parse(d.url)
	d.check(err)
	name := strings.TrimPrefix(u.Path, "/")
	u.Path = "/postgres"
	admin, err := pgx.Connect(t.Context(), u.String())
	d.check(err)
	defer admin.Close(context.Background())
	allow := func(yes string) {
		t.Helper()
		_, err := admin.Exec(t.Context(), `ALTER DATABASE `+name+` ALLOW_CONNECTIONS `+yes)
		d.check(err)
	}
	c := d.listen()
	a, b := c.Watch(t.Context(), "a"), c.Watch(t.Context(), "b")
	d.tell("a", "b")
	signalled(t, a)
	signalled(t, b)

	allow("false")
	var gone bool
	d.check(admin.QueryRow(t.Context(), `SELECT pg_terminate_backend(pid, 20000) FROM pg_stat_activity
WHERE application_name = 'paddock-changes' AND datname = $1`, name).Scan(&gone))
	for deadline := time.Now().Add(time.Minute); c.Ping(t.Context()) == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the lost connection is not noticed")
		}
	}
	d.tell("a")
	if len(a)+len(b) != 0 {
		t.Error("a signal without a connection")
	}
	allow("true")
	signalled(t, a)
	signalled(t, b)
	d.check(c.Ping(t.Context()))
	d.tell("b")
	signalled(t, b)
}

func TestTheConnectionThatListensHasThePoolsLimits(t *testing.T) {
	d := open(t)
	conn, err := d.listen().listen(t.Context())
	d.check(err)
	defer conn.Close(t.Context())
	for name, want := range map[string]string{
		"tcp_keepalives_idle":     "10",
		"tcp_keepalives_interval": "5",
		"tcp_keepalives_count":    "3",
		"application_name":        "paddock-changes",
	} {
		var is string
		d.check(conn.QueryRow(t.Context(), `SELECT setting FROM pg_settings WHERE name = $1`, name).Scan(&is))
		if is != want {
			t.Errorf("%s is %s, want %s", name, is, want)
		}
	}
}
