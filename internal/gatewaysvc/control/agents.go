// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type CreateAgent struct {
	AgentID         string
	ProjectID       string
	EventID         string
	TemplateVersion *int64
	Metadata        *structpb.Struct
	Requester       Requester
	IdleSleep       *int32
	// Commit makes the first commit, and appends its events.
	Commit func(tx *eventstore.Tx) error
}

func CheckCreateAgent(r CreateAgent) error {
	if !ids.Valid("agt", r.AgentID) {
		return apierror.Invalid("agent_id", "want an agt_ id, got %q", r.AgentID)
	}
	if err := checkEvent(&corev1.Event{Id: r.EventID, Actor: r.Requester.Actor}); err != nil {
		return err
	}
	if err := CheckMetadata("metadata", r.Metadata); err != nil {
		return err
	}
	return checkIdleSleep(r.IdleSleep)
}

func (s *Service) CreateAgent(ctx context.Context, r CreateAgent) (int64, error) {
	if r.Metadata == nil {
		r.Metadata = &structpb.Struct{}
	}
	if err := CheckCreateAgent(r); err != nil {
		return 0, err
	}
	ev := &corev1.Event{Id: r.EventID, Actor: r.Requester.Actor,
		Data: &corev1.EventData{Data: &corev1.EventData_AgentLifecycleCreated{
			AgentLifecycleCreated: &corev1.AgentLifecycleCreatedData{TemplateVersion: r.TemplateVersion,
				Metadata: r.Metadata}}}}
	err := s.Change(ctx, r.AgentID, func(tx *eventstore.Tx) error {
		if known, err := tx.Repeated(ctx, ev); err != nil || known {
			return err
		}
		if err := tx.Append(ctx, ev); err != nil {
			return err
		}
		if r.ProjectID != "" {
			if err := projection.SetAgentProject(ctx, tx, r.AgentID, r.ProjectID); err != nil {
				return err
			}
		}
		if r.IdleSleep != nil {
			if err := projection.SetOwnIdleSleep(ctx, tx, r.AgentID, r.IdleSleep); err != nil {
				return err
			}
		}
		if r.Commit == nil {
			return nil
		}
		return r.Commit(tx)
	})
	return ev.Seq, err
}

// CreatedBy answers the offset of an agent's agent.lifecycle.created when it
// has the given id, and 0 when the agent does not exist or another event
// created it.
func (s *Service) CreatedBy(ctx context.Context, agentID, eventID string) (int64, error) {
	var seq int64
	err := s.Pool.QueryRow(ctx, `SELECT seq FROM gw_agent_state JOIN gw_events USING (agent_id) WHERE agent_id = $1 AND seq = 1 AND id = $2`,
		agentID, eventID).Scan(&seq)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("control: read agent %s: %w", agentID, err)
	}
	return seq, nil
}

func checkIdleSleep(seconds *int32) error {
	if seconds != nil && *seconds < 0 {
		return apierror.Invalid("idleSleepSeconds", "%d is negative", *seconds)
	}
	return nil
}

func (s *Service) DeleteAgent(ctx context.Context, agentID, eventID string, r Requester) (int64, error) {
	ev := &corev1.Event{Id: eventID, Actor: r.Actor,
		Data: &corev1.EventData{Data: &corev1.EventData_AgentLifecycleDeleted{
			AgentLifecycleDeleted: &corev1.AgentLifecycleDeletedData{}}}}
	return s.append(ctx, agentID, ev, func(tx *eventstore.Tx) error { return tx.Append(ctx, ev) })
}

func (s *Service) PurgeAgent(ctx context.Context, agentID string) error {
	err := s.Store.Log(agentID).Delete(ctx, func(tx *eventstore.Tx) error {
		a, err := projection.ReadAgent(ctx, tx, agentID)
		switch {
		case err != nil:
			return err
		case a == nil:
			return ErrNotFound
		case !a.Deleted:
			return ErrNotDeleted
		}
		for _, purge := range slices.Concat([]Purge{projection.Purge, directory.Purge,
			link.Purge}, s.Purge) {
			if err := purge(ctx, tx, agentID); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, eventstore.ErrPending) {
		err = ErrNotDeleted
	}
	if err != nil {
		return fmt.Errorf("control: purge agent %s: %w", agentID, err)
	}
	return nil
}

// UpdateAgent changes what the request gives, all of it or nothing, and has whoever watches the agent look at it again.
func (s *Service) UpdateAgent(ctx context.Context, r *svcv1.UpdateAgentRequest) error {
	id, own, metadata := r.GetAgentId(), r.GetIdleSleep(), r.GetMetadata().GetFields()
	if own == nil {
		own = &svcv1.OwnIdleSleep{}
	}
	err := checkIdleSleep(own.Seconds)
	if err == nil && r.Metadata != nil {
		err = checkChanges(metadata)
	}
	if err != nil {
		return err
	}
	ev := &corev1.Event{Id: r.GetEventId(), Actor: r.GetRequester().GetActor()}
	_, err = s.append(ctx, id, ev, func(tx *eventstore.Tx) error {
		tx.Tell(eventstore.AgentTopic(id))
		if r.IdleSleep != nil {
			if err := projection.SetOwnIdleSleep(ctx, tx, id, own.Seconds); err != nil {
				return err
			}
		}
		if r.SelfEdit != nil {
			if err := directory.SetSelfEdit(ctx, tx, id, r.GetSelfEdit()); err != nil {
				return err
			}
		}
		if r.Metadata == nil {
			return nil
		}
		a, err := readAgent(ctx, tx, id)
		if err != nil {
			return err
		}
		out, err := metadataChanges(a.metadata, metadata)
		if err != nil || len(out) == 0 {
			return err
		}
		ev.Data = &corev1.EventData{Data: &corev1.EventData_AgentMetadataUpdated{AgentMetadataUpdated: &corev1.AgentMetadataUpdatedData{Changes: out}}}
		return tx.Append(ctx, ev)
	})
	return err
}
