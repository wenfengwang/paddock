// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

const (
	maxText       = 100_000
	maxStopTarget = 255
	maxExternalID = 500
)

func ValidExternalID(id string) bool {
	return id != "" && len(id) <= maxExternalID && utf8.ValidString(id) && strings.IndexFunc(id, unicode.IsControl) < 0
}

type Target struct {
	SessionID  string
	ExternalID *string
	Create     Create
}

type Create struct {
	Harness      *string
	Cwd          *string
	Config       *corev1.LayerConfig
	Metadata     *structpb.Struct
	SystemPrompt *string
}

type Send struct {
	AgentID string
	Target  Target
	Message *corev1.Message
	Actor   *corev1.Actor
}

type SendResult struct {
	SessionID string
	Created   bool
	MessageID string
}

func (s *Service) Send(ctx context.Context, r Send) (*SendResult, error) {
	if err := r.Check(); err != nil {
		return nil, err
	}
	var res *SendResult
	err := s.send(ctx, r.AgentID, func(b *box) (err error) {
		if res, err = sent(ctx, b.q, r); err != nil || res != nil {
			return err
		}
		content := r.Message
		if content.GetId() == "" {
			content = proto.Clone(content).(*corev1.Message)
			content.Id = ids.New("msg")
		}
		b.actor = r.Actor
		id, created, err := b.queue("", r.Target, content)
		res = &SendResult{SessionID: id, Created: created, MessageID: content.Id}
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (r Send) Check() error {
	if h := r.Target.Create.Harness; h != nil && !slices.Contains(control.Harnesses, *h) {
		return apierror.Invalid("harness", "want one of %v, got %q", control.Harnesses, *h)
	}
	if err := control.CheckLayer("config.", r.Target.Create.Config); err != nil {
		return err
	}
	if err := control.CheckMetadata("metadata", r.Target.Create.Metadata); err != nil {
		return err
	}
	if id := r.Message.GetId(); id != "" && !ids.Valid("msg", id) {
		return apierror.Invalid("messageId", "a message id is msg_ and a ULID")
	}
	switch r.Message.GetKind() {
	case "user.text":
		text := r.Message.GetText()
		if t := text.GetText(); (t == "" && len(text.GetAttachments()) == 0) || len(t) > maxText || !utf8.ValidString(t) {
			return apierror.Invalid("message.text", "a text is 1 byte to 100 KB of UTF-8, or empty with attachments")
		}
	case "user.stop":
		return checkStop(r.Message.GetStop())
	case "user.compact":
	default:
		return apierror.Invalid("message", "want a user.text, a user.stop or a user.compact, got %q", r.Message.GetKind())
	}
	return nil
}

func checkStop(c *corev1.StopContent) error {
	for _, t := range []struct {
		field string
		id    *string
	}{{"target.threadId", c.ThreadId}, {"target.taskId", c.TaskId}} {
		if t.id != nil && (*t.id == "" || len(*t.id) > maxStopTarget || !utf8.ValidString(*t.id) || strings.IndexFunc(*t.id, unicode.IsControl) >= 0) {
			return apierror.Invalid(t.field, "want 1 to %d bytes of UTF-8 without control characters", maxStopTarget)
		}
	}
	return nil
}

func sent(ctx context.Context, q projection.Querier, r Send) (*SendResult, error) {
	id := r.Message.GetId()
	if id == "" {
		return nil, nil
	}
	m, err := projection.MessageByID(ctx, q, r.AgentID, id)
	if err != nil || m == nil {
		return nil, err
	}
	same, err := sameTarget(ctx, q, r, m)
	if err == nil && same {
		same, err = sameMessage(ctx, q, r, m)
	}
	if err != nil {
		return nil, err
	}
	if !same {
		return nil, fmt.Errorf("%w: %s", control.ErrMessageIDExists, id)
	}
	return &SendResult{SessionID: m.SessionID, MessageID: id}, nil
}

func sameTarget(ctx context.Context, q projection.Querier, r Send, m *projection.QueuedMessage) (bool, error) {
	switch {
	case r.Target.SessionID != "":
		return r.Target.SessionID == m.SessionID, nil
	case r.Target.ExternalID != nil:
		id, err := projection.SessionByKey(ctx, q, r.AgentID, *r.Target.ExternalID)
		return id == m.SessionID, err
	}
	return m.SessionCreated, nil
}

func sameMessage(ctx context.Context, q projection.Querier, r Send, m *projection.QueuedMessage) (bool, error) {
	e, err := eventstore.At(ctx, q, r.AgentID, m.Seq)
	if err != nil {
		return false, fmt.Errorf("inbox: read message %s: %w", r.Message.GetId(), err)
	}
	stored := e.GetData().GetMessageQueued().GetMessage()
	return stored != nil && proto.Equal(withMetadata(stored), withMetadata(r.Message)) && proto.Equal(r.Actor, e.Actor), nil
}

func withMetadata(m *corev1.Message) *corev1.Message {
	if m.Metadata != nil {
		return m
	}
	out := proto.Clone(m).(*corev1.Message)
	out.Metadata = &structpb.Struct{}
	return out
}
