// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Create creates a session of the agent, with its first message when req
// has one. An ExternalID a live session of the agent has returns that
// session with Created false, its message still sent once by its id, and
// the other fields ignored. A session of a bare agent names its harness. A
// message without a MessageID gets one, which its retries carry. The
// message's attachments are written before the session is recorded, and the
// create fails whole when they cannot be.
//
// A create with a message is a message write: retried from another
// process with the same MessageID it is one session and one message, and
// WithIdempotencyKey is refused. A create without a message takes
// WithIdempotencyKey: retried from another process with the same key, or
// the same ExternalID, it is one session.
func (h *AgentSessions) Create(ctx context.Context, req CreateSessionRequest, opts ...WriteOption) (*CreateSessionResult, error) {
	r := request{method: http.MethodPost, path: h.route, write: collectWrite(opts)}
	if req.Message != nil {
		if r.write.key != "" {
			return nil, errors.New("paddock: a session's create with a message is retried by its MessageID and takes no idempotency key")
		}
		agent := handle{h.t, route{strings.TrimSuffix(h.text, "/sessions"), h.err}}
		msg, err := writeAttachments(ctx, agent, *req.Message, r.write)
		if err != nil {
			return nil, err
		}
		req.Message, r.retry = &msg, retryMessage
	}
	return call[CreateSessionResult](ctx, h.t, r, req)
}

// Send sends a user message to the session, the one way to send; it never
// creates a session, and a message to a running turn steers it. A message
// without a MessageID gets one, so the send and its retries are one
// message; a retry from another process passes the same MessageID. With
// attachments the send wakes a sleeping sandbox and writes them to the
// message's own directory before the message is recorded, so the receipt
// means they are in the workspace. The receipt only confirms that the
// message was taken; Watch shows where it went.
func (h *SessionHandle) Send(ctx context.Context, msg SessionMessage, opts ...MessageOption) (*SendReceipt, error) {
	r := request{method: http.MethodPost, path: h.at("messages"), retry: retryMessage, write: collectMessage(opts)}
	msg, err := writeAttachments(ctx, h.handle, msg, r.write)
	if err != nil {
		return nil, err
	}
	return call[SendReceipt](ctx, h.t, r, SendRequest{Message: msg})
}

// AgentSessionWatchOptions configures a watch of an agent's sessions.
type AgentSessionWatchOptions struct {
	// Since continues after this cursor of an earlier watch of the agent's
	// sessions. Empty begins with the sessions that the agent has, newest
	// first.
	Since Cursor
	// Limit is how many sessions a watch without Since begins with: all of
	// them when nil, none with 0.
	Limit *int
	// Order is the fact that says which sessions are the newest.
	Order SessionOrder
	// Reconnect, when set, drops the watch's connection at once on each
	// value received and resumes from the latest cursor without the backoff
	// wait; closing it stops the watch from listening to it.
	Reconnect <-chan struct{}
}

// Watch gives the sessions that the agent has, each as a session update, then
// a synced update; then each session created or changed, whole, and each
// session deleted. With Since it begins with what changed after it. It
// reconnects as a session watch does, from its latest cursor, and ends with
// an end update when the agent is deleted or ctx is cancelled. A watch cut
// before its first synced update begins again: a reader that collects the
// sessions drops what it had on a connection update.
func (s *AgentSessions) Watch(ctx context.Context, opts AgentSessionWatchOptions) iter.Seq2[SessionsUpdate, error] {
	return func(yield func(SessionsUpdate, error) bool) {
		q := url.Values{}
		if opts.Limit != nil {
			q.Set("limit", strconv.Itoa(*opts.Limit))
		}
		if opts.Order != "" {
			q.Set("order", string(opts.Order))
		}
		watch(ctx, s.handle, q, opts.Since, opts.Reconnect, yield, func(u update, w SessionsWatchFrame) (SessionsUpdate, bool) {
			return SessionsUpdate{Kind: u.kind, Session: w.Session, SessionDeleted: w.SessionDeleted, Synced: w.Synced, Unknown: w.Unknown,
				Connection: u.connection, EndReason: u.end, cursor: u.cursor}, true
		})
	}
}

// AgentSessionFollowOptions says which of an agent's sessions a follow keeps.
type AgentSessionFollowOptions struct {
	// Limit is how many sessions the list begins with: 50 when nil.
	Limit *int
	// Order is the fact that says which sessions are the newest.
	Order SessionOrder
}

// SessionList is the newest sessions of an agent, in the list's order.
type SessionList struct {
	Sessions []Session
	// HasMore says whether the agent has older sessions than these.
	HasMore bool
}

// Follow gives the agent's newest sessions as one list, and the whole list
// again after each change: a session that changed is in it once, as it is
// now, and a new one joins it. For older sessions than these, follow again
// with a larger Limit. It reconnects as Watch does, but only Watch tells of
// it, and why an attempt failed. It ends when the agent is deleted or ctx is
// cancelled.
func (s *AgentSessions) Follow(ctx context.Context, opts AgentSessionFollowOptions) iter.Seq2[SessionList, error] {
	return func(yield func(SessionList, error) bool) {
		var list SessionList
		newest, synced := newestFirst(opts.Order), false
		for u, err := range s.Watch(ctx, AgentSessionWatchOptions{Limit: cmp.Or(opts.Limit, Ptr(50)), Order: opts.Order}) {
			known := len(list.Sessions)
			switch {
			case err != nil:
				yield(SessionList{}, err)
				return
			case u.Session != nil && !synced:
				list.Sessions = append(list.Sessions, u.Session.Session)
				continue
			case u.Session != nil:
				changed := u.Session.Session
				list.Sessions = without(list.Sessions, changed.ID)
				if len(list.Sessions) == known && known > 0 && list.HasMore && newest(changed, list.Sessions[known-1]) > 0 {
					continue
				}
				list.Sessions = append(list.Sessions, changed)
				slices.SortFunc(list.Sessions, newest)
			case u.SessionDeleted != nil:
				if list.Sessions = without(list.Sessions, u.SessionDeleted.SessionID); len(list.Sessions) == known {
					continue
				}
			case u.Synced != nil && !synced:
				synced, list.HasMore = true, u.Synced.HasMore != nil && *u.Synced.HasMore
			case u.Connection != nil && !synced:
				list.Sessions = nil
				continue
			default:
				continue
			}
			if !yield(SessionList{slices.Clone(list.Sessions), list.HasMore}, nil) {
				return
			}
		}
	}
}

func without(list []Session, id string) []Session {
	return slices.DeleteFunc(list, func(s Session) bool { return s.ID == id })
}
