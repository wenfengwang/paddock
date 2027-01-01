// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// renamed are the fields of events and of stored rows that hold the id of an event or a session of the log.
var renamed = map[protoreflect.FullName]bool{
	"paddock.core.v1.Event.id":                                true,
	"paddock.core.v1.Event.session_id":                        true,
	"paddock.core.v1.Event.cause":                             true,
	"paddock.core.v1.SessionQuestionAnsweredData.question_id": true,
	"paddock.core.v1.AgentInboxHandledData.session_ids":       true,
	"paddock.core.v1.CommitAuthor.session_id":                 true,
	"paddock.core.v1.AgentCommitRejectedData.session_id":      true,
	"paddock.core.v1.AgentCommitStartFailedData.session_id":   true,
	"paddock.core.v1.AgentCommitRolledBackData.session_id":    true,
	"paddock.link.v1.SandboxChange.event_id":                  true,
	"paddock.link.v1.TurnEnd.event_id":                        true,
	"paddock.link.v1.TurnStop.event_id":                       true,
	"paddock.view.v1.Session.opened_by":                       true,
	"paddock.view.v1.Session.killed_by":                       true,
}

// Rename gives the events and sessions that m names the ids that they have in agentID's copy of their log. An id in a text is
// left as it is.
func Rename(m protoreflect.Message, agentID string) {
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		rename := func(v protoreflect.Value) protoreflect.Value {
			if f.Message() != nil {
				Rename(v.Message(), agentID)
				return v
			}
			return protoreflect.ValueOfString(ids.In(agentID, v.String()))
		}
		switch {
		case f.IsMap():
			if f.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
					Rename(v.Message(), agentID)
					return true
				})
			}
		case f.Message() == nil && !renamed[f.FullName()]:
		case f.IsList():
			for i := range v.List().Len() {
				v.List().Set(i, rename(v.List().Get(i)))
			}
		default:
			m.Set(f, rename(v))
		}
		return true
	})
}

// Rename renames what the row and its data name. Data that cannot be read stays as it is: its session is folded anew.
func (r *Row) Rename(agentID string) {
	m := stored[r.Kind].ProtoReflect().New().Interface()
	if r.Kind == ChangeSession {
		r.ID = ids.In(agentID, r.ID)
	}
	if proto.Unmarshal(r.Data, m) != nil {
		return
	}
	Rename(m.ProtoReflect(), agentID)
	if it, ok := m.(*publicv1.Item); ok && it.Message == nil {
		it.Id = ids.In(agentID, it.Id)
		r.ID = it.Id
	}
	if b, err := binary.Marshal(m); err == nil {
		r.Data = b
	}
}
