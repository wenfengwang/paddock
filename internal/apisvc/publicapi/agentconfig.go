// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"cmp"
	"context"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func (s *Service) GetAgentConfig(ctx context.Context,
	in *publicv1.GetAgentConfigRequest) (*publicv1.ConfigLayers, error) {
	r, err := s.Gateway.GetAgentStates(ctx, &svcv1.GetAgentStatesRequest{AgentIds: []string{in.GetAgentId()},
		SkillFiles: true})
	if err != nil {
		return nil, err
	}
	st := r.GetStates()[in.GetAgentId()]
	if st == nil {
		return nil, apierror.NotFound("no agent %s", in.GetAgentId())
	}
	config := cmp.Or(st.GetConfig(), &corev1.Config{})
	return &publicv1.ConfigLayers{Agent: config, Merged: config}, nil
}

func (s *Service) UpdateAgentConfig(ctx context.Context,
	in *publicv1.UpdateAgentConfigRequest) (*publicv1.ConfigLayers, error) {
	c := route.Of(ctx)
	var out *publicv1.ConfigLayers
	err := c.Outside(ctx, func() error {
		_, err := s.Gateway.UpdateAgentConfig(ctx, &svcv1.UpdateAgentConfigRequest{AgentId: in.GetAgentId(),
			EventId: c.NewID("evt"), Patch: in.GetBody(), ResetSessions: in.GetResetSessions(),
			Requester: requester(c.Actor)})
		if err != nil {
			return fromWrite(err, "body", "no agent "+in.GetAgentId())
		}
		out, err = s.GetAgentConfig(ctx, &publicv1.GetAgentConfigRequest{AgentId: in.GetAgentId()})
		return err
	})
	return out, err
}
