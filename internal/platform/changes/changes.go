// SPDX-License-Identifier: AGPL-3.0-only

// Package changes tells every copy of a service that there is something new to
// read in the database. A signal says no more than that, and it can get lost:
// whoever watches also looks by itself from time to time.
package changes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const channel = "paddock_changes"

type Changes struct {
	config *pgx.ConnConfig
	log    *slog.Logger
	up     atomic.Bool
	stop   context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	watchers map[string]map[chan struct{}]bool
}

// New listens until Close, on a connection of its own that is made like those of the pool.
func New(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) (*Changes, error) {
	c := &Changes{
		config:   pool.Config().ConnConfig,
		log:      log,
		done:     make(chan struct{}),
		watchers: map[string]map[chan struct{}]bool{},
	}
	c.config.RuntimeParams["application_name"] = "paddock-changes"
	conn, err := c.listen(ctx)
	if err != nil {
		return nil, err
	}
	ctx, c.stop = context.WithCancel(context.WithoutCancel(ctx))
	go c.run(ctx, conn)
	return c, nil
}

func (c *Changes) Close() {
	c.stop()
	<-c.done
}

func (c *Changes) Ping(context.Context) error {
	if !c.up.Load() {
		return errors.New("the connection that listens for changes is down")
	}
	return nil
}

// Watch signals each change of the topics until ctx ends, and also when one may
// have been missed. Several changes may be one signal. Whoever watches first
// and then reads misses nothing.
func (c *Changes) Watch(ctx context.Context, topics ...string) <-chan struct{} {
	w := make(chan struct{}, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, topic := range topics {
		if c.watchers[topic] == nil {
			c.watchers[topic] = map[chan struct{}]bool{}
		}
		c.watchers[topic][w] = true
	}
	context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, topic := range topics {
			if delete(c.watchers[topic], w); len(c.watchers[topic]) == 0 {
				delete(c.watchers, topic)
			}
		}
	})
	return w
}

// listen connects, and signals everybody: what was told before may have been missed.
func (c *Changes) listen(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, c.config)
	if err != nil {
		return nil, fmt.Errorf("listen for changes: %w", err)
	}
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		conn.Close(ctx)
		return nil, fmt.Errorf("listen for changes: %w", err)
	}
	c.up.Store(true)
	c.mu.Lock()
	defer c.mu.Unlock()
	for topic := range c.watchers {
		c.signal(topic)
	}
	return conn, nil
}

func (c *Changes) signal(topic string) {
	for w := range c.watchers[topic] {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

func (c *Changes) run(ctx context.Context, conn *pgx.Conn) {
	defer close(c.done)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err == nil {
			c.mu.Lock()
			c.signal(n.Payload)
			c.mu.Unlock()
			continue
		}
		c.up.Store(false)
		conn.Close(context.WithoutCancel(ctx))
		for wait := 100 * time.Millisecond; err != nil; wait = min(2*wait, 5*time.Second) {
			if ctx.Err() != nil {
				return
			}
			c.log.Warn("the connection that listens for changes is down", "error", err.Error())
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
			conn, err = c.listen(ctx)
		}
	}
}
