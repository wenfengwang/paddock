// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// queue puts a message into the session that target names, and creates it when there is none. eventID may be empty.
func (b *box) queue(eventID string, target Target, content *corev1.Message) (id string, created bool, err error) {
	switch {
	case target.SessionID != "":
		id = target.SessionID
		var live bool
		if err := b.q.QueryRow(b.ctx, `SELECT EXISTS (SELECT 1 FROM gw_sessions WHERE session_id = $1 AND agent_id = $2 AND NOT deleted)`, id, b.agentID).Scan(&live); err != nil {
			return "", false, fmt.Errorf("inbox: read session %s: %w", id, err)
		}
		if !live {
			return "", false, fmt.Errorf("%w: there is no session %s", control.ErrNotFound, id)
		}
	case target.ExternalID != nil:
		if id = b.sessions[*target.ExternalID]; id == "" {
			if id, err = projection.SessionByKey(b.ctx, b.q, b.agentID, *target.ExternalID); err != nil {
				return "", false, err
			}
		}
	}
	cause := b.cause
	if id == "" {
		d, err := b.session(target)
		if err != nil {
			return "", false, err
		}
		id, created = ids.New("ses"), true
		first := b.say(&corev1.Event{SessionId: &id, Data: d})
		b.after = append(b.after, func(tx *eventstore.Tx) error {
			return projection.SetSystemPrompt(b.ctx, tx, id, target.Create.SystemPrompt)
		})
		if cause == nil {
			cause = &first
		}
		if target.ExternalID != nil {
			b.sessions[*target.ExternalID] = id
		}
	}
	b.say(&corev1.Event{Id: eventID, SessionId: &id, Cause: cause,
		Data: &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{Message: content}}}})
	return id, created, nil
}

func (b *box) session(t Target) (*corev1.EventData, error) {
	c := t.Create
	d := &corev1.SessionLifecycleCreatedData{Config: c.Config, Metadata: c.Metadata, ExternalId: t.ExternalID, Cwd: c.Cwd}
	if d.Config == nil {
		d.Config = &corev1.LayerConfig{}
	}
	if d.Metadata == nil {
		d.Metadata = &structpb.Struct{}
	}
	if c.Harness != nil {
		d.Harness = *c.Harness
	} else {
		live, err := directory.Live(b.ctx, b.q, b.agentID)
		if err != nil {
			return nil, err
		}
		d.Harness = live.Definition.Harness
	}
	if d.Harness == "" {
		return nil, apierror.Invalid("harness", "the agent's paddock.yaml names no harness, so the session has to name one")
	}
	if err := control.CheckSessionEntries(b.ctx, b.q, b.agentID, d.Config); err != nil {
		return nil, err
	}
	return &corev1.EventData{Data: &corev1.EventData_SessionLifecycleCreated{SessionLifecycleCreated: d}}, nil
}

// deliver queues what a run of an entry sends. A message with an id that the entry gave to the session before is a duplicate.
func (b *box) deliver(name string, messages []*linkv1.InboxMessage) ([]*linkv1.InboxDelivery, error) {
	b.actor = &corev1.Actor{Kind: "external", Id: &name}
	defer func() { b.actor = system }()
	var out []*linkv1.InboxDelivery
	given := map[string]string{}
	for _, m := range messages {
		target, err := targetOf(m.GetSession())
		if err != nil {
			return nil, err
		}
		key := idKey(m.GetSession(), m.GetId())
		to := given[string(key)]
		if m.GetId() != "" && to == "" {
			err := b.q.QueryRow(b.ctx, `SELECT session_id FROM gw_inbox_ids WHERE agent_id = $1 AND name = $2 AND key = $3`, b.agentID, name, key).Scan(&to)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("inbox: find a delivered id: %w", err)
			}
		}
		if to != "" {
			out = append(out, &linkv1.InboxDelivery{SessionId: to, Duplicate: true})
			continue
		}
		if m.GetText() == "" {
			return nil, apierror.Invalid("text", "a message to %s is empty", m.GetSession())
		}
		if to, _, err = b.queue("", target, textMessage(m.GetText())); err != nil {
			return nil, err
		}
		if m.GetId() != "" {
			given[string(key)] = to
			b.exec(`INSERT INTO gw_inbox_ids (agent_id, name, key, session_id) VALUES ($1, $2, $3, $4)`, b.agentID, name, key, to)
		}
		out = append(out, &linkv1.InboxDelivery{SessionId: to})
	}
	return out, nil
}

func idKey(session, id string) []byte {
	h := sha256.New()
	binary.Write(h, binary.BigEndian, int64(len(session)))
	h.Write([]byte(session))
	h.Write([]byte(id))
	return h.Sum(nil)
}

func textMessage(text string) *corev1.Message {
	return &corev1.Message{Id: ids.New("msg"), Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}}
}

func targetOf(name string) (Target, error) {
	if strings.HasPrefix(name, "ses_") {
		return Target{SessionID: name}, nil
	}
	if !ValidExternalID(name) {
		return Target{}, apierror.Invalid("session", "%q is not a session's name: 1 to %d bytes without control characters", clean(name, 100), maxExternalID)
	}
	return Target{ExternalID: &name}, nil
}

// refusal is what a function or an agent is told about a message that cannot be sent. It is empty for a failure of the server.
func refusal(err error) string {
	no, ok := apierror.Of(err)
	switch {
	case error(no) == control.ErrNotFound:
		return strings.TrimPrefix(err.Error(), control.ErrNotFound.Error()+": ")
	case !ok || no.Status >= http.StatusInternalServerError:
		return ""
	case no.Details.GetField() == "harness":
		return "no session can be created: paddock.yaml names no harness"
	}
	return no.Message
}

// SendToSession sends what an agent's tool sends. The id of the message is that of the call, so a call that is made twice sends once.
func (s *Service) SendToSession(ctx context.Context, agentID string, r *linkv1.SendToSessionRequest) (*linkv1.SendToSessionResponse, error) {
	if !ids.Valid("evt", r.GetEventId()) || !ids.Valid("ses", r.GetSessionId()) {
		return nil, status.Error(codes.InvalidArgument, "inbox: a send to a session needs an event_id and the session_id of its sender")
	}
	target, err := targetOf(r.GetTarget())
	if n := len(r.GetText()); err == nil && (n == 0 || n > maxMessage) {
		err = apierror.Invalid("text", "the text has %d bytes; a message has 1 to %d", n, maxMessage)
	}
	resp := &linkv1.SendToSessionResponse{}
	if err == nil {
		content := textMessage(r.GetText())
		content.Id = "msg_" + strings.TrimPrefix(r.GetEventId(), "evt_")
		err = s.send(ctx, agentID, func(b *box) (err error) {
			b.actor = &corev1.Actor{Kind: "agent", Id: &r.SessionId}
			resp.SessionId, err = b.once(r.GetEventId(), target, content)
			return err
		})
	}
	if problem := refusal(err); problem != "" {
		return &linkv1.SendToSessionResponse{Error: problem}, nil
	}
	return resp, err
}

// once queues a message, unless one with its id was queued before. It returns the session that has it.
func (b *box) once(eventID string, target Target, content *corev1.Message) (string, error) {
	before, err := projection.MessageByID(b.ctx, b.q, b.agentID, content.Id)
	if err != nil {
		return "", err
	}
	if before != nil {
		return before.SessionID, nil
	}
	id, _, err := b.queue(eventID, target, content)
	return id, err
}

// Notice is a message of paddock's own to an agent about its directory.
type Notice struct {
	AgentID string
	// Session is the external id of the session that gets it, which is created when there is none.
	Session string
	Reason  string
	Text    string
	// Key makes the notice once per agent.
	Key string
}

// Notified says whether the agent got the notice with this key, for a caller whose text takes work.
func (s *Service) Notified(ctx context.Context, agentID, key string) (bool, error) {
	m, err := projection.MessageByID(ctx, s.opts.Pool, agentID, ids.Of("msg", key))
	return m != nil, err
}

// Notify sends a notice, unless its key was used before or the agent may not change itself.
func (s *Service) Notify(ctx context.Context, n Notice) error {
	content := systemMessage(n.Reason, n.Text)
	content.Id = ids.Of("msg", n.Key)
	return s.send(ctx, n.AgentID, func(b *box) error {
		if !b.directory().SelfEdit {
			return nil
		}
		_, err := b.once("", Target{ExternalID: &n.Session}, content)
		return err
	})
}

func systemMessage(reason, text string) *corev1.Message {
	return &corev1.Message{Id: ids.New("msg"), Kind: "system", Content: &corev1.Message_System{System: &corev1.SystemContent{Reason: reason, Text: text}}}
}
