// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/apisvc/definition"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func (s *Service) namedVersion(ctx context.Context, project, ref string) (*storedVersion, error) {
	name, v, pinned := strings.Cut(ref, "@")
	version, err := strconv.ParseInt(v, 10, 64)
	if name == "" || pinned && (err != nil || version < 1) {
		return nil, apierror.Invalid("template", "want a template as name@N or name, got %q", ref)
	}
	return s.loadVersion(ctx, route.Of(ctx).Tx, project, name, version, withoutBundle)
}

type namedModel struct{ field, model string }

func (s *Service) checkModels(ctx context.Context, q registry.Querier, project, harness string, models ...namedModel) error {
	for _, m := range models {
		if m.model == "" {
			continue
		}
		problems, err := definition.Problems(ctx, q, s.DeploymentModels, project, harness, []string{m.model})
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			return apierror.Invalid(m.field, "%s", problems[0])
		}
	}
	return nil
}

func modelsOf(config *publicv1.LayerConfigInput, template *storedVersion) []namedModel {
	models := []namedModel{{"template", template.model}, {"template", template.smallModel}}
	if config.GetModel() != "" {
		models[0] = namedModel{"config.model", config.GetModel()}
	}
	if config.GetSmallModel() != "" {
		models[1] = namedModel{"config.smallModel", config.GetSmallModel()}
	}
	return models
}

func requester(a *corev1.Actor) *svcv1.Requester { return &svcv1.Requester{Actor: a} }

// agents are the agents as the API shows them, without those that the gateway does not have.
func (s *Service) agents(ctx context.Context, project string, list []*registry.Agent,
	holds bool) ([]*publicv1.Agent, error) {
	if len(list) == 0 {
		return nil, nil
	}
	ids := make([]string, len(list))
	for i, a := range list {
		ids[i] = a.ID
	}
	states, err := s.Gateway.GetAgentStates(ctx, &svcv1.GetAgentStatesRequest{AgentIds: ids, Holds: holds})
	if err != nil {
		return nil, err
	}
	sandboxes, err := s.Runtime.GetSandboxStates(ctx, &svcv1.GetSandboxStatesRequest{AgentIds: ids})
	if err != nil {
		return nil, err
	}
	providers, err := s.sandboxProviders(ctx, project)
	if err != nil {
		return nil, err
	}
	latest, err := s.latestVersions(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out []*publicv1.Agent
	for _, a := range list {
		st := states.GetStates()[a.ID]
		if st == nil {
			continue
		}
		name := cmp.Or(sandboxes.GetProviders()[a.ID], a.SandboxProvider)
		provider := providerOf(providers, name)
		view := &publicv1.Agent{Id: a.ID, ProjectId: project, Commit: st.GetCommit(), SelfEdit: st.GetSelfEdit(),
			Metadata: orEmpty(st.GetMetadata()), SandboxProvider: a.SandboxProvider,
			CreatedAt: corejson.FormatTime(a.CreatedAt), Sandbox: &publicv1.AgentSandbox{State: st.GetSandbox(),
				Provider: name, Scope: cmp.Or(provider.GetScope(), usage.ScopeProject), IdleSleepSeconds: idleSleep(provider)}}
		if st.OwnIdleSleepSeconds != nil {
			view.IdleSleepSeconds = proto.Int64(int64(st.GetOwnIdleSleepSeconds()))
			view.Sandbox.IdleSleepSeconds = view.GetIdleSleepSeconds()
		}
		if h := st.GetHolds(); h != nil {
			view.Sandbox.Holds = &publicv1.SandboxHoldList{Values: h.GetValues()}
		}
		if name := st.GetTemplateName(); name != "" {
			view.Template = &publicv1.TemplateRef{Name: name, Version: st.GetTemplateVersion(),
				Latest: max(latest[a.ID], st.GetTemplateVersion())}
		}
		out = append(out, view)
	}
	return out, nil
}

func orEmpty(m *structpb.Struct) *structpb.Struct {
	if m == nil {
		return &structpb.Struct{}
	}
	return m
}

func (s *Service) latestVersions(ctx context.Context, agents []string) (map[string]int64, error) {
	rows, err := s.DB.Query(ctx, `SELECT a.id, max(v.version) FROM api_agent_registry a
JOIN api_template_versions v ON v.project_id = a.project_id AND v.name = a.template_name WHERE a.id = ANY($1) GROUP BY a.id`, agents)
	if err != nil {
		return nil, fmt.Errorf("find the latest versions of the agents' templates: %w", err)
	}
	out := map[string]int64{}
	var id string
	var latest int64
	_, err = pgx.ForEachRow(rows, []any{&id, &latest}, func() error { out[id] = latest; return nil })
	return out, err
}

// Agent is an agent as the API shows it.
func (s *Service) Agent(ctx context.Context, id string) (*publicv1.Agent, error) {
	a, err := registry.Live(ctx, s.DB, id, registry.Plain)
	if err != nil {
		return nil, err
	}
	views, err := s.agents(ctx, a.ProjectID, []*registry.Agent{a}, true)
	if err != nil {
		return nil, err
	}
	if len(views) == 0 {
		return nil, apierror.NotFound("no agent %s", id)
	}
	return views[0], nil
}

func (s *Service) GetAgent(ctx context.Context, in *publicv1.GetAgentRequest) (*publicv1.Agent, error) {
	return s.Agent(ctx, in.GetAgentId())
}

func (s *Service) ListAgents(ctx context.Context, in *publicv1.ListAgentsRequest) (*publicv1.AgentPage, error) {
	after, err := route.After(in.GetCursor(), route.Newest)
	if err != nil {
		return nil, err
	}
	limit := int(in.GetLimit())
	var found []*publicv1.Agent
	for more := true; more && len(found) <= limit; {
		list, err := registry.List(ctx, s.DB, in.GetProjectId(), after, limit+1)
		if err != nil {
			return nil, err
		}
		views, err := s.agents(ctx, in.GetProjectId(), list, false)
		if err != nil {
			return nil, err
		}
		found = append(found, views...)
		if more = len(list) > limit; more {
			after = paging.TimeID{T: list[limit].CreatedAt, I: list[limit].ID}
		}
	}
	data, next := paging.Trim(found, limit, func(a *publicv1.Agent) paging.TimeID {
		at, _ := time.Parse(time.RFC3339Nano, a.GetCreatedAt())
		return paging.TimeID{T: at, I: a.GetId()}
	})
	return &publicv1.AgentPage{Data: data, NextCursor: next}, nil
}

// claim puts a new agent into the registry, with the request that makes it.
func (s *Service) claim(ctx context.Context, a registry.Agent, provider *string) error {
	tx := route.Of(ctx).Tx
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM api_projects WHERE id = $1 FOR KEY SHARE`, a.ProjectID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return apierror.NotFound("the project no longer exists")
	}
	if err != nil {
		return fmt.Errorf("lock project: %w", err)
	}
	if a.SandboxProvider, err = s.agentSandboxProvider(ctx, tx, a.ProjectID, a.ID, provider); err != nil {
		return err
	}
	claimed, err := registry.Claim(ctx, tx, a)
	if err == nil && !claimed {
		err = apierror.Conflict("agent_id_exists", "the agent id %s is used already", a.ID)
	}
	return err
}

// begun tells a request that made the agent's row and was cut before it had its answer.
func begun(ctx context.Context, id string) (bool, error) {
	c := route.Of(ctx)
	a, err := registry.Get(ctx, c.Tx, id, registry.Plain)
	return a != nil && a.CreatedEvent == c.NewID("evt") && a.ProjectID == c.Project, err
}

func (s *Service) CreateAgent(ctx context.Context, in *publicv1.CreateAgentProjectRequest) (*publicv1.Agent, error) {
	c, b := route.Of(ctx), in.GetBody()
	id, field := c.NewID("agt"), "config"
	if b.Id != nil {
		if id = b.GetId(); !ids.Valid("agt", id) {
			return nil, apierror.Invalid("id", "want agt_ and a ULID, got %q", id)
		}
	}
	if b.Template != nil && b.Config == nil {
		field = "template"
	}
	again, err := begun(ctx, id)
	if err == nil && !again {
		err = s.beginAgent(ctx, id, b)
	}
	if err != nil {
		return nil, err
	}
	var out *publicv1.Agent
	err = c.Outside(ctx, func() (err error) {
		if err = s.settle(ctx, id); err != nil {
			return fromWrite(err, field, "no agent "+id)
		}
		out, err = s.Agent(ctx, id)
		return err
	})
	return out, err
}

func (s *Service) beginAgent(ctx context.Context, id string, b *publicv1.CreateAgentRequest) error {
	c := route.Of(ctx)
	want := &svcv1.CreateAgentRequest{AgentId: id, ProjectId: c.Project, EventId: c.NewID("evt"),
		Requester: requester(c.Actor), Metadata: orEmpty(b.Metadata), SelfEdit: b.SelfEdit, Config: b.Config}
	if b.IdleSleepSeconds != nil {
		if err := checkIdleSleep("idleSleepSeconds", b.GetIdleSleepSeconds()); err != nil {
			return err
		}
		want.IdleSleepSeconds = proto.Int32(int32(b.GetIdleSleepSeconds()))
	}
	secrets, err := s.secretInputs(b.GetSecrets())
	if err != nil {
		return err
	}
	a := registry.Agent{ID: id, ProjectID: c.Project, CreatedEvent: want.GetEventId(), CreatedAt: s.now(), Wanted: want}
	template := &storedVersion{}
	if b.Template != nil {
		v, err := s.namedVersion(ctx, c.Project, b.GetTemplate())
		if err != nil {
			return err
		}
		if err := requireSecrets(v, secrets); err != nil {
			return err
		}
		template, a.Template, want.Release = v, &v.name, v.release()
	}
	if err := s.checkModels(ctx, c.Tx, c.Project, template.harness, modelsOf(b.Config, template)...); err != nil {
		return err
	}
	if err := s.claim(ctx, a, b.SandboxProvider); err != nil {
		return err
	}
	if err := s.checkBound(ctx, c.Tx, c.Project, id, "secrets", secrets); err != nil {
		return err
	}
	return s.putSecrets(ctx, c.Tx, c.Project, id, secrets)
}

func (s *Service) UpdateAgent(ctx context.Context, in *publicv1.UpdateAgentAgentRequest) (*publicv1.Agent, error) {
	c, id, b := route.Of(ctx), in.GetAgentId(), in.GetBody()
	if err := checkIdleSleep("idleSleepSeconds", b.GetIdleSleepSeconds()); err != nil {
		return nil, err
	}
	if slices.Contains(b.GetNulls(), "selfEdit") {
		return nil, apierror.Invalid("selfEdit", "want true or false")
	}
	if b.SandboxProvider != nil {
		provider, err := s.agentSandboxProvider(ctx, c.Tx, c.Project, id, b.SandboxProvider)
		if err != nil {
			return nil, err
		}
		if _, err := registry.Live(ctx, c.Tx, id, registry.ForUpdate); err != nil {
			return nil, err
		}
		if err := registry.SetSandboxProvider(ctx, c.Tx, id, provider); err != nil {
			return nil, err
		}
	}
	change := &svcv1.UpdateAgentRequest{AgentId: id, EventId: c.NewID("evt"), Requester: requester(c.Actor),
		SelfEdit: b.SelfEdit}
	if len(b.GetMetadata().GetFields()) > 0 {
		change.Metadata = b.GetMetadata()
	}
	if b.IdleSleepSeconds != nil {
		change.IdleSleep = &svcv1.OwnIdleSleep{Seconds: proto.Int32(int32(b.GetIdleSleepSeconds()))}
	} else if slices.Contains(b.GetNulls(), "idleSleepSeconds") {
		change.IdleSleep = &svcv1.OwnIdleSleep{}
	}
	if change.Metadata != nil || change.IdleSleep != nil || change.SelfEdit != nil {
		if _, err := s.Gateway.UpdateAgent(ctx, change); err != nil {
			return nil, fromWrite(err, "body", "no agent "+id)
		}
	}
	var out *publicv1.Agent
	err := c.Outside(ctx, func() (err error) {
		if b.SandboxProvider != nil {
			tell := &svcv1.UpdateAgentRequest{AgentId: id, EventId: ids.New("evt"), Requester: change.Requester}
			if _, err := s.Gateway.UpdateAgent(ctx, tell); err != nil {
				s.Log.WarnContext(ctx, "tell the gateway the agent changed", "agent_id", id, "error", err)
			}
		}
		out, err = s.Agent(ctx, id)
		return err
	})
	return out, err
}

func (s *Service) DeleteAgent(ctx context.Context, in *publicv1.DeleteAgentRequest) (*emptypb.Empty, error) {
	c, id := route.Of(ctx), in.GetAgentId()
	want := &svcv1.DeleteAgentRequest{AgentId: id, EventId: c.NewID("evt"), Requester: requester(c.Actor)}
	a, err := registry.Get(ctx, c.Tx, id, registry.ForUpdate)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, c.NotFound()
	}
	if a.State == registry.Deleted {
		if did, _ := a.Wanted.(*svcv1.DeleteAgentRequest); did.GetEventId() != want.GetEventId() {
			return nil, c.NotFound()
		}
		return &emptypb.Empty{}, nil
	}
	if err := registry.Delete(ctx, c.Tx, id, want, s.now()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, c.Outside(ctx, func() error { return s.settle(ctx, id) })
}

func (s *Service) RecreateSandbox(ctx context.Context, in *publicv1.RecreateSandboxRequest) (*emptypb.Empty, error) {
	c, id := route.Of(ctx), in.GetAgentId()
	return &emptypb.Empty{}, c.Outside(ctx, func() error {
		_, err := s.Runtime.RecreateSandbox(ctx, &svcv1.RecreateSandboxRequest{AgentId: id, EventId: c.NewID("evt"),
			Requester: requester(c.Actor)})
		if e := sandboxerr.RefusedOf(err); e != nil {
			return e
		}
		switch notLost := status.Code(err) == codes.FailedPrecondition; {
		case err == nil || notLost && c.Resumed:
			return nil
		case notLost:
			return apierror.Conflict("not_lost", "the sandbox is not lost")
		}
		return fromStatus(err, "agentId", "no agent "+id)
	})
}
