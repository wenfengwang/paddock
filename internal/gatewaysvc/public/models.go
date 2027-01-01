// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"cmp"
	"context"
	"errors"
	"slices"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

type namedModel struct{ field, name string }

// checkModels refuses a model that the harness cannot run. Only the api knows.
func (s *Server) checkModels(ctx context.Context, harness string, models ...namedModel) error {
	models = slices.DeleteFunc(models, func(m namedModel) bool { return m.name == "" })
	if len(models) == 0 {
		return nil
	}
	c := route.Of(ctx)
	check := func() error {
		for _, m := range models {
			answer, err := s.Api.CheckDefinition(ctx, &svcv1.CheckDefinitionRequest{AgentId: c.Agent, Harness: harness, Models: []string{m.name}})
			if err != nil {
				return err
			}
			if problems := answer.GetProblems(); len(problems) > 0 {
				return apierror.Invalid(m.field, "%s", problems[0])
			}
		}
		return nil
	}
	if c.Tx == nil {
		return check()
	}
	return c.Outside(ctx, check)
}

// checkNewSession checks the models that a new session names, and the agent's
// for a harness that is not the agent's. An external id that is in use creates
// nothing.
func (s *Server) checkNewSession(ctx context.Context, b *publicv1.CreateSessionRequest) error {
	c := route.Of(ctx)
	var q projection.Querier = s.Pool
	if c.Tx != nil {
		q = c.Tx
	}
	if b.ExternalId != nil {
		if id, err := projection.SessionByKey(ctx, q, c.Agent, b.GetExternalId()); err != nil || id != "" {
			return err
		}
	}
	live, err := directory.Live(ctx, q, c.Agent)
	if err != nil && !errors.Is(err, directory.ErrNotFound) {
		return err
	}
	own, agent := "", &corev1.Config{}
	if live != nil {
		own, agent = live.Definition.Harness, live.Definition.Config
	}
	harness := cmp.Or(b.GetHarness(), own)
	if !slices.Contains(control.Harnesses, harness) {
		return nil
	}
	named := func(field, asked, inherited string) namedModel {
		if asked != "" {
			return namedModel{"config." + field, asked}
		}
		if harness != own {
			return namedModel{"harness", inherited}
		}
		return namedModel{}
	}
	return s.checkModels(ctx, harness, named("model", b.GetConfig().GetModel(), agent.GetModel()),
		named("smallModel", b.GetConfig().GetSmallModel(), agent.GetSmallModel()))
}
