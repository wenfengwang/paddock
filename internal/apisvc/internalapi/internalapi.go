// SPDX-License-Identifier: AGPL-3.0-only

package internalapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/apisvc/definition"
	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/publicapi"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/sandboxproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

// Service is what the other services ask of the api. Part of it is what the public API answers.
type Service struct {
	svcv1.UnimplementedApiServer
	*publicapi.Service
}

// asPublic keeps for an error without a code what it is on a route of the api.
func asPublic[T any](answer T, err error) (T, error) {
	if _, coded := status.FromError(err); !coded {
		err = fmt.Errorf("%w: %w", apierror.Internal(), err)
	}
	return answer, err
}

func (s *Service) Authorize(ctx context.Context, r *svcv1.AuthorizeRequest) (*svcv1.AuthorizeResponse, error) {
	return asPublic(s.Service.Authorize(ctx, r))
}

func (s *Service) GetAgent(ctx context.Context, r *svcv1.GetAgentRequest) (*publicv1.Agent, error) {
	return asPublic(s.Agent(ctx, r.GetAgentId()))
}

func (s *Service) agent(ctx context.Context, id string) (*registry.Agent, error) {
	a, err := registry.Get(ctx, s.DB, id, registry.Plain)
	if err == nil && (a == nil || a.State == registry.Deleted) {
		err = status.Errorf(codes.NotFound, "no agent %s", id)
	}
	return a, err
}

const maxReasonRunes = 500

func (s *Service) AllowUse(ctx context.Context, r *svcv1.AllowUseRequest) (*svcv1.AllowUseResponse, error) {
	action := authz.Action(r.GetAction())
	if action != authz.ModelsUse && action != authz.SandboxesRun {
		return nil, status.Errorf(codes.InvalidArgument, "want %s or %s, got %q", authz.ModelsUse, authz.SandboxesRun, action)
	}
	a, err := s.agent(ctx, r.GetAgentId())
	if err != nil {
		return nil, err
	}
	ok, reason, err := s.Plugin.Allow(ctx, authz.Request{Action: action, Project: a.ProjectID, Agent: a.ID, Details: r.GetDetails()})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", apierror.AuthorizationUnavailable(), err)
	}
	if ok {
		return &svcv1.AllowUseResponse{Allowed: true}, nil
	}
	if r := []rune(strings.TrimSpace(reason)); len(r) > maxReasonRunes {
		reason = string(r[:maxReasonRunes])
	}
	return &svcv1.AllowUseResponse{Reason: strings.TrimSpace(reason)}, nil
}

func (s *Service) GetSandboxSecrets(ctx context.Context, r *svcv1.GetSandboxSecretsRequest) (*svcv1.GetSandboxSecretsResponse, error) {
	a, err := s.agent(ctx, r.GetAgentId())
	if err != nil {
		return nil, err
	}
	all, err := s.Secrets(ctx, s.DB, a.ProjectID, a.ID)
	out := &svcv1.GetSandboxSecretsResponse{}
	for _, x := range all {
		sec := &svcv1.SandboxSecret{Name: x.GetName(), Value: x.Value}
		for _, h := range x.GetHosts().GetValues() {
			host := secretenv.SecretHost{Host: h.GetHost(), Header: h.GetHeader(), Auth: h.GetAuth(), Username: h.GetUsername()}
			sec.Hosts = append(sec.Hosts, &svcv1.SecretHost{Host: host.Host, Header: host.HeaderName(), Auth: host.AuthKind(), Username: host.Username})
		}
		out.Secrets = append(out.Secrets, sec)
	}
	return out, err
}

func modelInfo(m modelcatalog.Metadata, kind, inbound string) *linkv1.ModelInfo {
	return &linkv1.ModelInfo{Protocol: modelcatalog.PiProtocol(kind), Efforts: m.ConfigEfforts(), Fast: slices.Contains(m.Speeds, "fast") && modelcatalog.KindProtocol(kind) == inbound,
		ContextWindow: m.ContextWindow, MaxInputTokens: m.MaxInputTokens, MaxOutputTokens: m.NonStreamingOutputLimit()}
}

func (s *Service) GetModelEndpoint(ctx context.Context, r *svcv1.GetModelEndpointRequest) (*svcv1.GetModelEndpointResponse, error) {
	a, err := s.agent(ctx, r.GetAgentId())
	if err != nil {
		return nil, err
	}
	providers, _, err := modelproviders.Providers.List(ctx, s.DB, a.ProjectID, "", 0)
	if err != nil {
		return nil, err
	}
	out := map[string]*linkv1.ModelEndpoint{}
	for _, harness := range []string{"claude-code", "codex", "pi", "native"} {
		out[harness] = &linkv1.ModelEndpoint{Models: map[string]*linkv1.ModelInfo{}}
	}
	out["pi"].ProviderProtocols = map[string]string{}
	add := func(kind, name, id string) {
		m, _ := s.DeploymentModels.Lookup(id)
		out["claude-code"].Models[name] = modelInfo(m, kind, "anthropic")
		out["codex"].Models[name] = modelInfo(m, kind, "openai")
		out["pi"].Models[name] = modelInfo(m, kind, modelcatalog.PiProtocol(kind))
		out["native"].Models[name] = modelInfo(m, kind, "")
		for _, ep := range out {
			ep.ProviderModels = append(ep.ProviderModels, name)
		}
	}
	for _, p := range s.DeploymentModels.Providers() {
		for _, id := range p.Models {
			add(p.Kind, id, id)
		}
	}
	for _, p := range providers {
		out["pi"].ProviderProtocols[p.GetName()] = modelcatalog.PiProtocol(p.GetKind())
		for _, m := range p.GetModels() {
			add(p.GetKind(), modelproviders.Qualified(p.GetName(), m.GetId()), m.GetId())
		}
	}
	return &svcv1.GetModelEndpointResponse{ModelEndpoints: out}, nil
}

const ofTemplate = ` FROM api_agent_registry a JOIN api_template_versions v ON v.project_id = a.project_id AND v.name = a.template_name
WHERE a.id = $1 AND a.state <> 'deleted' `

var chunkSize = 1 << 20

func (s *Service) GetTemplateBundle(r *svcv1.GetTemplateBundleRequest, stream grpc.ServerStreamingServer[svcv1.TemplateBundleChunk]) error {
	var bundle []byte
	err := s.DB.QueryRow(stream.Context(), `SELECT v.bundle`+ofTemplate+`AND v.digest = $2`, r.GetAgentId(), r.GetDigest()).Scan(&bundle)
	if errors.Is(err, pgx.ErrNoRows) {
		return status.Errorf(codes.NotFound, "no bundle %s of agent %s", r.GetDigest(), r.GetAgentId())
	}
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(bundle, chunkSize) {
		if err := stream.Send(&svcv1.TemplateBundleChunk{Data: chunk}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) GetLatestTemplate(ctx context.Context, r *svcv1.GetLatestTemplateRequest) (*svcv1.TemplateRelease, error) {
	out := &svcv1.TemplateRelease{}
	var at time.Time
	err := s.DB.QueryRow(ctx, `SELECT v.name, v.version, v.digest, coalesce(v.message, ''), v.created_at`+ofTemplate+`ORDER BY v.version DESC LIMIT 1`, r.GetAgentId()).
		Scan(&out.Name, &out.Version, &out.Digest, &out.Message, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		err = status.Errorf(codes.NotFound, "no template of agent %s", r.GetAgentId())
	}
	out.CreatedAt = corejson.FormatTime(at)
	return out, err
}

func (s *Service) CheckDefinition(ctx context.Context, r *svcv1.CheckDefinitionRequest) (*svcv1.CheckDefinitionResponse, error) {
	a, err := s.agent(ctx, r.GetAgentId())
	if err != nil {
		return nil, err
	}
	out := &svcv1.CheckDefinitionResponse{}
	if out.Problems, err = definition.Problems(ctx, s.DB, s.DeploymentModels, a.ProjectID, r.GetModels()); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `SELECT name FROM unnest($3::text[]) WITH ORDINALITY AS asked (name, n)
WHERE NOT EXISTS (SELECT 1 FROM api_things WHERE project_id = $1 AND kind = 'secret' AND agent_id = $2 AND id = asked.name)
GROUP BY name ORDER BY min(n)`, a.ProjectID, a.ID, r.GetSecrets())
	if err == nil {
		out.UnsetSecrets, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	return out, err
}

func (s *Service) GetAgentUsage(ctx context.Context, r *svcv1.GetAgentUsageRequest) (*linkv1.AgentUsage, error) {
	a, err := s.agent(ctx, r.GetAgentId())
	if err != nil {
		return nil, err
	}
	y, m, d := s.Now().UTC().Date()
	since := func(day int) (*corev1.Usage, error) {
		from := time.Date(y, m, day, 0, 0, 0, 0, time.UTC)
		total, err := usage.Read(ctx, s.DB, usage.Query{Project: a.ProjectID, Agents: []string{a.ID}, From: &from})
		if err != nil {
			return nil, err
		}
		return total[0].GetUsage(), nil
	}
	out := &linkv1.AgentUsage{}
	if out.Today, err = since(d); err == nil {
		out.Month, err = since(1)
	}
	return out, err
}

func (s *Service) RecordSandboxRun(ctx context.Context, r *svcv1.RecordSandboxRunRequest) (*svcv1.RecordSandboxRunResponse, error) {
	if r.GetAgentId() == "" || r.GetProvider() == "" || !r.GetStartedAt().IsValid() || !r.GetEndedAt().IsValid() {
		return nil, status.Error(codes.InvalidArgument, "a sandbox run needs its agent, provider, start and end")
	}
	if !usage.ValidScope(r.GetScope()) {
		return nil, status.Errorf(codes.InvalidArgument, "a sandbox run's scope is deployment or project, not %q", r.GetScope())
	}
	a, err := registry.Get(ctx, s.DB, r.GetAgentId(), registry.Plain)
	if err == nil && a == nil {
		return nil, status.Errorf(codes.NotFound, "no agent %s", r.GetAgentId())
	}
	if err == nil {
		err = (&usage.Store{DB: s.DB, Now: s.Now}).RecordSandboxRun(ctx, usage.SandboxRun{Project: a.ProjectID, Agent: a.ID, Provider: r.GetProvider(), Scope: r.GetScope(),
			StartedAt: r.GetStartedAt().AsTime(), EndedAt: r.GetEndedAt().AsTime(), VCPUs: r.GetVcpus(), MemoryGiB: r.GetMemoryGib()})
	}
	return &svcv1.RecordSandboxRunResponse{}, err
}

func (s *Service) GetAgentSandboxSpec(ctx context.Context, r *svcv1.GetAgentSandboxSpecRequest) (*svcv1.GetAgentSandboxSpecResponse, error) {
	a, err := s.agent(ctx, r.GetAgentId())
	if err != nil {
		return nil, err
	}
	return &svcv1.GetAgentSandboxSpecResponse{ProjectId: a.ProjectID, SandboxProvider: a.SandboxProvider}, nil
}

func (s *Service) GetSandboxProvider(ctx context.Context, r *svcv1.GetSandboxProviderRequest) (*svcv1.GetSandboxProviderResponse, error) {
	kind, config, err := sandboxproviders.Share(ctx, s.DB, s.SecretKey, r.GetId())
	if err == nil && kind == "" {
		err = status.Errorf(codes.NotFound, "no sandbox provider %s", r.GetId())
	}
	return &svcv1.GetSandboxProviderResponse{Kind: kind, Config: config}, err
}
