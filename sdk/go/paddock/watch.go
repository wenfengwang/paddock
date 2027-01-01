// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/url"
	"strconv"
	"time"
)

// ConnectionState is the state of a watch's connection.
type ConnectionState string

// The states of a watch's connection.
const (
	ConnectionConnecting   ConnectionState = "connecting"
	ConnectionOpen         ConnectionState = "open"
	ConnectionReconnecting ConnectionState = "reconnecting"
)

// Connection is a change of a watch's connection.
type Connection struct {
	State ConnectionState
	// RetryIn is the wait before the next attempt while reconnecting.
	RetryIn time.Duration
	// Err is why the last attempt to connect failed, until a connection
	// opens again; nil when none has failed. A connection that ends after it
	// brought something is not a failed attempt.
	Err error
}

// EndReason is why a watch ended.
type EndReason string

// The reasons a watch ends.
const (
	// EndDeleted: the session or the agent was deleted.
	EndDeleted EndReason = "deleted"
	// EndClosed: the caller's context ended the watch.
	EndClosed EndReason = "closed"
)

// WatchOptions configures a session watch.
type WatchOptions struct {
	// Since continues after this cursor, the last one the client stored:
	// each thread, turn, item, task, marker and session changed after it,
	// once in its current state, then synced, then live. Empty starts with
	// a snapshot.
	Since Cursor
	// Turns is how many of the main thread's latest turns the snapshot
	// holds when Since is empty: 1 to 50, 20 when zero.
	Turns int
	// Reconnect, when set, drops the watch's connection at once on each
	// value received and resumes from the latest cursor without the backoff
	// wait; a value received during a backoff wait ends the wait. Closing it
	// stops the watch from listening to it and triggers no reconnect. For an
	// app that knows its network changed or that came back to the foreground.
	Reconnect <-chan struct{}
}

// UpdateKind names a watch update: a frame of the view or of the agent,
// connection, or end. A kind this version does not know is kept as the
// server sent it.
type UpdateKind string

// The kinds of watch updates.
const (
	UpdateSnapshot   UpdateKind = "snapshot"
	UpdateThread     UpdateKind = "thread"
	UpdateTurn       UpdateKind = "turn"
	UpdateItem       UpdateKind = "item"
	UpdateTask       UpdateKind = "task"
	UpdateMarker     UpdateKind = "marker"
	UpdateSession    UpdateKind = "session"
	UpdateLive       UpdateKind = "live"
	UpdateAgent      UpdateKind = "agent"
	UpdateSynced     UpdateKind = "synced"
	UpdateConnection UpdateKind = "connection"
	UpdateEnd        UpdateKind = "end"
)

// ViewUpdate is one update of a session watch. Kind names it; on a frame
// of the view exactly one of the frame fields is set, or Unknown for a
// kind this version does not know.
type ViewUpdate struct {
	Kind     UpdateKind
	Snapshot *SessionWatchFrameSnapshot
	Thread   *SessionWatchFrameThread
	Turn     *SessionWatchFrameTurn
	Item     *SessionWatchFrameItem
	Task     *SessionWatchFrameTask
	Marker   *SessionWatchFrameMarker
	Synced   *SessionWatchFrameSynced
	Session  *SessionWatchFrameSession
	Live     *SessionWatchFrameLive
	Unknown  json.RawMessage
	// Connection is set on a connection update.
	Connection *Connection
	// EndReason is set on an end update, the last one.
	EndReason EndReason
	cursor    Cursor
}

// Cursor is the point to continue from after this update, as sub.cursor is
// in JS: the last non-null frame cursor among the updates yielded up to
// this one, or WatchOptions.Since before any. A streaming item the watch
// yields whole carries the cursor of the update before it. Store it and
// pass it back as WatchOptions.Since to continue where this update left off.
func (u ViewUpdate) Cursor() Cursor { return u.cursor }

// MarshalJSON writes the update as the JS SDK's ViewUpdate: a frame as the
// wire sends it, {kind: "connection", state, retryInMs, error}, the error
// as its message, or {kind: "end", reason}.
func (u ViewUpdate) MarshalJSON() ([]byte, error) {
	if v, ok := controlJSON(u.Kind, u.Connection, u.EndReason); ok {
		return json.Marshal(v)
	}
	return json.Marshal(SessionWatchFrame{Snapshot: u.Snapshot, Thread: u.Thread, Turn: u.Turn, Item: u.Item,
		Task: u.Task, Marker: u.Marker, Synced: u.Synced,
		Session: u.Session, Live: u.Live, Unknown: u.Unknown})
}

func controlJSON(kind UpdateKind, c *Connection, end EndReason) (any, bool) {
	switch kind {
	case UpdateConnection:
		var why *string
		if c.Err != nil {
			why = Ptr(c.Err.Error())
		}
		return map[string]any{"kind": kind, "state": c.State, "retryInMs": c.RetryIn.Milliseconds(), "error": why}, true
	case UpdateEnd:
		return map[string]any{"kind": kind, "reason": end}, true
	}
	return nil, false
}

// Watch follows the session's view: its current state, then each change.
// It reconnects after a disconnect on its own, with backoff, from the last
// cursor it received, and with a fresh credential after a 401; each
// connection ends its catch-up with a synced update. It yields a streaming
// item whole each time the item grows. It ends with an end update when the
// session or its agent is deleted, or when ctx is cancelled, and yields an
// error a reconnect cannot fix, such as a 403 or a 404.
func (s *SessionHandle) Watch(ctx context.Context, opts WatchOptions) iter.Seq2[ViewUpdate, error] {
	return func(yield func(ViewUpdate, error) bool) {
		q := url.Values{}
		if opts.Turns > 0 {
			q.Set("turns", strconv.Itoa(opts.Turns))
		}
		streaming := map[string]Item{}
		hold := func(it Item) {
			if it.State == ItemStateStreaming && it.Message != nil {
				streaming[it.ID] = it
			} else {
				delete(streaming, it.ID)
			}
		}
		watch(ctx, s.handle, q, opts.Since, opts.Reconnect, yield, func(u update, w SessionWatchFrame) (ViewUpdate, bool) {
			switch {
			case u.connection != nil:
				clear(streaming)
			case w.Snapshot != nil:
				clear(streaming)
				for _, turn := range w.Snapshot.Session.Turns {
					for _, it := range turn.Items {
						hold(it)
					}
				}
			case w.Delta != nil:
				it, ok := streaming[w.Delta.ItemID]
				if !ok {
					return ViewUpdate{}, false
				}
				grown := *it.Message
				grown.Text += w.Delta.Append
				it.Message = &grown
				u.kind, w.Item = UpdateItem, &SessionWatchFrameItem{Kind: "item", Item: it}
			}
			if w.Item != nil {
				hold(w.Item.Item)
			}
			return ViewUpdate{Kind: u.kind, Snapshot: w.Snapshot, Thread: w.Thread, Turn: w.Turn, Item: w.Item, Task: w.Task, Marker: w.Marker,
				Synced: w.Synced, Session: w.Session, Live: w.Live, Unknown: w.Unknown,
				Connection: u.connection, EndReason: u.end, cursor: u.cursor}, true
		})
	}
}

// AgentWatchOptions configures an agent watch.
type AgentWatchOptions struct {
	// Since continues after this cursor, the last one the client stored:
	// the agent once if it changed after it, each agent-level marker after
	// it, then synced, then live. Empty starts with a snapshot of the agent.
	Since Cursor
	// Reconnect, when set, drops the watch's connection at once on each
	// value received and resumes from the latest cursor without the backoff
	// wait; a value received during a backoff wait ends the wait. Closing it
	// stops the watch from listening to it and triggers no reconnect. For an
	// app that knows its network changed or that came back to the foreground.
	Reconnect <-chan struct{}
}

// AgentUpdate is one update of an agent watch. Kind names it; on a frame
// exactly one of the frame fields is set, or Unknown for a kind this
// version does not know.
type AgentUpdate struct {
	Kind     UpdateKind
	Snapshot *AgentWatchFrameSnapshot
	Agent    *AgentWatchFrameAgent
	Marker   *AgentWatchFrameMarker
	Synced   *AgentWatchFrameSynced
	Unknown  json.RawMessage
	// Connection is set on a connection update.
	Connection *Connection
	// EndReason is set on an end update, the last one.
	EndReason EndReason
	cursor    Cursor
}

// Cursor is the point to continue from after this update, as sub.cursor is
// in JS: the last non-null frame cursor the watch received, or
// AgentWatchOptions.Since before any. Store it and pass it back as
// AgentWatchOptions.Since to continue where this update left off.
func (u AgentUpdate) Cursor() Cursor { return u.cursor }

// MarshalJSON writes the update as the JS SDK's AgentUpdate: a frame as
// the wire sends it, {kind: "connection", state, retryInMs, error}, the
// error as its message, or {kind: "end", reason}.
func (u AgentUpdate) MarshalJSON() ([]byte, error) {
	if v, ok := controlJSON(u.Kind, u.Connection, u.EndReason); ok {
		return json.Marshal(v)
	}
	return json.Marshal(AgentWatchFrame{Snapshot: u.Snapshot, Agent: u.Agent, Marker: u.Marker, Synced: u.Synced, Unknown: u.Unknown})
}

// Watch follows the agent's own state: the agent with its sandbox's state,
// then each change of it and each agent-level marker. Its sessions are
// followed by Sessions.Watch. It reconnects as a session watch
// does, and ends with an end update when the agent is deleted or ctx is
// cancelled.
func (a *AgentHandle) Watch(ctx context.Context, opts AgentWatchOptions) iter.Seq2[AgentUpdate, error] {
	return func(yield func(AgentUpdate, error) bool) {
		watch(ctx, a.handle, url.Values{}, opts.Since, opts.Reconnect, yield, func(u update, w AgentWatchFrame) (AgentUpdate, bool) {
			return AgentUpdate{Kind: u.kind, Snapshot: w.Snapshot, Agent: w.Agent, Marker: w.Marker, Synced: w.Synced, Unknown: w.Unknown,
				Connection: u.connection, EndReason: u.end, cursor: u.cursor}, true
		})
	}
}

type update struct {
	kind       UpdateKind
	connection *Connection
	end        EndReason
	cursor     Cursor
}

func watch[F, U any](ctx context.Context, h handle, q url.Values, since Cursor, kick <-chan struct{}, yield func(U, error) bool, from func(update, F) (U, bool)) {
	query := func() url.Values {
		if since != "" {
			q.Set("since", string(since))
		}
		return q
	}
	var told ConnectionState
	h.t.follow(ctx, h.at("watch"), query, kick, func(s signal) bool {
		u := update{kind: UpdateConnection, connection: s.connection, end: s.end}
		var frame F
		switch {
		case s.err != nil:
			return yield(*new(U), s.err)
		case s.end != "":
			u.kind = UpdateEnd
		case s.event != nil:
			u.kind = UpdateKind(s.event.event)
			if s.event.id != nil {
				since = Cursor(*s.event.id)
			}
			if json.Unmarshal(withKind(s.event.event, s.event.data), &frame) != nil {
				return true
			}
		}
		u.cursor = since
		out, ok := from(u, frame)
		if s.connection != nil {
			ok, told = s.connection.State != told || told == ConnectionReconnecting, s.connection.State
		}
		return !ok || yield(out, nil)
	})
}

func withKind(kind string, data []byte) []byte {
	rest := bytes.TrimPrefix(data, []byte("{"))
	if len(rest) > 1 {
		rest = append([]byte(","), rest...)
	}
	return fmt.Appendf(nil, `{"kind":%q%s`, kind, rest)
}
