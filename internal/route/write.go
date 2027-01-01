// SPDX-License-Identifier: AGPL-3.0-only

package route

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

const (
	longest   = 10 * time.Minute
	lease     = time.Minute
	retention = 24 * time.Hour
)

var validKey = regexp.MustCompile(`^[ -~]{1,255}$`)

// receipt is the row that a write leaves under its Idempotency-Key. Without a key there is none, and only the
// seed counts.
type receipt struct {
	scope, key, fingerprint, seed string
	until                         *time.Time // while the write is Outside, it has the key until then
}

func newSeed() string { return strings.TrimPrefix(ids.New("seed"), "seed_") }

// NewID is the id of what the call creates: a retry of the call gets the same.
func (c *Call) NewID(prefix string) string { return prefix + "_" + c.receipt.seed }

// Creates tells the one route whose path names nothing that it acts on: the plugin is asked for the id that
// the new project gets.
func (c *Call) Creates() bool {
	return c.method.options.GetAction() != "" && !strings.Contains(c.method.path, "{")
}

// write runs a write in a transaction, which goes on when the caller goes away. The answer is kept in it
// under the request's Idempotency-Key: what a write did and that it was done are one fact, and a retry gets
// the first answer, a refusal too.
func (s *Server) write(ctx context.Context, c *Call, in proto.Message, run grpc.UnaryHandler) (reply, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), longest)
	defer cancel()
	if err := c.identify(in); err != nil {
		return reply{}, err
	}
	if err := c.begin(ctx); err != nil {
		return reply{}, err
	}
	defer func() { _ = c.Tx.Rollback(ctx) }()
	kept, err := c.find(ctx)
	if err != nil {
		return reply{}, err
	}
	if c.Creates() {
		c.Project = c.NewID("prj")
		if err := s.Access.Authorize(ctx, c); err != nil {
			return reply{}, err
		}
	}
	if kept != nil {
		return *kept, nil
	}
	var out reply
	msg, err := run(ctx, in)
	if err == nil {
		out, err = c.reply(msg)
	}
	if err != nil {
		e := AsError(err)
		if c.receipt.key == "" || !final(e) {
			return reply{}, errors.Join(err, c.Tx.Rollback(ctx), c.hold(ctx, s.DB, nil))
		}
		if _, rerr := c.Tx.Exec(ctx, `ROLLBACK TO SAVEPOINT work`); rerr != nil {
			return reply{}, errors.Join(err, rerr)
		}
		out = reply{status: e.Status, body: e.Body()}
	}
	if err := c.keep(ctx, &out); err != nil {
		return reply{}, err
	}
	if err := c.Tx.Commit(ctx); err != nil {
		return reply{}, err
	}
	s.Log.InfoContext(ctx, "written", "request_id", c.RequestID, "method", c.method.desc.Name(), "path", c.r.URL.Path,
		"status", out.status, "by", c.Actor.GetId())
	return out, nil
}

// final tells a refusal that a retry gets again from one that may pass.
func final(e *apierror.Error) bool {
	passing := []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests}
	return e.Status < http.StatusInternalServerError && !slices.Contains(passing, e.Status) && !e.Transient &&
		e.RetryAfter() == 0
}

// Outside commits what the write has done so far and runs fn with no transaction open: whatever asks another
// service or a vendor goes there. Meanwhile the key is taken. A retry of a request that was cut there runs
// the method again, with the same ids.
func (c *Call) Outside(ctx context.Context, fn func() error) error {
	if err := c.keep(ctx, nil); err != nil {
		return err
	}
	if err := c.Tx.Commit(ctx); err != nil {
		return err
	}
	done := make(chan struct{})
	var holding sync.WaitGroup
	holding.Go(func() {
		for tick := time.Tick(lease / 3); ; {
			select {
			case <-done:
				return
			case <-tick:
				if err := c.hold(ctx, c.server.DB, new(c.server.Now().Add(lease))); err != nil {
					c.server.Log.WarnContext(ctx, "hold the idempotency key", "request_id", c.RequestID, "error", err)
				}
			}
		}
	})
	err := fn()
	close(done)
	holding.Wait()
	return errors.Join(c.begin(ctx), c.hold(ctx, c.Tx, c.receipt.until), err)
}

func (c *Call) begin(ctx context.Context) error {
	tx, err := changes.Begin(ctx, c.server.DB, pgx.TxOptions{})
	if err != nil {
		return err
	}
	c.Tx = tx
	_, err = tx.Exec(ctx, `SAVEPOINT work`)
	return err
}

func (c *Call) identify(in proto.Message) error {
	key := c.r.Header.Get("Idempotency-Key")
	if key == "" {
		return nil
	}
	sum := sha256.New()
	for _, m := range []proto.Message{in, c.Actor} {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		if err != nil {
			return err
		}
		fmt.Fprintf(sum, "%d\n%s", len(b), b)
	}
	fmt.Fprintf(sum, "%s\n%v", c.method.desc.FullName(), c.refused)
	c.receipt.key, c.receipt.fingerprint = key, hex.EncodeToString(sum.Sum(nil))
	c.receipt.scope = "projects"
	if c.Project != "" {
		c.receipt.scope = c.Project
	}
	if c.Agent != "" {
		c.receipt.scope += "/" + c.Agent
	}
	return nil
}

// find returns the kept answer of the key, and holds the key until the transaction ends.
func (c *Call) find(ctx context.Context) (*reply, error) {
	r, now := &c.receipt, c.server.Now()
	if r.key == "" {
		return nil, nil
	}
	if _, err := c.Tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, r.scope+" "+r.key); err != nil {
		return nil, fmt.Errorf("lock the idempotency key: %w", err)
	}
	var fingerprint, seed string
	var status *int
	kept := &reply{replayed: true}
	taken := false
	err := c.Tx.QueryRow(ctx, `SELECT fingerprint, seed, status, body, coalesce(held_until > $3, false)
FROM `+c.server.Receipts+` WHERE scope = $1 AND idem_key = $2 AND created_at > $4 FOR UPDATE`,
		r.scope, r.key, now, now.Add(-retention)).Scan(&fingerprint, &seed, &status, &kept.body, &taken)
	switch {
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("read the receipt: %w", err)
	case err == nil && fingerprint != r.fingerprint:
		return nil, apierror.KeyReused()
	case taken:
		return nil, apierror.InProgress("the key's first request has not finished")
	case err != nil:
		return nil, nil
	}
	r.seed = seed
	if status == nil {
		c.Resumed = true
		return nil, nil
	}
	kept.status = *status
	return kept, nil
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// keep stores the answer, or without one that the write is on its way.
func (c *Call) keep(ctx context.Context, out *reply) error {
	r, now := &c.receipt, c.server.Now()
	if r.key == "" {
		return nil
	}
	var status, body any
	if r.until = new(now.Add(lease)); out != nil {
		status, body, r.until = out.status, out.body, nil
	}
	if _, err := c.Tx.Exec(ctx, `INSERT INTO `+c.server.Receipts+`
  (scope, idem_key, fingerprint, seed, status, body, held_until, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (scope, idem_key) DO UPDATE SET fingerprint = excluded.fingerprint, seed = excluded.seed,
  status = excluded.status, body = excluded.body, held_until = excluded.held_until, created_at = excluded.created_at`,
		r.scope, r.key, r.fingerprint, r.seed, status, body, r.until, now); err != nil {
		return fmt.Errorf("keep the receipt: %w", err)
	}
	return nil
}

// hold changes until when the write has the key, unless its time was over and another request has taken the key.
func (c *Call) hold(ctx context.Context, db execer, until *time.Time) error {
	r := &c.receipt
	if r.until == nil {
		return nil
	}
	tag, err := db.Exec(ctx, `UPDATE `+c.server.Receipts+` SET held_until = $4
WHERE scope = $1 AND idem_key = $2 AND held_until = $3`, r.scope, r.key, r.until, until)
	if err != nil {
		return fmt.Errorf("hold the idempotency key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return apierror.Unavailable("disconnected", "another request with the same Idempotency-Key has taken over")
	}
	r.until = until
	return nil
}

// Sweep deletes the receipts whose time is over.
func (s *Server) Sweep(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM `+s.Receipts+` WHERE created_at <= $1`, s.Now().Add(-retention))
	return err
}
