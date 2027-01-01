// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

// Settle finishes the agents whose create, fork or delete was cut.
func (s *Service) Settle(ctx context.Context) error {
	due, err := registry.Due(ctx, s.DB, s.now())
	for _, id := range due {
		if err := s.settle(ctx, id); err != nil {
			s.Log.WarnContext(ctx, "an agent is unfinished", "agent_id", id, "error", err)
		}
	}
	return err
}

// settle brings an agent that is being made or deleted to its next state. The registry keeps the request that
// does it, which can be sent again: whoever asked sends it at once, and Settle for as long as it has no
// answer. What is refused is not made.
func (s *Service) settle(ctx context.Context, id string) error {
	a, err := registry.Get(ctx, s.DB, id, registry.Plain)
	if err != nil || a == nil {
		return err
	}
	switch want := a.Wanted.(type) {
	case *svcv1.CreateAgentRequest:
		_, err := s.Gateway.CreateAgent(ctx, want)
		if _, told := apierror.Of(err); !told && status.Code(err) == codes.NotFound {
			err = noTemplate(want.GetRelease().GetName(), want.GetRelease().GetVersion())
		}
		if err != nil && route.AsError(fromStatus(err, "", "")).Status < http.StatusInternalServerError {
			return s.release(ctx, a, err)
		}
		if err != nil {
			return err
		}
	case *svcv1.ForkAgentRequest:
		if _, err := s.Runtime.ForkAgent(ctx, want); err != nil {
			return s.forkFailed(ctx, a, want.GetSourceAgentId(), err)
		}
	case *svcv1.DeleteAgentRequest:
		return s.remove(ctx, a, want)
	default:
		return nil
	}
	if err := registry.Created(ctx, s.DB, id); err != nil {
		return err
	}
	return s.settle(ctx, id) // it may have been deleted meanwhile, when there was nothing to delete yet
}

func (s *Service) remove(ctx context.Context, a *registry.Agent, want *svcv1.DeleteAgentRequest) error {
	if _, err := s.Gateway.DeleteAgent(ctx, want); err != nil && status.Code(err) != codes.NotFound {
		return fromWrite(err, "agentId", "no agent "+a.ID)
	}
	if _, err := s.Runtime.DeleteSandbox(ctx, &svcv1.DeleteSandboxRequest{AgentId: a.ID}); err != nil {
		return fromStatus(err, "agentId", "no agent "+a.ID)
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if gone, err := registry.Gone(ctx, tx, a.ID, s.now()); err != nil || !gone {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM api_receipts WHERE scope = $1 AND status IS NOT NULL`, a.ProjectID+"/"+a.ID); err != nil {
			return fmt.Errorf("delete the receipts of %s: %w", a.ID, err)
		}
		return deleteSecrets(ctx, tx, a)
	})
}

func deleteSecrets(ctx context.Context, tx pgx.Tx, a *registry.Agent) error {
	if _, err := tx.Exec(ctx, `DELETE FROM api_things WHERE project_id = $1 AND agent_id = $2`, a.ProjectID, a.ID); err != nil {
		return fmt.Errorf("delete the secrets of %s: %w", a.ID, err)
	}
	return nil
}

// release gives up an agent that was refused, and returns the refusal.
func (s *Service) release(ctx context.Context, a *registry.Agent, refusal error) error {
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		released, err := registry.Release(ctx, tx, a.ID, a.CreatedEvent)
		if err != nil || !released {
			return err
		}
		return deleteSecrets(ctx, tx, a)
	}); err != nil {
		return err
	}
	return refusal
}

// forkFailed tells a fork that came to nothing from one that the runtime may still finish.
func (s *Service) forkFailed(ctx context.Context, a *registry.Agent, source string, err error) error {
	states, lost := s.Runtime.GetSandboxStates(ctx, &svcv1.GetSandboxStatesRequest{AgentIds: []string{a.ID}})
	_, there := states.GetStates()[a.ID]
	switch refusal := forkError(err, source); {
	case lost == nil && !there:
		return s.release(ctx, a, refusal)
	case lost == nil && statusReason(err) == "busy":
		return refusal
	}
	return fmt.Errorf("%w: %w",
		apierror.Unavailable("disconnected", "the fork of %s did not finish; retry with the same Idempotency-Key",
			source), err)
}

func forkError(err error, source string) error {
	switch reason := statusReason(err); {
	case reason == "busy":
		return apierror.Unavailable("busy", "the sandbox of %s is busy: %s", source, status.Convert(err).Message())
	case reason == "fork_ended":
		return apierror.Unavailable("disconnected", "the fork of %s ended before it was confirmed; retry", source)
	case status.Code(err) == codes.FailedPrecondition:
		return apierror.Conflict("sandbox_lost", "the sandbox of %s is lost", source)
	}
	return fromStatus(err, "agentId", "no agent "+source)
}
