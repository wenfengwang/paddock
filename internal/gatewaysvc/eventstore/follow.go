// SPDX-License-Identifier: AGPL-3.0-only

package eventstore

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

// Item is an event or a live frame.
type Item struct {
	Event *corev1.Event
	Live  *LiveFrame
}

// Follower reads what is new in a log each time that it looks. Whoever has one takes the log's Signal before
// the first look, because nobody tells later of what came in between, and looks every DefaultPoll without a
// signal too: one can be lost, and live frames are kept for a while only.
type Follower struct {
	l      Log
	filter Filter
	// At is the offset up to which it has read, and Epoch the log's when it read last.
	At    int64
	Epoch int64
	shown map[string]shown
}

type shown struct {
	pos         int64
	publishedAt time.Time
}

func (l Log) Follow(after int64, filter Filter) *Follower {
	return &Follower{l: l, filter: filter, At: after, shown: map[string]shown{}}
}

// Look returns a page of the next events and, once there are no more, the live frames: each comes after every
// event that was appended before it was published. more says to look again at once.
func (f *Follower) Look(ctx context.Context) (items []Item, more bool, err error) {
	s, ttl := f.l.s, f.l.s.opts.LiveTTL
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, false, fmt.Errorf("eventstore: begin a look: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	p, err := f.l.read(ctx, tx, ReadOptions{After: f.At, Limit: s.opts.PageSize, Filter: f.filter})
	if err != nil {
		return nil, false, err
	}
	f.Epoch = p.epoch
	for _, e := range p.events {
		items = append(items, Item{Event: e})
	}
	if p.more {
		f.At = p.events[len(p.events)-1].Seq
		return items, true, nil
	}
	frames, now, err := f.live(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	f.At = max(f.At, p.head)
	maps.Copy(f.shown, now)
	maps.DeleteFunc(f.shown, func(_ string, s shown) bool { return p.now.Sub(s.publishedAt) > ttl })
	for i := range frames {
		items = append(items, Item{Live: &frames[i]})
	}
	return items, false, nil
}

// live reads the frames that were not shown yet.
func (f *Follower) live(ctx context.Context, tx pgx.Tx) ([]LiveFrame, map[string]shown, error) {
	keys, positions, now := []string{}, []int64{}, map[string]shown{}
	for key, s := range f.shown {
		keys, positions = append(keys, key), append(positions, s.pos)
	}
	args := []any{f.l.agentID, f.l.s.opts.LiveTTL, keys, positions}
	filter := where(f.filter, &args, "9223372036854775807::bigint")
	rows, err := tx.Query(ctx, `SELECT `+liveColumns+`, pos, published_at FROM gw_live
WHERE agent_id = $1 AND published_at > now() - $2::interval`+filter+`
  AND NOT EXISTS (SELECT 1 FROM unnest($3::text[], $4::bigint[]) AS sent(key, pos) WHERE sent.key = gw_live.key AND sent.pos >= gw_live.pos)
ORDER BY pos`, args...)
	if err == nil {
		var frames []LiveFrame
		if frames, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (LiveFrame, error) {
			var s shown
			fr, err := scanLive(r, &s.pos, &s.publishedAt)
			now[fr.Key] = s
			return fr, err
		}); err == nil {
			return frames, now, nil
		}
	}
	return nil, nil, fmt.Errorf("eventstore: read live frames: %w", err)
}
