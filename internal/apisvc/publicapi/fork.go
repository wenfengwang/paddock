// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func (s *Service) ForkAgent(ctx context.Context, in *publicv1.ForkAgentRequest) (*publicv1.Agent, error) {
	c, source := route.Of(ctx), in.GetAgentId()
	if err := s.rules.Ask(ctx, c, authz.AgentsWrite, c.Project, ""); err != nil {
		return nil, err
	}
	id, created := c.NewID("agt"), c.NewID("evt")
	again, err := begun(ctx, id)
	if err == nil && !again {
		var src *registry.Agent
		if src, err = registry.Live(ctx, c.Tx, source, registry.Plain); err != nil {
			return nil, err
		}
		provider := in.GetBody().SandboxProvider
		if provider == nil {
			provider = &src.SandboxProvider
		}
		if err = s.claim(ctx, registry.Agent{ID: id, ProjectID: c.Project, Template: src.Template,
			CreatedEvent: created, CreatedAt: s.now(), Wanted: &svcv1.ForkAgentRequest{SourceAgentId: source,
				AgentId: id, ClaimToken: created, StopEventId: c.NewID("evt")}},
			provider); err == nil {
			var secrets []Secret
			if secrets, err = s.Secrets(ctx, c.Tx, c.Project, source); err == nil {
				err = s.putSecrets(ctx, c.Tx, c.Project, id, secrets)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	var out *publicv1.Agent
	err = c.Outside(ctx, func() (err error) {
		if err = s.settle(ctx, id); err == nil {
			out, err = s.Agent(ctx, id)
		}
		return err
	})
	return out, err
}
