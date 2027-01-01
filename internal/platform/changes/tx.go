// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Tx is a transaction that tells what it has changed once it is committed: a
// NOTIFY inside it would hold a lock of the whole database until the commit is
// on disk.
type Tx struct {
	pgx.Tx
	conn   *pgxpool.Conn
	topics []string
	then   []func()
}

func Begin(ctx context.Context, pool *pgxpool.Pool, opts pgx.TxOptions) (*Tx, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		conn.Release()
		return nil, err
	}
	return &Tx{Tx: tx, conn: conn}, nil
}

// BeginFunc commits what do has done, unless it returns an error.
func BeginFunc(ctx context.Context, pool *pgxpool.Pool, do func(tx *Tx) error) error {
	return BeginTxFunc(ctx, pool, pgx.TxOptions{}, do)
}

func BeginTxFunc(ctx context.Context, pool *pgxpool.Pool, opts pgx.TxOptions, do func(tx *Tx) error) error {
	tx, err := Begin(ctx, pool, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Tell notes that topics have changed. A rollback to a savepoint does not take
// the note back: a signal too many does no harm.
func (t *Tx) Tell(topics ...string) { t.topics = append(t.topics, topics...) }

// Then has do run once the transaction is committed.
func (t *Tx) Then(do func()) { t.then = append(t.then, do) }

// Commit is done when the transaction is committed, even if the topics could not be told.
func (t *Tx) Commit(ctx context.Context) error {
	defer t.conn.Release()
	if err := t.Tx.Commit(ctx); err != nil {
		return err
	}
	if len(t.topics) > 0 {
		_, _ = t.conn.Exec(context.WithoutCancel(ctx),
			`SELECT pg_notify($1, topic) FROM unnest($2::text[]) AS topic`, channel, t.topics)
	}
	for _, do := range t.then {
		do()
	}
	return nil
}

func (t *Tx) Rollback(ctx context.Context) error {
	defer t.conn.Release()
	return t.Tx.Rollback(ctx)
}
