// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

type access struct{ *Server }

// Authenticate has the api say who calls and whether he may: the gateway knows only which agent a session is of.
func (s access) Authenticate(ctx context.Context, c *route.Call, h http.Header) error {
	if ids.Valid("ses", c.Session) {
		rec, err := projection.ReadSession(ctx, s.Pool, c.Session)
		if err != nil {
			return err
		}
		if rec != nil {
			c.Agent = rec.AgentID
		}
	}
	if c.Project != "" {
		c.Agents = slices.Compact(slices.Sorted(slices.Values(c.Query("agent"))))
	}
	may, err := s.Api.Authorize(ctx, &svcv1.AuthorizeRequest{
		Route: c.Name(), Authorization: h.Get("Authorization"), Author: h.Values(authn.AuthorHeader),
		ProjectId: c.Project, AgentId: c.Agent, SessionId: c.Session, AgentIds: c.Agents})
	if err != nil {
		if _, answered := apierror.Of(err); !answered && status.Code(err) == codes.Unavailable {
			err = fmt.Errorf("%w: %w", apierror.AuthorizationUnavailable(), err)
		}
		return err
	}
	c.Actor, c.Project = may.GetActor(), may.GetProjectId()
	if t := may.GetToken(); t != nil {
		c.Token = &signedtoken.Claims{Session: t.GetSessionId(), ExpiresAt: t.GetExpiresAt()}
	}
	if c.Session == "" && c.Agent != "" {
		if a, err := projection.ReadAgent(ctx, s.Pool, c.Agent); err != nil || !a.Live() {
			return cmp.Or(err, c.NotFound())
		}
	}
	return nil
}

func (access) Authorize(context.Context, *route.Call) error { return nil }

// session is the session that the call names, which may be deleted. Its record goes only with its agent.
func (s *Server) session(ctx context.Context) (*projection.Session, error) {
	rec, err := projection.ReadSession(ctx, s.Pool, route.Of(ctx).Session)
	if err == nil && rec == nil {
		err = eventstore.ErrDeleted
	}
	return rec, err
}

// narrowedTo is the one session that the caller's token is for, or "".
func narrowedTo(ctx context.Context) string {
	if t := route.Of(ctx).Token; t != nil {
		return t.Session
	}
	return ""
}
