// SPDX-License-Identifier: AGPL-3.0-only

package storetest

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Cut is where a process that uses a pool dies: before one of its statements, of which none is sent any more.
type Cut struct{ left atomic.Int64 }

// CutPool opens a pool of its own for what is to be cut.
func (d *DB) CutPool(t testing.TB) (*pgxpool.Pool, *Cut) {
	t.Helper()
	c := &Cut{}
	c.Off()
	cfg := d.Pool.Config()
	cfg.ConnConfig.Tracer = c
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, c
}

// After lets n more statements through.
func (c *Cut) After(n int) { c.left.Store(int64(n)) }

// Off lets every statement through, and says whether one was cut.
func (c *Cut) Off() bool { return c.left.Swap(1<<62) < 0 }

func (c *Cut) next(ctx context.Context) context.Context {
	if c.left.Add(-1) < 0 {
		cut, cancel := context.WithCancel(ctx)
		cancel()
		return cut
	}
	return ctx
}

// TraceQueryStart lets a rollback through, which the server makes by itself once whoever began the transaction is gone.
func (c *Cut) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if q.SQL == "rollback" {
		return ctx
	}
	return c.next(ctx)
}

func (c *Cut) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return c.next(ctx)
}

func (c *Cut) TraceCopyFromStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceCopyFromStartData) context.Context {
	return c.next(ctx)
}

func (*Cut) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData)       {}
func (*Cut) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData)   {}
func (*Cut) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)       {}
func (*Cut) TraceCopyFromEnd(context.Context, *pgx.Conn, pgx.TraceCopyFromEndData) {}
