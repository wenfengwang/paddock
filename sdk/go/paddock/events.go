// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Events reads the raw log of an agent, or of one of its sessions: page by
// page, and as a stream. A session's log is its events and the agent-level
// events appended after its creation. It takes a deployment credential.
type Events struct{ handle }

func newEvents(log handle) *Events { return &Events{log} }

// EventListOptions selects a page of a log.
type EventListOptions struct {
	// Types reads only these event types.
	Types []EventType
	// After reads forward: the events with a seq above it.
	After int64
	// Backward reads backward: the Limit events just below Before, or the
	// newest events when Before is zero.
	Backward bool
	Before   int64
	// Limit is the page size: 100 when zero, at most 1000.
	Limit int
	// Cursor is the previous page's NextCursor: it continues in that page's
	// direction, in place of After, Backward and Before.
	Cursor Cursor
}

func (o EventListOptions) query() url.Values {
	q := url.Values{}
	if len(o.Types) > 0 {
		q.Set("types", joinTypes(o.Types))
	}
	if o.Limit > 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	switch {
	case o.Cursor != "":
		q.Set("cursor", string(o.Cursor))
	case o.Backward && o.Before > 0:
		q.Set("before", strconv.FormatInt(o.Before, 10))
	case o.Backward:
		q.Set("before", "head")
	case o.After > 0:
		q.Set("after", strconv.FormatInt(o.After, 10))
	}
	return q
}

func joinTypes(ts []EventType) string {
	s := make([]string, len(ts))
	for i, t := range ts {
		s[i] = string(t)
	}
	return strings.Join(s, ",")
}

// ListPage returns one page of the log, in ascending seq order in both
// directions. Its NextCursor continues in the page's direction.
func (e *Events) ListPage(ctx context.Context, opts EventListOptions) (*EventPage, error) {
	return call[EventPage](ctx, e.t, request{method: http.MethodGet, path: e.at("events"), query: opts.query()}, nil)
}

// List iterates over the log's events page by page from opts on: forward
// until it reaches the head, or backward, newest page first and each page
// in ascending order, until it reaches the start.
func (e *Events) List(ctx context.Context, opts EventListOptions) iter.Seq2[Event, error] {
	return all(opts.Cursor, func(c Cursor) ([]Event, *Cursor, error) {
		opts.Cursor = c
		p, err := e.ListPage(ctx, opts)
		if err != nil {
			return nil, nil, err
		}
		return p.Data, p.NextCursor, nil
	})
}

// StreamOptions configures a stream of a log.
type StreamOptions struct {
	// Types follows only these event types, stored and live alike.
	Types []EventType
	// After is the seq of the last stored event the client applied: the
	// stream replays every stored event above it, then continues live.
	After int64
}

// StreamFrameKind is the kind of a frame of the stream.
type StreamFrameKind string

// The frames of the stream.
const (
	// StreamFrameEvent is a stored event, with its seq.
	StreamFrameEvent StreamFrameKind = "event"
	// StreamFrameLive is a live-only event, message.partial or
	// message.progress, with no id and no seq: a snapshot that replaces the
	// previous one of the same message, so a client that reads slowly may
	// miss some and lose nothing.
	StreamFrameLive StreamFrameKind = "live"
	// StreamFrameSynced says the replay reached the head, Seq; what follows
	// is live.
	StreamFrameSynced StreamFrameKind = "synced"
	// StreamFrameEnd ends the stream, with its Reason.
	StreamFrameEnd StreamFrameKind = "end"
)

// StreamFrame is one frame of the stream.
type StreamFrame struct {
	Kind StreamFrameKind
	// Event is the event of an event or a live frame.
	Event *Event
	// Seq is the head's seq on a synced frame.
	Seq int64
	// Reason is why an end frame ended the stream.
	Reason StreamEndReason
}

// Stream follows the log: the stored events above opts.After, then live.
// It reconnects as a session watch does, from the seq of the last stored
// event it yielded, so it misses and repeats no stored event. Each
// connection yields its own synced frame. It stops after the end frame of
// a deleted agent or session, on an error a reconnect cannot fix, on a
// malformed frame, and when ctx is cancelled or the loop breaks.
func (e *Events) Stream(ctx context.Context, opts StreamOptions) iter.Seq2[StreamFrame, error] {
	return func(yield func(StreamFrame, error) bool) {
		last := opts.After
		query := func() url.Values { return EventListOptions{Types: opts.Types, After: last}.query() }
		e.t.follow(ctx, e.at("stream"), query, nil, func(s signal) bool {
			switch {
			case s.err != nil:
				return yield(StreamFrame{}, s.err)
			case s.end == EndDeleted:
				return yield(StreamFrame{Kind: StreamFrameEnd, Reason: StreamEndReasonDeleted}, nil)
			case s.event == nil:
				return true
			}
			f := StreamFrame{Kind: StreamFrameKind(s.event.event)}
			var err error
			switch f.Kind {
			case StreamFrameEvent, StreamFrameLive:
				f.Event = new(Event)
				err = json.Unmarshal(s.event.data, f.Event)
			case StreamFrameSynced:
				var synced StreamSynced
				err = json.Unmarshal(s.event.data, &synced)
				f.Seq = synced.Seq
			default:
				return true
			}
			if err != nil {
				yield(StreamFrame{}, fmt.Errorf("paddock: stream of %s: decode %s frame: %w", e.text, f.Kind, err))
				return false
			}
			if f.Kind == StreamFrameEvent {
				if f.Event.Seq <= last {
					return true
				}
				last = f.Event.Seq
			}
			return yield(f, nil)
		})
	}
}
