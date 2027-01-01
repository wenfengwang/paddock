// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/access"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authn"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

type Options struct {
	DB           *pgxpool.Pool
	Gateway      svcv1.GatewayClient
	Runtime      svcv1.RuntimeClient
	TokenKeys    signedtoken.Keys
	SecretKey    []byte
	ProviderHTTP http.RoundTripper
	Plugin       authz.Plugin
	Now          func() time.Time
	Log          *slog.Logger

	DeploymentModels modelcatalog.Deployment
}

type Service struct {
	Options
	rules        access.Rules
	lastDeployed atomic.Pointer[deployedProviders]
}

func New(opts Options) *Service {
	s := &Service{Options: opts}
	s.rules = access.Rules{Plugin: opts.Plugin, Tokens: opts.TokenKeys.Verifier, Now: opts.Now, Locate: s.locate}
	return s
}

func (s *Service) now() time.Time {
	return s.Now().UTC().Truncate(time.Millisecond)
}

type (
	elsewhere struct {
		publicv1.UnimplementedAgentsServer
	}
	agents struct {
		elsewhere
		*Service
	}
)

func (s *Service) Routes() *route.Server {
	r := route.New(route.Options{DB: s.DB, Receipts: "api_receipts", Access: s.rules, Now: s.Now, Log: s.Log})
	publicv1.RegisterProjectsServer(r, s)
	publicv1.RegisterTemplatesServer(r, s)
	publicv1.RegisterModelProvidersServer(r, s)
	publicv1.RegisterSandboxProvidersServer(r, s)
	atGateway := []string{"WatchAgent", "GetAgentHarnesses"}
	here := func(name string) bool { return !slices.Contains(atGateway, name) }
	r.RegisterService(route.Part(publicv1.Agents_ServiceDesc, here), agents{Service: s})
	publicv1.RegisterTokensServer(r, s)
	publicv1.RegisterUsageServer(r, s)
	publicv1.RegisterFilesServer(r, s)
	publicv1.RegisterSandboxServer(r, s)
	return r
}

// Authorize decides on a call that the gateway serves.
func (s *Service) Authorize(ctx context.Context, r *svcv1.AuthorizeRequest) (*svcv1.AuthorizeResponse, error) {
	target := route.Target{Project: r.GetProjectId(), Agent: r.GetAgentId(), Session: r.GetSessionId(),
		Agents: r.GetAgentIds()}
	c, err := route.Asked(r.GetRoute(), target)
	if err != nil {
		return nil, err
	}
	headers := http.Header{"Authorization": {r.GetAuthorization()}, authn.AuthorHeader: r.GetAuthor()}
	if err := s.rules.Authenticate(ctx, c, headers); err != nil {
		return nil, err
	}
	if err := s.rules.Authorize(ctx, c); err != nil {
		return nil, err
	}
	out := &svcv1.AuthorizeResponse{Actor: c.Actor, ProjectId: c.Project}
	if c.Token != nil {
		out.Token = &svcv1.AuthorizeResponse_ClientToken{SessionId: c.Token.Session, ExpiresAt: c.Token.ExpiresAt}
	}
	return out, nil
}

// locate finds what a path names. What is deleted is found by its delete alone, whose retry gets the first answer.
func (s *Service) locate(ctx context.Context, c *route.Call) error {
	action := authz.Action(c.Options().GetAction())
	if c.Agent == "" && ids.Valid("ses", c.Session) {
		found, err := s.Gateway.FindSession(ctx, &svcv1.FindSessionRequest{SessionId: c.Session})
		if err != nil {
			return err
		}
		c.Agent = found.GetAgentId()
	}
	if c.Agent == "" && c.Session == "" {
		if c.Creates() || action == authz.ProjectsDelete {
			return nil
		}
		if err := s.projectExists(ctx, c.Project); err != nil || action != authz.SandboxesWrite {
			return err
		}
		return s.projectsOwn(ctx, c.Param("id"))
	}
	if !ids.Valid("agt", c.Agent) {
		return c.NotFound()
	}
	a, err := registry.Get(ctx, s.DB, c.Agent, registry.Plain)
	if err != nil {
		return err
	}
	if a == nil || a.State != registry.Active && action != authz.AgentsDelete {
		return c.NotFound()
	}
	c.Project = a.ProjectID
	return nil
}

func (s *Service) projectExists(ctx context.Context, project string) error {
	var one int
	err := s.DB.QueryRow(ctx, `SELECT 1 FROM api_projects WHERE id = $1`, project).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return apierror.NotFound("no project %s", project)
	}
	return err
}

func sortedKeys[K cmp.Ordered, V any](m map[K]V) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
