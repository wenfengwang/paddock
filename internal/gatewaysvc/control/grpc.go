// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/status"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// Commits is what the internal API needs of the agent's directory.
type Commits interface {
	CreateAgent(ctx context.Context, r *svcv1.CreateAgentRequest) (*svcv1.CreateAgentResponse, error)
	UpdateAgentConfig(ctx context.Context, r *svcv1.UpdateAgentConfigRequest) (*svcv1.UpdateAgentConfigResponse, error)
}

func (s *Service) Register(g grpc.ServiceRegistrar, commits Commits) {
	svcv1.RegisterGatewayServer(g, gatewayServer{Commits: commits, s: s})
}

type (
	elsewhere struct {
		svcv1.UnimplementedGatewayServer
	}
	gatewayServer struct {
		elsewhere
		Commits
		s *Service
	}
)

func (g gatewayServer) DeleteAgent(ctx context.Context,
	r *svcv1.DeleteAgentRequest) (*svcv1.DeleteAgentResponse, error) {
	seq, err := g.s.DeleteAgent(ctx, r.GetAgentId(), r.GetEventId(), Requester{Actor: r.GetRequester().GetActor()})
	return &svcv1.DeleteAgentResponse{Seq: seq}, err
}

func (g gatewayServer) UpdateAgent(ctx context.Context,
	r *svcv1.UpdateAgentRequest) (*svcv1.UpdateAgentResponse, error) {
	return &svcv1.UpdateAgentResponse{}, g.s.UpdateAgent(ctx, r)
}

func (g gatewayServer) FindSession(ctx context.Context,
	r *svcv1.FindSessionRequest) (*svcv1.FindSessionResponse, error) {
	rec, err := projection.ReadSession(ctx, g.s.Pool, r.GetSessionId())
	if err != nil || rec == nil {
		return &svcv1.FindSessionResponse{}, err
	}
	return &svcv1.FindSessionResponse{AgentId: rec.AgentID}, nil
}

func (g gatewayServer) GetAgentStates(ctx context.Context,
	r *svcv1.GetAgentStatesRequest) (*svcv1.GetAgentStatesResponse, error) {
	out := &svcv1.GetAgentStatesResponse{States: map[string]*svcv1.AgentState{}}
	var found []string
	var lives map[string]*directory.LiveVersion
	snapshot := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, g.s.Pool, snapshot, func(tx pgx.Tx) error {
		agents, err := projection.ReadAgents(ctx, tx, r.GetAgentIds())
		if err != nil {
			return err
		}
		for _, a := range agents {
			if a.Live() {
				found = append(found, a.ID)
				out.States[a.ID] = &svcv1.AgentState{Metadata: a.Metadata, OwnIdleSleepSeconds: a.OwnIdleSleep}
			}
		}
		lives, err = directory.Lives(ctx, tx, found)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("control: read agents: %w", err)
	}
	if len(found) == 0 {
		return out, nil
	}
	sandboxes, err := g.s.Facts.SandboxStates(ctx, found)
	if err != nil {
		return nil, err
	}
	for id, st := range out.States {
		live := lives[id]
		if live == nil {
			return nil, fmt.Errorf("control: agent %s has no live version", id)
		}
		v, d := live.Version, live.Version.Definition
		st.Commit, st.TemplateVersion, st.TemplateName, st.SelfEdit = v.CommitID, v.TemplateVersion, live.TemplateName, live.SelfEdit
		st.Config, st.Harness, st.Sandbox = d.Config, d.Harness, sandboxes[id]
		if r.GetHolds() && st.Sandbox == status.Awake {
			st.Holds = g.s.Facts.Holds(ctx, id)
		}
		if r.GetSkillFiles() {
			if st.Config, err = directory.Config(ctx, g.s.Pool, v); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
