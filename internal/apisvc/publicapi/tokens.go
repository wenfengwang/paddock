// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"net/http"
	"slices"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/apisvc/access"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func (s *Service) CreateToken(ctx context.Context,
	in *publicv1.CreateTokenProjectRequest) (*publicv1.ClientToken, error) {
	c, project, b := route.Of(ctx), in.GetProjectId(), in.GetBody()
	if c.Actor.GetKind() == "user" {
		return nil, apierror.Invalid(authn.AuthorHeader, "a token's author is the author field of its request")
	}
	agents, err := tokenAgents(b)
	if err != nil {
		return nil, err
	}
	ttl := access.DefaultTokenTTL
	if b.TtlSeconds != nil {
		ttl = time.Duration(b.GetTtlSeconds()) * time.Second
	}
	var actions []authz.Action
	for _, name := range b.GetGrants() {
		g, ok := signedtoken.Grants[name]
		if !ok {
			return nil, apierror.Invalid("grants", "no grant %q", name)
		}
		if g.AgentWide && b.Session != nil {
			return nil, apierror.Invalid("grants", "%s is for a token for agents; a token for a session has no access to files or terminals. "+
				"Leave the grant out, or ask with agents instead of session", name)
		}
		actions = append(actions, g.Action)
	}
	if b.Session != nil {
		if agents, err = s.sessionAgent(ctx, project, b.GetSession()); err != nil {
			return nil, err
		}
	}
	for _, id := range agents {
		if err := s.reach(ctx, project, id); err != nil {
			return nil, err
		}
		for _, action := range actions {
			if err := s.rules.Ask(ctx, c, action, project, id); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range agents {
		if there, err := s.inProject(ctx, project, id); err != nil {
			return nil, err
		} else if !there {
			return nil, apierror.Invalid("agents", "the project has no agent %s", id)
		}
	}
	if err := s.projectExists(ctx, project); err != nil {
		return nil, err
	}
	tok, claims, err := access.Mint(s.TokenKeys, s.Now(), access.TokenRequest{ProjectID: project, AgentIDs: agents,
		SessionID: b.GetSession(), Author: signedtoken.Author{ID: b.Author.GetId(), Name: b.Author.Name}, TTL: ttl,
		Grants: slices.Compact(slices.Sorted(slices.Values(b.GetGrants())))})
	if err != nil {
		return nil, err
	}
	return &publicv1.ClientToken{Token: tok, Id: claims.TokenID, ProjectId: project, Agents: agents, Session: b.Session,
		Grants: b.GetGrants(), Author: &corev1.Actor{Kind: "user", Id: &claims.Author.ID, Name: claims.Author.Name},
		ExpiresAt: corejson.FormatTime(time.Unix(claims.ExpiresAt, 0))}, nil
}

func tokenAgents(b *publicv1.CreateClientTokenRequest) (agents []string, err error) {
	switch {
	case b.Session == nil && len(b.GetAgents()) == 0:
		return nil, apierror.Invalid("agents", "a token covers 1 to %d agents, or one session", signedtoken.MaxAgents)
	case b.Session != nil && len(b.GetAgents()) > 0:
		return nil, apierror.Invalid("agents", "a token narrowed to a session takes no agents")
	case b.Session != nil && !ids.Valid("ses", b.GetSession()):
		return nil, apierror.Invalid("session", "want ses_ and a ULID, got %q", b.GetSession())
	}
	for _, id := range b.GetAgents() {
		if !ids.Valid("agt", id) {
			return nil, apierror.Invalid("agents", "want agt_ and a ULID, got %q", id)
		}
		if !slices.Contains(agents, id) {
			agents = append(agents, id)
		}
	}
	if len(agents) > signedtoken.MaxAgents {
		return nil, apierror.Invalid("agents", "a token covers at most %d agents", signedtoken.MaxAgents)
	}
	return agents, nil
}

func (s *Service) sessionAgent(ctx context.Context, project, session string) ([]string, error) {
	found, err := s.Gateway.FindSession(ctx, &svcv1.FindSessionRequest{SessionId: session})
	if err != nil {
		return nil, err
	}
	there, err := s.inProject(ctx, project, found.GetAgentId())
	if err != nil || there {
		return []string{found.GetAgentId()}, err
	}
	if err := s.reach(ctx, project, ""); err != nil {
		return nil, err
	}
	return nil, apierror.Invalid("session", "the project has no session %s", session)
}

// reach answers the same for what the caller may not read and for what is not there.
func (s *Service) reach(ctx context.Context, project, agent string) error {
	err := s.rules.Ask(ctx, route.Of(ctx), authz.AgentsRead, project, agent)
	if err != nil && route.AsError(err).Status < http.StatusInternalServerError {
		return apierror.NotFound("not found in the credential's scope")
	}
	return err
}

func (s *Service) inProject(ctx context.Context, project, agentID string) (bool, error) {
	a, err := registry.Get(ctx, s.DB, agentID, registry.Plain)
	return a != nil && a.State == registry.Active && a.ProjectID == project, err
}
