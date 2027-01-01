// SPDX-License-Identifier: AGPL-3.0-only

package pgdb_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/platform/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// busyConn is a connection on a machine that has no time for the writer: the write returns only when the answer has been
// read, and the read after it has failed because the context ended.
type busyConn struct {
	net.Conn
	busy   *atomic.Bool
	reads  *atomic.Int32
	end    func()
	failed chan struct{}
}

func (c busyConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if c.busy.Load() {
		<-c.failed
	}
	return n, err
}

func (c busyConn) Read(p []byte) (int, error) {
	second := c.busy.Load() && c.reads.Add(1) == 2
	if second {
		c.end()
	}
	n, err := c.Conn.Read(p)
	if second {
		close(c.failed)
	}
	return n, err
}

func TestAQueryDoesNotGetTheTimeoutOfTheOneBeforeIt(t *testing.T) {
	ctx, end := context.WithCancel(t.Context())
	c := busyConn{busy: &atomic.Bool{}, reads: &atomic.Int32{}, end: end, failed: make(chan struct{})}
	cfg := pgtest.Pool(t).Config().ConnConfig
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		return busyConn{conn, c.busy, c.reads, c.end, c.failed}, err
	}
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	read := func(ctx context.Context, sql string) error {
		var n int
		return conn.QueryRow(ctx, sql).Scan(&n)
	}
	if err := read(t.Context(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	c.busy.Store(true)
	if err := read(ctx, "SELECT 1"); err != nil {
		t.Fatalf("a query whose answer was there before its context ended: %v", err)
	}
	c.busy.Store(false)
	if err := read(t.Context(), "SELECT 2"); err != nil {
		t.Errorf("the next query on the connection: %v", err)
	}
}
