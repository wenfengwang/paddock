// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/configapi"
	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func sessionResource(s *projection.Session, summary *publicv1.SessionSummary) *publicv1.Session {
	return &publicv1.Session{
		Id: s.ID, AgentId: s.AgentID, ExternalId: s.Key, Harness: s.Harness, Cwd: s.Cwd, Metadata: s.Metadata,
		Config: configmerge.WithoutFiles(s.Config), CreatedAt: corejson.FormatTime(s.CreatedAt), Deleted: s.Deleted,
		Summary: summary,
	}
}

func (s *Server) sessionAt(ctx context.Context, q projection.Querier, sessionID string) (*publicv1.Session, error) {
	rec, err := projection.ReadSession(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("public: session %s is not in the projection", sessionID)
	}
	sums, err := s.summaries(ctx, q, []*projection.Session{rec})
	if err != nil {
		return nil, err
	}
	return sessionResource(rec, sums[rec.ID]), nil
}

func (s *Server) GetSession(ctx context.Context, _ *publicv1.GetSessionRequest) (*publicv1.Session, error) {
	rec, err := s.session(ctx)
	if err != nil {
		return nil, err
	}
	sums, err := s.summaries(ctx, s.Pool, []*projection.Session{rec})
	if err != nil {
		return nil, err
	}
	return sessionResource(rec, sums[rec.ID]), nil
}

func (s *Server) resources(ctx context.Context, recs []*projection.Session) ([]*publicv1.Session, error) {
	sums, err := s.summaries(ctx, s.Pool, recs)
	out := make([]*publicv1.Session, len(recs))
	for i, rec := range recs {
		out[i] = sessionResource(rec, sums[rec.ID])
	}
	return out, err
}

const (
	byCreation = "createdAt"
	byActivity = "lastActivityAt"
)

// lastOf is the last session of a page, and of which list in which order it is.
type lastOf struct {
	Of string `json:"of"`
	paging.TimeID
}

func (s *Server) sessionPage(ctx context.Context, l projection.SessionList, order string, from *publicv1.Cursor,
	limit int32) (*publicv1.SessionPage, error) {
	order = cmp.Or(order, byCreation)
	of := l.Of + " " + order
	at, err := route.After(from, lastOf{of, route.Newest})
	if err != nil || at.Of != of {
		return nil, cmp.Or(err, notOfThisList())
	}
	l.Activity = order == byActivity
	recs, err := l.Read(ctx, s.Pool, at.TimeID, int(limit))
	if err != nil {
		return nil, err
	}
	page := &publicv1.SessionPage{}
	recs, page.NextCursor = paging.Trim(recs, int(limit),
		func(r *projection.Session) lastOf { return lastOf{of, l.Place(r)} })
	page.Data, err = s.resources(ctx, recs)
	return page, err
}

func (s *Server) ListSessions(ctx context.Context, in *publicv1.ListSessionsRequest) (*publicv1.SessionPage, error) {
	list := projection.ProjectSessions(in.GetProjectId(), route.Of(ctx).Agents)
	return s.sessionPage(ctx, list, in.GetOrder(), in.GetCursor(), in.GetLimit())
}

func (s *Server) ListAgentSessions(ctx context.Context,
	in *publicv1.ListAgentSessionsRequest) (*publicv1.SessionPage, error) {
	list := projection.AgentSessions(in.GetAgentId(), narrowedTo(ctx))
	return s.sessionPage(ctx, list, in.GetOrder(), in.GetCursor(), in.GetLimit())
}

func (s *Server) CreateSession(ctx context.Context,
	in *publicv1.CreateSessionAgentRequest) (*publicv1.CreateSessionResult, error) {
	c, b := route.Of(ctx), in.GetBody()
	if b.ExternalId != nil && !inbox.ValidExternalID(b.GetExternalId()) {
		return nil, apierror.Invalid("externalId",
			"an external id is 1 to 500 bytes of UTF-8 without control characters")
	}
	if strings.ContainsRune(b.GetCwd(), 0) {
		return nil, apierror.Invalid("cwd", "a working directory cannot contain NUL")
	}
	config, err := ownConfig(b.Config)
	if err != nil {
		return nil, err
	}
	if err := s.checkNewSession(ctx, b); err != nil {
		return nil, err
	}
	if b.Message != nil {
		return s.createAndSend(ctx, b, config)
	}
	id := c.NewID("ses")
	seq, err := s.Control.In(c.Tx).CreateSession(ctx, control.CreateSession{AgentID: c.Agent, SessionID: id,
		EventID: c.NewID("evt"), Harness: b.GetHarness(), Config: config, Metadata: b.Metadata,
		ExternalID: b.ExternalId, Cwd: b.Cwd, SystemPrompt: b.SystemPrompt,
		Requester: control.Requester{Actor: c.Actor}})
	if err == nil && seq == 0 {
		id, err = projection.SessionByKey(ctx, c.Tx, c.Agent, b.GetExternalId())
	}
	if err != nil {
		return nil, err
	}
	made, err := s.sessionAt(ctx, c.Tx, id)
	return &publicv1.CreateSessionResult{Session: made, Created: seq != 0}, err
}

func (s *Server) createAndSend(ctx context.Context, b *publicv1.CreateSessionRequest,
	config *corev1.LayerConfig) (*publicv1.CreateSessionResult, error) {
	c := route.Of(ctx)
	msg, err := textMessage(b.Message)
	if err != nil {
		return nil, err
	}
	res, err := s.Inbox.Send(ctx, inbox.Send{AgentID: c.Agent, Message: msg, Actor: c.Actor,
		Target: inbox.Target{ExternalID: b.ExternalId, Create: inbox.Create{Harness: b.Harness, Cwd: b.Cwd,
			Config: config, Metadata: b.Metadata, SystemPrompt: b.SystemPrompt}}})
	if err != nil {
		return nil, err
	}
	sess, err := s.sessionAt(ctx, s.Pool, res.SessionID)
	return &publicv1.CreateSessionResult{Session: sess, Created: res.Created, MessageId: &res.MessageID}, err
}

func ownConfig(in *publicv1.LayerConfigInput) (*corev1.LayerConfig, error) {
	values, err := configapi.Create(in)
	if err != nil {
		return nil, err
	}
	_, own, err := configapi.Own(values)
	return own, err
}

func (s *Server) UpdateSession(ctx context.Context, in *publicv1.UpdateSessionRequest) (*publicv1.Session, error) {
	c, metadata := route.Of(ctx), in.GetBody().GetMetadata().GetFields()
	by := control.Requester{Actor: c.Actor}
	if _, err := s.Control.In(c.Tx).UpdateSessionMetadata(ctx, c.Agent, c.Session, c.NewID("evt"), metadata,
		by); err != nil {
		return nil, err
	}
	return s.sessionAt(ctx, c.Tx, c.Session)
}

func (s *Server) layers(ctx context.Context, q projection.Querier, sessionID string) (*publicv1.ConfigLayers, error) {
	sess, err := projection.ReadSession(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, projection.ErrNotFound
	}
	live, err := directory.Live(ctx, q, sess.AgentID)
	if err != nil {
		return nil, err
	}
	agent, err := directory.Config(ctx, q, live)
	if err != nil {
		return nil, err
	}
	return &publicv1.ConfigLayers{Agent: agent, Session: sess.Own, Merged: configmerge.Merge(agent, sess.Own)}, nil
}

func (s *Server) GetSessionConfig(ctx context.Context,
	in *publicv1.GetSessionConfigRequest) (*publicv1.ConfigLayers, error) {
	return s.layers(ctx, s.Pool, in.GetSessionId())
}

func (s *Server) UpdateSessionConfig(ctx context.Context,
	in *publicv1.UpdateSessionConfigRequest) (*publicv1.ConfigLayers, error) {
	c := route.Of(ctx)
	changes, err := configapi.Patch(in.GetBody())
	if err != nil {
		return nil, err
	}
	sess, err := projection.ReadSession(ctx, c.Tx, c.Session)
	if err == nil && sess != nil {
		err = s.checkModels(ctx, sess.Harness, namedModel{"model", in.GetBody().GetModel()}, namedModel{"smallModel", in.GetBody().GetSmallModel()})
	}
	if err == nil {
		by := control.Requester{Actor: c.Actor}
		_, err = s.Control.In(c.Tx).UpdateSessionConfig(ctx, c.Agent, c.Session, c.NewID("evt"), changes, by)
	}
	if err != nil {
		return nil, err
	}
	return s.layers(ctx, c.Tx, c.Session)
}

func (s *Server) DeleteSession(ctx context.Context, _ *publicv1.DeleteSessionRequest) (*emptypb.Empty, error) {
	c := route.Of(ctx)
	_, err := s.Control.In(c.Tx).DeleteSession(ctx, c.Agent, c.Session, c.NewID("evt"),
		control.Requester{Actor: c.Actor})
	return &emptypb.Empty{}, err
}
