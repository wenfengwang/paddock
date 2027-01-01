// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/sandboxproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
	"github.com/wenfengwang/paddock/internal/sandboxkind"
)

const deployedFresh = 30 * time.Second

type deployedProviders struct {
	list []*publicv1.SandboxProvider
	at   time.Time
}

// deployed are the providers of the deployment's file, as they were at most half a minute ago.
func (s *Service) deployed(ctx context.Context) ([]*publicv1.SandboxProvider, error) {
	now := s.Now()
	if had := s.lastDeployed.Load(); had != nil && now.Sub(had.at) < deployedFresh {
		return had.list, nil
	}
	resp, err := s.Runtime.GetDeploymentInstances(ctx, &svcv1.GetDeploymentInstancesRequest{})
	if err != nil {
		return nil, err
	}
	var list []*publicv1.SandboxProvider
	for _, d := range resp.GetInstances() {
		p := &publicv1.SandboxProvider{Id: d.GetName(), Name: d.GetName(), Kind: d.GetKind(), Scope: usage.ScopeDeployment,
			Default: d.GetDefault()}
		fill(configOf(p, p.Kind), d.ProtoReflect())
		list = append(list, p)
	}
	s.lastDeployed.Store(&deployedProviders{list, now})
	return list, nil
}

// sandboxProviders are those that an agent of the project can have: the deployment's, then the project's own, the
// newest first.
func (s *Service) sandboxProviders(ctx context.Context, project string) ([]*publicv1.SandboxProvider, error) {
	list, err := s.deployed(ctx)
	if err != nil {
		return nil, err
	}
	own, sealed, err := sandboxproviders.Providers.List(ctx, s.DB, project, "", 0)
	list = slices.Clip(list)
	for i, p := range slices.Backward(own) {
		if err == nil {
			_, err = s.openConfig(project, p, sealed[i])
		}
		list = append(list, p)
	}
	return list, err
}

func providerOf(list []*publicv1.SandboxProvider, id string) *publicv1.SandboxProvider {
	if i := slices.IndexFunc(list, func(p *publicv1.SandboxProvider) bool { return p.Id == id }); i >= 0 {
		return list[i]
	}
	return nil
}

// idleSleep is how long a sandbox of the provider idles before it sleeps, unless its agent says otherwise.
func idleSleep(p *publicv1.SandboxProvider) int64 {
	return cmp.Or(p.GetE2B().GetIdleSleepSeconds(), p.GetInstabox().GetIdleSleepSeconds(),
		p.GetSsh().GetIdleSleepSeconds(), p.GetLocal().GetIdleSleepSeconds())
}

// ownProvider reads a provider of the project, and its configuration with the secrets.
func (s *Service) ownProvider(ctx context.Context, q registry.Querier, project, id string,
	mode registry.Mode) (*publicv1.SandboxProvider, protoreflect.Message, error) {
	p, sealed, err := sandboxproviders.Providers.Get(ctx, q, project, id, mode)
	if err != nil {
		return nil, nil, err
	}
	config, err := s.openConfig(project, p, sealed)
	return p, config, err
}

// openConfig reads the configuration of a stored provider, and shows it in the provider.
func (s *Service) openConfig(project string, p *publicv1.SandboxProvider, sealed []byte) (protoreflect.Message, error) {
	config := configOf(&publicv1.CreateSandboxProviderRequest{}, p.Kind)
	raw, err := sandboxproviders.Open(s.SecretKey, project, p.Id, sealed)
	if err == nil {
		err = corejson.UnmarshalStored([]byte(raw), config.Interface())
	}
	if err != nil {
		return nil, fmt.Errorf("read the configuration of %s: %w", p.Id, err)
	}
	show(p, config)
	return config, nil
}

// show puts a configuration into the provider, without its secrets and with the idle sleep that applies.
func show(p *publicv1.SandboxProvider, config protoreflect.Message) {
	out, idle := configOf(p, p.Kind), int64(sandboxkind.DefaultIdleSleepSeconds(p.Kind))
	out.Set(out.Descriptor().Fields().ByName("idle_sleep_seconds"), protoreflect.ValueOfInt64(idle))
	fill(out, config)
}

type writeProvider func(ctx context.Context, q registry.Querier, project, id string, p *publicv1.SandboxProvider,
	sealed []byte) error

// storeProvider stores a provider, with what its configuration says only in the sealed part.
func (s *Service) storeProvider(ctx context.Context, write writeProvider, project string, p *publicv1.SandboxProvider,
	config protoreflect.Message) error {
	raw, err := corejson.Marshal(config.Interface())
	if err != nil {
		return err
	}
	sealed, err := sandboxproviders.Seal(s.SecretKey, project, p.Id, string(raw))
	if err != nil {
		return err
	}
	proto.Reset(configOf(p, p.Kind).Interface())
	err = write(ctx, route.Of(ctx).Tx, project, p.Id, p, sealed)
	show(p, config)
	return err
}

// tryConfig has the runtime ask the provider with a configuration.
func (s *Service) tryConfig(ctx context.Context, kind string, config protoreflect.Message) error {
	raw, err := corejson.Marshal(config.Interface())
	if err != nil {
		return err
	}
	return route.Of(ctx).Outside(ctx, func() error {
		_, err := s.Runtime.CheckSandboxProvider(ctx, &svcv1.CheckSandboxProviderRequest{Kind: kind, Config: string(raw)})
		if status.Code(err) == codes.FailedPrecondition {
			return apierror.Unavailable("provider_unreachable", "%s", status.Convert(err).Message())
		}
		return fromStatus(err, "config", "")
	})
}

func providerInUse(agentID string) *apierror.Error {
	e := apierror.Conflict("sandbox_provider_in_use", "agent %s uses the sandbox provider", agentID)
	e.Details.AgentId = &agentID
	return e
}

func orphanOnMachine(o *svcv1.ProviderSandbox) *apierror.Error {
	state := "its delete is in progress"
	if o.DeleteError != nil {
		state = "its last delete failed: " + o.GetDeleteError()
	}
	e := apierror.Conflict("sandbox_provider_in_use", "the sandbox of the deleted agent %s is still on the machine, and %s. "+
		"To free the machine, fix the sandbox provider's configuration so that the sandbox can be deleted, or delete the sandbox provider",
		o.GetAgentId(), state)
	e.Details.AgentId = new(o.GetAgentId())
	e.Transient = true
	return e
}

func (s *Service) checkProviderUnused(ctx context.Context, q registry.Querier, id, except string, orphans bool) error {
	agent, err := registry.Naming(ctx, q, id, except)
	if err != nil {
		return err
	}
	if agent != "" {
		return providerInUse(agent)
	}
	resp, err := s.Runtime.GetProviderSandboxes(ctx, &svcv1.GetProviderSandboxesRequest{SandboxProviders: []string{id}})
	if err != nil {
		return err
	}
	for _, sb := range resp.GetSandboxes() {
		switch {
		case sb.GetAgentId() == except:
		case !sb.GetDeleting():
			return providerInUse(sb.GetAgentId())
		case orphans:
			return orphanOnMachine(sb)
		}
	}
	return nil
}

func (s *Service) withOrphans(ctx context.Context, providers ...*publicv1.SandboxProvider) error {
	var own []string
	for _, p := range providers {
		if p.Scope == usage.ScopeProject {
			own = append(own, p.Id)
		}
	}
	if own == nil {
		return nil
	}
	resp, err := s.Runtime.GetProviderSandboxes(ctx, &svcv1.GetProviderSandboxesRequest{SandboxProviders: own})
	for _, sb := range resp.GetSandboxes() {
		if sb.GetDeleting() {
			p := providerOf(providers, sb.GetSandboxProvider())
			p.Orphans = append(p.Orphans, &publicv1.SandboxOrphan{AgentId: sb.GetAgentId(), LastError: sb.DeleteError})
		}
	}
	return err
}

// agentSandboxProvider finds the provider that an agent names, or else the deployment's default one. One of the
// project's own is held until the transaction ends.
func (s *Service) agentSandboxProvider(ctx context.Context, tx pgx.Tx, project, agent string, name *string) (string, error) {
	list, err := s.deployed(ctx)
	if err != nil {
		return "", err
	}
	if name == nil {
		if i := slices.IndexFunc(list, (*publicv1.SandboxProvider).GetDefault); i >= 0 {
			return list[i].Id, nil
		}
		return "", apierror.Invalid("sandboxProvider", "the deployment has no default sandbox provider: name one in sandboxProvider")
	}
	if providerOf(list, *name) != nil {
		return *name, nil
	}
	p, _, err := sandboxproviders.Providers.Get(ctx, tx, project, *name, registry.ForUpdate)
	var missing *apierror.Error
	if errors.As(err, &missing) {
		return "", apierror.Invalid("sandboxProvider", "the deployment and the project have no sandbox provider %q", *name)
	}
	if err == nil && p.Kind == "ssh" {
		err = s.checkProviderUnused(ctx, tx, *name, agent, true)
	}
	return *name, err
}

func (s *Service) ListSandboxProviders(ctx context.Context, in *publicv1.ListSandboxProvidersRequest) (*publicv1.SandboxProviderPage, error) {
	list, err := s.sandboxProviders(ctx, in.GetProjectId())
	if err == nil {
		err = s.withOrphans(ctx, list...)
	}
	return &publicv1.SandboxProviderPage{Data: list}, err
}

func (s *Service) GetSandboxProvider(ctx context.Context, in *publicv1.GetSandboxProviderRequest) (*publicv1.SandboxProvider, error) {
	list, err := s.deployed(ctx)
	if err != nil {
		return nil, err
	}
	if p := providerOf(list, in.GetId()); p != nil {
		return p, nil
	}
	p, _, err := s.ownProvider(ctx, s.DB, in.GetProjectId(), in.GetId(), registry.Plain)
	if err != nil {
		return nil, err
	}
	return p, s.withOrphans(ctx, p)
}

func (s *Service) CreateSandboxProvider(ctx context.Context, in *publicv1.CreateSandboxProviderProjectRequest) (*publicv1.SandboxProvider, error) {
	b := in.GetBody()
	if err := checkName("name", b.GetName()); err != nil {
		return nil, err
	}
	if b.GetConfig() == nil {
		return nil, apierror.Invalid("config", "config is the configuration of an e2b, instabox or ssh instance")
	}
	config := configOf(b, b.GetKind())
	if err := checkConfig(config.Interface()); err != nil {
		return nil, err
	}
	p := &publicv1.SandboxProvider{Id: route.Of(ctx).NewID("sbp"), Name: b.GetName(), Kind: b.GetKind(), Scope: usage.ScopeProject,
		CreatedAt: proto.String(corejson.FormatTime(s.now()))}
	if err := s.tryConfig(ctx, p.Kind, config); err != nil {
		return nil, err
	}
	return p, s.storeProvider(ctx, sandboxproviders.Providers.Add, in.GetProjectId(), p, config)
}

// projectsOwn refuses a change of a provider of the deployment.
func (s *Service) projectsOwn(ctx context.Context, id string) error {
	list, err := s.deployed(ctx)
	if err == nil && providerOf(list, id) != nil {
		err = apierror.Forbidden("the sandbox provider %s is the deployment's; it changes only in the deployment's file", id)
	}
	return err
}

func (s *Service) UpdateSandboxProvider(ctx context.Context, in *publicv1.UpdateSandboxProviderProjectRequest) (*publicv1.SandboxProvider, error) {
	project, id, b := in.GetProjectId(), in.GetId(), in.GetBody()
	if b.Name != nil {
		if err := checkName("name", b.GetName()); err != nil {
			return nil, err
		}
	}
	load := func(mode registry.Mode) (p *publicv1.SandboxProvider, config protoreflect.Message, changed bool, err error) {
		p, config, err = s.ownProvider(ctx, route.Of(ctx).Tx, project, id, mode)
		if err == nil && p.Kind != b.GetKind() {
			err = apierror.Invalid("kind", "kind is the instance's, %s, which never changes", p.Kind)
		}
		if err != nil {
			return nil, nil, false, err
		}
		change := configOf(b, p.Kind)
		if changed = proto.Size(change.Interface()) > 0; !changed {
			return p, config, false, nil
		}
		fill(config, change)
		for _, name := range change.Interface().(interface{ GetNulls() []string }).GetNulls() {
			config.Clear(config.Descriptor().Fields().ByJSONName(name))
		}
		return p, config, true, checkConfig(config.Interface())
	}
	p, tried, changed, err := load(registry.Plain)
	if err == nil && changed {
		err = s.tryConfig(ctx, p.Kind, tried)
	}
	if err != nil {
		return nil, err
	}
	p, config, _, err := load(registry.ForUpdate)
	if err != nil {
		return nil, err
	}
	if changed && !proto.Equal(config.Interface(), tried.Interface()) {
		return nil, apierror.InProgress("the configuration of sandbox provider %s changed while it was checked; try again", id)
	}
	if b.Name != nil {
		p.Name = b.GetName()
	}
	err = s.storeProvider(ctx, sandboxproviders.Providers.Replace, project, p, config)
	if err == nil && changed {
		err = s.sandboxProviderChanged(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	return p, s.withOrphans(ctx, p)
}

// sandboxProviderChanged has the runtime read the provider again, which waits for the end of this transaction.
func (s *Service) sandboxProviderChanged(ctx context.Context, id string) error {
	_, err := s.Runtime.SandboxProviderChanged(ctx, &svcv1.SandboxProviderChangedRequest{SandboxProvider: id})
	return fromStatus(err, "id", "no sandbox provider "+id)
}

func (s *Service) DeleteSandboxProvider(ctx context.Context, in *publicv1.DeleteSandboxProviderRequest) (*emptypb.Empty, error) {
	tx, project, id := route.Of(ctx).Tx, in.GetProjectId(), in.GetId()
	if _, _, err := sandboxproviders.Providers.Get(ctx, tx, project, id, registry.ForUpdate); err != nil {
		return nil, err
	}
	if err := s.checkProviderUnused(ctx, tx, id, "", false); err != nil {
		return nil, err
	}
	if err := s.sandboxProviderChanged(ctx, id); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, sandboxproviders.Providers.Delete(ctx, tx, project, id)
}
