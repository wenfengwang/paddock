// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	"github.com/wenfengwang/paddock/internal/platform/secretbox"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

const (
	minProviderKey    = 8
	maxProviderKey    = 1024
	maxProviderModels = 100
	maxLastError      = 500
)

var (
	providerNameRE  = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	providerModelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,94}$`)
)

func keyPreview(key string) string {
	if len(key) < 16 {
		return "…" + key[len(key)-4:]
	}
	return key[:4] + "…" + key[len(key)-4:]
}

func providerBaseURL(kind, given string) (string, error) {
	base, err := checkHTTPSURL("baseUrl", given)
	if err != nil {
		return "", err
	}
	version := "/v1"
	if kind == "gemini" && strings.HasSuffix(base, "/v1beta") {
		version = "/v1beta"
	}
	if strings.HasSuffix(base, version) {
		return "", apierror.Invalid("baseUrl",
			"baseUrl is the vendor's origin URL, without the API's %s, which paddock adds", version)
	}
	return base, nil
}

func checkProviderModels(models []string) error {
	if len(models) > maxProviderModels {
		return apierror.Invalid("models", "at most %d models", maxProviderModels)
	}
	for i, m := range models {
		if !providerModelRE.MatchString(m) {
			return apierror.Invalid("models", "model %q must match %s", m, providerModelRE)
		}
		if slices.Contains(models[:i], m) {
			return apierror.Invalid("models", "model %q appears more than once", m)
		}
	}
	return nil
}

// configureProvider applies a change to a provider, and returns its key as it is stored.
func (s *Service) configureProvider(project string, p *publicv1.ModelProvider, sealed []byte,
	change *publicv1.UpdateModelProviderRequest) ([]byte, error) {
	if change.BaseUrl != nil {
		base, err := providerBaseURL(p.GetKind(), change.GetBaseUrl())
		if err != nil {
			return nil, err
		}
		p.BaseUrl = &base
	}
	if change.Models != nil {
		if err := checkProviderModels(change.GetModels().GetValues()); err != nil {
			return nil, err
		}
		p.Models = []*publicv1.ProviderModel{}
		for _, id := range change.GetModels().GetValues() {
			p.Models = append(p.Models, &publicv1.ProviderModel{Id: id})
		}
	}
	if change.ApiKey == nil {
		return sealed, nil
	}
	if err := checkPrintableKey("apiKey", change.GetApiKey(), minProviderKey, maxProviderKey); err != nil {
		return nil, err
	}
	p.KeyPreview = keyPreview(change.GetApiKey())
	return secretbox.Seal(s.SecretKey, project+"/"+p.GetName(), change.GetApiKey())
}

// verifyProvider tries the provider's key at its address.
func (s *Service) verifyProvider(ctx context.Context, project string, p *publicv1.ModelProvider, sealed []byte,
	testModel *string) (ids []string, fault *vendors.Fault, err error) {
	model := ""
	if testModel != nil {
		if model = *testModel; !providerModelRE.MatchString(model) {
			return nil, nil, apierror.Invalid("testModel", "testModel must match %s", providerModelRE)
		}
	}
	vendor, err := vendors.Opened(s.SecretKey, project, p, sealed)
	if err != nil {
		return nil, nil, err
	}
	err = route.Of(ctx).Outside(ctx, func() error {
		ids, fault = vendors.Try(ctx, s.ProviderHTTP, vendor, model)
		return nil
	})
	if fault != nil && fault.Cause != nil {
		s.Log.WarnContext(ctx, "provider verification could not reach the provider", "request_id",
			route.Of(ctx).RequestID, "kind", p.GetKind(), "error", fault.Cause)
	}
	return ids, fault, err
}

func refusal(fault *vendors.Fault, baseURL string) error {
	switch {
	case fault == nil:
		return nil
	case fault.Key:
		return apierror.Invalid("apiKey", "the provider rejected the key: %s", fault.Text)
	case fault.Model || fault == vendors.NoModel:
		return apierror.Invalid("testModel", "%s", fault.Text)
	case baseURL != "":
		return apierror.Invalid("baseUrl", "the provider could not be verified at its baseUrl: %s", fault.Text)
	}
	return apierror.Unavailable("provider_unreachable", "the provider could not be reached to verify the key: %s",
		fault.Text)
}

func modelIDs(p *publicv1.ModelProvider) (out []string) {
	for _, m := range p.GetModels() {
		out = append(out, modelproviders.Qualified(p.GetName(), m.GetId()))
	}
	return out
}

func (s *Service) checkModelsUnused(ctx context.Context, tx pgx.Tx, project string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	var who, model string
	err := tx.QueryRow(ctx, `SELECT name || '@' || version, m FROM api_template_versions, unnest(ARRAY[model, small_model]) AS m
WHERE project_id = $1 AND m = ANY($2) ORDER BY name, version LIMIT 1`, project, names).Scan(&who, &model)
	if err == nil {
		e := apierror.Conflict("model_in_use", "model %s is in use by template %s", model, who)
		e.Details.Template = &who
		return e
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("find templates naming models: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT id FROM api_agent_registry WHERE project_id = $1 AND state <> $2 ORDER BY id`, project, registry.Deleted)
	if err != nil {
		return fmt.Errorf("list the project's agents: %w", err)
	}
	agents, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list the project's agents: %w", err)
	}
	for page := range slices.Chunk(agents, 100) {
		resp, err := s.Gateway.GetAgentStates(ctx, &svcv1.GetAgentStatesRequest{AgentIds: page})
		if err != nil {
			return err
		}
		for _, id := range page {
			c := resp.GetStates()[id].GetConfig()
			for _, m := range []string{c.GetModel(), c.GetSmallModel()} {
				if m != "" && slices.Contains(names, m) {
					e := apierror.Conflict("model_in_use", "model %s is in use by agent %s", m, id)
					e.Details.AgentId = &id
					return e
				}
			}
		}
	}
	return nil
}

func (s *Service) ListModelProviders(ctx context.Context,
	in *publicv1.ListModelProvidersRequest) (*publicv1.ModelProviderPage, error) {
	after, err := route.After(in.GetCursor(), paging.Key{})
	if err != nil {
		return nil, err
	}
	list, _, err := modelproviders.Providers.List(ctx, s.DB, in.GetProjectId(), after.K, in.GetLimit()+1)
	data, next := paging.Trim(list, int(in.GetLimit()),
		func(p *publicv1.ModelProvider) paging.Key { return paging.Key{K: p.GetName()} })
	return &publicv1.ModelProviderPage{Data: data, NextCursor: next}, err
}

func (s *Service) GetModelProvider(ctx context.Context,
	in *publicv1.GetModelProviderRequest) (*publicv1.ModelProvider, error) {
	p, _, err := modelproviders.Providers.Get(ctx, s.DB, in.GetProjectId(), in.GetName(), registry.Plain)
	return p, err
}

func (s *Service) CreateModelProvider(ctx context.Context,
	in *publicv1.CreateModelProviderProjectRequest) (*publicv1.ModelProvider, error) {
	c, project, b, now := route.Of(ctx), in.GetProjectId(), in.GetBody(), corejson.FormatTime(s.now())
	if !providerNameRE.MatchString(b.GetName()) {
		return nil, apierror.Invalid("name", "name must match %s", providerNameRE)
	}
	if _, _, err := modelproviders.Providers.Get(ctx, c.Tx, project, b.GetName(), registry.Plain); err == nil {
		return nil, apierror.Conflict("name_exists", "the project already has model provider %s", b.GetName())
	}
	p := &publicv1.ModelProvider{Name: b.GetName(), Kind: b.GetKind(), Status: "ok", StatusChangedAt: now,
		CreatedAt: now, UpdatedAt: now}
	sealed, err := s.configureProvider(project, p, nil, &publicv1.UpdateModelProviderRequest{BaseUrl: b.BaseUrl,
		ApiKey: &b.ApiKey, Models: &corev1.StringList{Values: b.GetModels()}})
	if err != nil {
		return nil, err
	}
	_, fault, err := s.verifyProvider(ctx, project, p, sealed, b.TestModel)
	if err == nil {
		err = refusal(fault, p.GetBaseUrl())
	}
	if err != nil {
		return nil, err
	}
	return p, modelproviders.Providers.Add(ctx, c.Tx, project, p.GetName(), p, sealed)
}

func (s *Service) UpdateModelProvider(ctx context.Context,
	in *publicv1.UpdateModelProviderProjectRequest) (*publicv1.ModelProvider, error) {
	c, project, change := route.Of(ctx), in.GetProjectId(), in.GetBody()
	load := func(mode registry.Mode) (p *publicv1.ModelProvider, sealed []byte, before *publicv1.ModelProvider,
		err error) {
		if p, sealed, err = modelproviders.Providers.Get(ctx, c.Tx, project, in.GetName(), mode); err == nil {
			before = proto.CloneOf(p)
			sealed, err = s.configureProvider(project, p, sealed, change)
		}
		return p, sealed, before, err
	}
	p, sealed, before, err := load(registry.Plain)
	if err != nil {
		return nil, err
	}
	verified := change.ApiKey != nil || p.GetBaseUrl() != before.GetBaseUrl()
	if verified {
		_, fault, err := s.verifyProvider(ctx, project, p, sealed, change.TestModel)
		if err == nil {
			err = refusal(fault, p.GetBaseUrl())
		}
		if err != nil {
			return nil, err
		}
	}
	if p, sealed, before, err = load(registry.ForUpdate); err != nil {
		return nil, err
	}
	left := modelIDs(p)
	if err := s.checkModelsUnused(ctx, c.Tx, project,
		slices.DeleteFunc(modelIDs(before), func(id string) bool { return slices.Contains(left, id) })); err != nil {
		return nil, err
	}
	p.UpdatedAt = corejson.FormatTime(s.now())
	if verified {
		setStatus(p, "ok", nil, p.GetUpdatedAt())
	}
	return p, modelproviders.Providers.Replace(ctx, c.Tx, project, p.GetName(), p, sealed)
}

func setStatus(p *publicv1.ModelProvider, status string, lastError *string, now string) {
	if p.Status != status {
		p.StatusChangedAt = now
	}
	p.Status, p.LastError = status, lastError
}

func (s *Service) DeleteModelProvider(ctx context.Context,
	in *publicv1.DeleteModelProviderRequest) (*emptypb.Empty, error) {
	tx := route.Of(ctx).Tx
	p, _, err := modelproviders.Providers.Get(ctx, tx, in.GetProjectId(), in.GetName(), registry.ForUpdate)
	if err != nil {
		return nil, err
	}
	if err := s.checkModelsUnused(ctx, tx, in.GetProjectId(), modelIDs(p)); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, modelproviders.Providers.Delete(ctx, tx, in.GetProjectId(), in.GetName())
}

func (s *Service) TestModelProvider(ctx context.Context,
	in *publicv1.TestModelProviderRequest) (*publicv1.ProviderTest, error) {
	c, project := route.Of(ctx), in.GetProjectId()
	p, sealed, err := modelproviders.Providers.Get(ctx, c.Tx, project, in.GetName(), registry.Plain)
	if err != nil {
		return nil, err
	}
	ids, fault, err := s.verifyProvider(ctx, project, p, sealed, in.GetBody().TestModel)
	if err == nil && fault == vendors.NoModel {
		err = refusal(fault, "")
	}
	if err != nil {
		return nil, err
	}
	out, status := &publicv1.ProviderTest{Ok: fault == nil}, "ok"
	if ids != nil {
		out.Models = &corev1.StringList{Values: ids}
	}
	var lastError *string
	if fault != nil {
		status, out.Error, lastError = "failing", &fault.Text, proto.String(truncate(fault.Text, maxLastError))
	}
	if fault != nil && fault.Model {
		return out, nil
	}
	if p, sealed, err = modelproviders.Providers.Get(ctx, c.Tx, project, in.GetName(), registry.ForUpdate); err != nil {
		return nil, err
	}
	setStatus(p, status, lastError, corejson.FormatTime(s.now()))
	return out, modelproviders.Providers.Replace(ctx, c.Tx, project, p.GetName(), p, sealed)
}

func truncate(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (s *Service) ListModels(ctx context.Context, in *publicv1.ListModelsRequest) (*publicv1.ModelPage, error) {
	return s.models(ctx, in.GetProjectId(), in.GetCursor(), in.GetLimit())
}

func (s *Service) ListAgentModels(ctx context.Context,
	in *publicv1.ListAgentModelsRequest) (*publicv1.ModelPage, error) {
	return s.models(ctx, route.Of(ctx).Project, in.GetCursor(), in.GetLimit())
}

func (s *Service) modelResource(id, provider, scope string) *publicv1.Model {
	out := &publicv1.Model{Name: id, Provider: provider, Scope: scope}
	if scope == "project" {
		out.Name = modelproviders.Qualified(provider, id)
	}
	m, _ := s.DeploymentModels.Lookup(id)
	if m.ContextWindow != 0 {
		out.ContextWindow = &m.ContextWindow
	}
	if m.MaxInputTokens != 0 {
		out.MaxInputTokens = &m.MaxInputTokens
	}
	if m.MaxOutputTokens != 0 {
		out.MaxOutputTokens = &m.MaxOutputTokens
	}
	if m.Efforts != nil {
		out.Efforts = &corev1.StringList{Values: m.Efforts}
	}
	if m.DefaultEffort != "" {
		out.DefaultEffort = &m.DefaultEffort
	}
	if m.Speeds != nil {
		out.Speeds = &corev1.StringList{Values: m.Speeds}
	}
	return out
}

func (s *Service) models(ctx context.Context, project string, cursor *publicv1.Cursor,
	limit int32) (*publicv1.ModelPage, error) {
	all := []*publicv1.Model{}
	for _, pr := range s.DeploymentModels.Providers() {
		for _, id := range pr.Models {
			all = append(all, s.modelResource(id, pr.Name, "deployment"))
		}
	}
	providers, _, err := modelproviders.Providers.List(ctx, s.DB, project, "", 0)
	if err != nil {
		return nil, err
	}
	for _, pr := range providers {
		for _, m := range pr.GetModels() {
			all = append(all, s.modelResource(m.GetId(), pr.GetName(), "project"))
		}
	}
	after, err := route.After(cursor, paging.Key{})
	if err != nil {
		return nil, err
	}
	start := slices.IndexFunc(all, func(m *publicv1.Model) bool { return m.GetName() == after.K }) + 1
	if start == 0 && cursor != nil {
		return nil, apierror.Invalid("cursor", "the cursor is not one this list gave")
	}
	data, next := paging.Trim(all[start:], int(limit),
		func(m *publicv1.Model) paging.Key { return paging.Key{K: m.GetName()} })
	return &publicv1.ModelPage{Data: data, NextCursor: next}, nil
}
