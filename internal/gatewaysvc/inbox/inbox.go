// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/changes"
)

type Lifecycle interface {
	Wake(ctx context.Context, agentID, trigger, cause string)
	EventWaits(ctx context.Context, agentID string)
}

type Options struct {
	Store     *eventstore.Store
	Pool      *pgxpool.Pool
	Lifecycle Lifecycle
	PublicURL string
	// Poll is how often a link looks for events whose signal was lost. Zero is 30 s.
	Poll time.Duration
	Now  func() time.Time
	Log  *slog.Logger
}

type Service struct {
	opts Options
	log  *slog.Logger
	// small and large are the places of the requests that are being stored, by the size of their bodies.
	small, large chan struct{}
}

func New(opts Options) *Service {
	if opts.Poll == 0 {
		opts.Poll = eventstore.DefaultPoll
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{opts: opts, log: opts.Log, small: make(chan struct{}, smallBodies), large: make(chan struct{}, largeBodies)}
}

// In is the service in a transaction of the caller's.
func (s *Service) In(tx *changes.Tx) *Service {
	in := *s
	in.opts.Store = s.opts.Store.In(tx)
	return &in
}

func (s *Service) now() time.Time { return s.opts.Now().UTC().Truncate(time.Millisecond) }
