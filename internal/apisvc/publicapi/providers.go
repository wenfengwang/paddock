// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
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

func providerBaseURL(given string) (string, error) {
	base, err := checkHTTPSURL("baseUrl", given)
	if err == nil && strings.HasSuffix(base, "/v1") {
		err = apierror.Invalid("baseUrl", "baseUrl is the provider's origin URL, without the API's /v1, which paddock adds")
	}
	return base, err
}

func checkProtocols(protocols []string) error {
	if len(protocols) == 0 {
		return apierror.Invalid("protocols", "name at least one protocol that the provider serves")
	}
	for i, p := range protocols {
		if p != vendors.Anthropic && p != vendors.OpenAI {
			return apierror.Invalid("protocols", "a protocol is %s or %s", vendors.Anthropic, vendors.OpenAI)
		}
		if slices.Contains(protocols[:i], p) {
			return apierror.Invalid("protocols", "protocol %s appears more than once", p)
		}
	}
	return nil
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
	if change.Protocols != nil {
		if err := checkProtocols(change.GetProtocols().GetValues()); err != nil {
			return nil, err
		}
		p.Protocols = change.GetProtocols().GetValues()
	}
	if change.BaseUrl != nil {
		base, err := providerBaseURL(change.GetBaseUrl())
		if err != nil {
			return nil, err
		}
		p.BaseUrl = &base
	}
	if p.BaseUrl == nil && len(p.GetProtocols()) > 1 {
		return nil, apierror.Invalid("baseUrl", "baseUrl is required with more than one protocol: no official address serves both")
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

// tryProvider tries each protocol of a provider at its address. With list it
// also asks for the models that the provider has.
func (s *Service) tryProvider(ctx context.Context, project string, p *publicv1.ModelProvider, sealed []byte,
	testModel *string, list bool) (results []vendors.Result, listed []string, err error) {
	vendor, err := vendors.Opened(s.SecretKey, project, p, sealed)
	if err != nil {
		return nil, nil, err
	}
	model := ""
	switch {
	case testModel != nil && !providerModelRE.MatchString(*testModel):
		return nil, nil, apierror.Invalid("testModel", "testModel must match %s", providerModelRE)
	case testModel != nil:
		model = *testModel
	case len(vendor.Models) > 0:
		model = vendor.Models[0]
	default:
		return nil, nil, apierror.Invalid("testModel", "the provider is tried with a short conversation; name its model in testModel or models")
	}
	err = route.Of(ctx).Outside(ctx, func() error {
		var listing sync.WaitGroup
		if list {
			listing.Go(func() { listed = vendors.Listed(ctx, s.ProviderHTTP, vendor) })
		}
		results = vendors.Try(ctx, s.ProviderHTTP, vendor, model)
		listing.Wait()
		return nil
	})
	for _, r := range results {
		if r.Fault != nil && r.Fault.Cause != nil {
			s.Log.WarnContext(ctx, "a trial could not reach the model provider", "request_id",
				route.Of(ctx).RequestID, "protocol", r.Protocol, "error", r.Fault.Cause)
		}
	}
	return results, listed, err
}

func faults(results []vendors.Result) string {
	var said []string
	for _, r := range results {
		if r.Fault != nil {
			said = append(said, r.String())
		}
	}
	return strings.Join(said, "; ")
}

// refusal names the field that the developer most likely has to change.
func refusal(results []vendors.Result, baseURL string) error {
	said := faults(results)
	if said == "" {
		return nil
	}
	field := "testModel"
	if baseURL != "" {
		field = "protocols"
	}
	for _, r := range results {
		switch f := r.Fault; {
		case f == nil:
		case f.Status == http.StatusUnauthorized || f.Status == http.StatusForbidden:
			return apierror.Invalid("apiKey", "the provider rejected the key: %s", said)
		case baseURL == "" && (f.Status == 0 || f.Status == http.StatusTooManyRequests || f.Status/100 == 5):
			return apierror.Unavailable("provider_unreachable", "the provider could not be tried: %s", said)
		case f.Status == 0:
			field = "baseUrl"
		}
	}
	return apierror.Invalid(field, "the provider does not work: %s", said)
}

func modelIDs(p *publicv1.ModelProvider) (out []string) {
	for _, m := range p.GetModels() {
		out = append(out, modelproviders.Qualified(p.GetName(), m.GetId()))
	}
	return out
}

// checkModelsUnused refuses while a template or an agent names one of the
// gone models, or one of the kept ones for one of the lost harnesses.
func (s *Service) checkModelsUnused(ctx context.Context, tx pgx.Tx, project string, gone, kept, lost []string) error {
	if len(gone) == 0 && (len(kept) == 0 || len(lost) == 0) {
		return nil
	}
	var who, model string
	err := tx.QueryRow(ctx, `SELECT name || '@' || version, m FROM api_template_versions, unnest(ARRAY[model, small_model]) AS m
WHERE project_id = $1 AND (m = ANY($2) OR m = ANY($3) AND harness = ANY($4)) ORDER BY name, version LIMIT 1`, project, gone, kept, lost).Scan(&who, &model)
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
			state := resp.GetStates()[id]
			c, loses := state.GetConfig(), slices.Contains(lost, state.GetHarness())
			for _, m := range []string{c.GetModel(), c.GetSmallModel()} {
				if m != "" && (slices.Contains(gone, m) || loses && slices.Contains(kept, m)) {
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
	p := &publicv1.ModelProvider{Name: b.GetName(), Status: "ok", StatusChangedAt: now,
		CreatedAt: now, UpdatedAt: now}
	sealed, err := s.configureProvider(project, p, nil, &publicv1.UpdateModelProviderRequest{
		Protocols: &publicv1.ProtocolList{Values: b.GetProtocols()}, BaseUrl: b.BaseUrl, ApiKey: &b.ApiKey, Models: &corev1.StringList{Values: b.GetModels()}})
	if err != nil {
		return nil, err
	}
	results, _, err := s.tryProvider(ctx, project, p, sealed, b.TestModel, false)
	if err == nil {
		err = refusal(results, p.GetBaseUrl())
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
	tried := change.ApiKey != nil || p.GetBaseUrl() != before.GetBaseUrl() || !slices.Equal(p.GetProtocols(), before.GetProtocols())
	if tried {
		results, _, err := s.tryProvider(ctx, project, p, sealed, change.TestModel, false)
		if err == nil {
			err = refusal(results, p.GetBaseUrl())
		}
		if err != nil {
			return nil, err
		}
	}
	if p, sealed, before, err = load(registry.ForUpdate); err != nil {
		return nil, err
	}
	left, runs := modelIDs(p), modelcatalog.Harnesses(p.GetProtocols())
	gone := slices.DeleteFunc(modelIDs(before), func(id string) bool { return slices.Contains(left, id) })
	lost := slices.DeleteFunc(modelcatalog.Harnesses(before.GetProtocols()), func(h string) bool { return slices.Contains(runs, h) })
	if err := s.checkModelsUnused(ctx, c.Tx, project, gone, left, lost); err != nil {
		return nil, err
	}
	p.UpdatedAt = corejson.FormatTime(s.now())
	if tried {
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
	if err := s.checkModelsUnused(ctx, tx, in.GetProjectId(), modelIDs(p), nil, nil); err != nil {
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
	results, listed, err := s.tryProvider(ctx, project, p, sealed, in.GetBody().TestModel, true)
	if err != nil {
		return nil, err
	}
	out, status := &publicv1.ProviderTest{}, "ok"
	for _, r := range results {
		test := &publicv1.ProtocolTest{Protocol: r.Protocol, Ok: r.Fault == nil}
		if r.Fault != nil {
			test.Error = proto.String(r.Fault.Step + ": " + r.Fault.Text)
		}
		out.Protocols = append(out.Protocols, test)
	}
	if listed != nil {
		out.Models = &corev1.StringList{Values: listed}
	}
	var lastError *string
	if said := faults(results); said != "" {
		status, lastError = "failing", proto.String(truncate(said, maxLastError))
	}
	out.Ok = status == "ok"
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

func (s *Service) modelResource(id, provider string, protocols []string, scope string) *publicv1.Model {
	out := &publicv1.Model{Name: id, Provider: provider, Scope: scope, Harnesses: modelcatalog.Harnesses(protocols)}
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
			all = append(all, s.modelResource(id, pr.Name, pr.Protocols, "deployment"))
		}
	}
	providers, _, err := modelproviders.Providers.List(ctx, s.DB, project, "", 0)
	if err != nil {
		return nil, err
	}
	for _, pr := range providers {
		for _, m := range pr.GetModels() {
			all = append(all, s.modelResource(m.GetId(), pr.GetName(), pr.GetProtocols(), "project"))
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
