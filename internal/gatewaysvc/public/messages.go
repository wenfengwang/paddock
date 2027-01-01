// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"cmp"
	"context"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func textMessage(m *publicv1.SessionMessage) (*corev1.Message, error) {
	files, err := attachments(m)
	return &corev1.Message{Id: m.GetMessageId(), Kind: "user.text", Metadata: m.Metadata,
		Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: m.Text, Attachments: files}}}, err
}

func (s *Server) send(ctx context.Context, msg *corev1.Message) (*publicv1.SendReceipt, error) {
	c := route.Of(ctx)
	res, err := s.Inbox.Send(ctx, inbox.Send{AgentID: c.Agent, Target: inbox.Target{SessionID: c.Session}, Message: msg,
		Actor: c.Actor})
	if err != nil {
		return nil, err
	}
	return &publicv1.SendReceipt{MessageId: res.MessageID, SessionId: res.SessionID}, nil
}

func (s *Server) Send(ctx context.Context, in *publicv1.SendSessionRequest) (*publicv1.SendReceipt, error) {
	msg, err := textMessage(in.GetBody().GetMessage())
	if err != nil {
		return nil, err
	}
	return s.send(ctx, msg)
}

func (s *Server) Stop(ctx context.Context, in *publicv1.StopSessionRequest) (*publicv1.SendReceipt, error) {
	b, stop := in.GetBody(), &corev1.StopContent{}
	if t := b.Target; t != nil {
		stop.ThreadId, stop.TaskId = t.ThreadId, t.TaskId
		switch {
		case (t.ThreadId == nil) == (t.TaskId == nil):
			return nil, apierror.Invalid("target", "a target names one threadId or one taskId")
		case t.GetThreadId() == "main":
			return nil, apierror.Invalid("target.threadId", "the main thread's turn is stopped without a target")
		}
	}
	stop.CancelQueued = b.Target == nil
	if b.CancelQueued != nil {
		stop.CancelQueued = *b.CancelQueued
	}
	return s.send(ctx, &corev1.Message{Id: b.GetMessageId(), Kind: "user.stop",
		Content: &corev1.Message_Stop{Stop: stop}})
}

func (s *Server) Compact(ctx context.Context, in *publicv1.CompactSessionRequest) (*publicv1.SendReceipt, error) {
	return s.send(ctx, &corev1.Message{Id: in.GetBody().GetMessageId(), Kind: "user.compact",
		Content: &corev1.Message_Compact{Compact: &corev1.CompactContent{}}})
}

func (s *Server) AnswerQuestion(ctx context.Context, in *publicv1.AnswerSessionRequest) (*publicv1.SendReceipt, error) {
	c, b := route.Of(ctx), in.GetBody()
	switch {
	case !ids.Valid("evt", in.GetQuestionId()):
		return nil, apierror.NotFound("no such question request")
	case b.MessageId != nil && !ids.Valid("msg", b.GetMessageId()):
		return nil, apierror.Invalid("messageId", "a message id is msg_ and a ULID")
	case b.Dismiss != nil && b.Answers != nil:
		return nil, apierror.Invalid("answers", "a dismissal takes no answers")
	case b.Answers == nil && !b.GetDismiss():
		return nil, apierror.Invalid("answers", "an answer gives answers, or dismiss: true")
	}
	id := cmp.Or(b.GetMessageId(), ids.New("msg"))
	if _, err := s.Control.AnswerQuestion(ctx, control.AnswerQuestion{AgentID: c.Agent, SessionID: c.Session,
		QuestionID: in.GetQuestionId(), EventID: ids.New("evt"), MessageID: id, Answers: b.GetAnswers().GetValues(),
		Dismiss: b.GetDismiss(), Requester: control.Requester{Actor: c.Actor}}); err != nil {
		return nil, err
	}
	return &publicv1.SendReceipt{MessageId: id, SessionId: c.Session}, nil
}
