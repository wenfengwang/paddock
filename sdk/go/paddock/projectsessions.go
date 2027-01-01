// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"cmp"
	"encoding/json"
	"strings"
)

// SessionOrder is the fact a session list sorts on, newest first.
type SessionOrder string

// The orders of a session list.
const (
	SessionsByCreatedAt      SessionOrder = "createdAt"
	SessionsByLastActivityAt SessionOrder = "lastActivityAt"
)

// UpdateSessionDeleted is a session list watch's update for a session
// deleted by itself or with its agent.
const UpdateSessionDeleted UpdateKind = "sessionDeleted"

// SessionsUpdate is one update of a watch of an agent's sessions. Kind names
// it; on a frame exactly one of the frame fields is set, or Unknown for a kind
// this version does not know.
type SessionsUpdate struct {
	Kind           UpdateKind
	Session        *SessionsWatchFrameSession
	SessionDeleted *SessionsWatchFrameSessionDeleted
	Synced         *SessionsWatchFrameSynced
	Unknown        json.RawMessage
	// Connection is set on a connection update.
	Connection *Connection
	// EndReason is set on an end update, the last one.
	EndReason EndReason
	cursor    Cursor
}

// Cursor is the point to continue from after this update. Store it and pass
// it back as AgentSessionWatchOptions.Since.
func (u SessionsUpdate) Cursor() Cursor { return u.cursor }

// MarshalJSON writes the update as the JS SDK's SessionsUpdate.
func (u SessionsUpdate) MarshalJSON() ([]byte, error) {
	if v, ok := controlJSON(u.Kind, u.Connection, u.EndReason); ok {
		return json.Marshal(v)
	}
	return json.Marshal(SessionsWatchFrame{Session: u.Session, SessionDeleted: u.SessionDeleted, Synced: u.Synced, Unknown: u.Unknown})
}

func newestFirst(order SessionOrder) func(a, b Session) int {
	key := func(s Session) string {
		if order == SessionsByLastActivityAt {
			return s.Summary.LastActivityAt
		}
		return s.CreatedAt
	}
	return func(a, b Session) int {
		return cmp.Or(strings.Compare(key(b), key(a)), strings.Compare(b.ID, a.ID))
	}
}
