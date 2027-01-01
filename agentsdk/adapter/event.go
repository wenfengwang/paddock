// SPDX-License-Identifier: Apache-2.0

package adapter

import (
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"
)

// Event is one report of a harness: the data of one of the log's events, with the harness's own ids. The daemon puts
// paddock's ids in their place and adds what only it knows: the event's id, time, session, turn, actor and cause, a
// message's state, and a failed turn's reason, which is the type of its error. Once an event is on its way, Data belongs
// to its reader.
type Event struct {
	ThreadID string
	// Data is the data of session.thread.started and ended, session.turn.started and ended, message.accepted, created,
	// partial and progress, session.model_message.stopped, session.task.started and ended, session.run.ended,
	// session.error.raised, session.context.compacted, session.harness.changed and emitted, or session.question.asked.
	// A text has one id from its first piece to its end: the text of message.partial is a new piece of the message that
	// is created with the same id once it is finished, and no piece comes after that. The text of message.progress is
	// new too, and its call's id is that of the call's message.
	Data proto.Message
	// Err is why the harness has not taken the message that Data answers.
	Err error
	// Request is the harness's id for the request of a question, which AnswerQuestion takes.
	Request string
}

// Call names a tool call by the harness's own id for it, which has no turn. It is nil without one.
func Call(id *string) *corev1.MessageRef {
	if id == nil || *id == "" {
		return nil
	}
	return &corev1.MessageRef{MessageId: *id}
}

// Failed is the error that ended a turn, in the log's form.
func Failed(e *types.TurnError) *corev1.HarnessError {
	out := &corev1.HarnessError{Type: string(e.Type), Message: strings.ToValidUTF8(e.Message, "\uFFFD")}
	if e.HTTPStatus != nil {
		out.HttpStatus = proto.Int64(int64(*e.HTTPStatus))
	}
	return out
}
