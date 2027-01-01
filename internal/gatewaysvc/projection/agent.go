// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Agent is what is kept of an agent beside its log: what follows from its events and, from Paused on, what no event records.
type Agent struct {
	ID             string
	Deleted        bool
	Metadata       *structpb.Struct
	SleptSeq       int64
	ActivityAt     time.Time
	InboxAt        time.Time
	WokeForInboxAt time.Time
	LostEvent      string
	RebootEvent    string
	RebootReason   string

	Paused        bool
	WorkAt        time.Time
	BoundReboot   string
	BoundInstance string
	StagedWake    []byte
	LastWake      string
	IdleSleep     int32
	OwnIdleSleep  *int32
	ForkingOp     string
}

const selectAgents = `SELECT agent_id, deleted, metadata, slept_seq, activity_at, inbox_at, woke_for_inbox_at, lost_event, reboot_event, reboot_reason,
  delivery_paused, work_at, bound_reboot, bound_instance, staged_wake, last_wake, coalesce(own_idle_sleep, idle_sleep, 0), own_idle_sleep, forking_op
FROM gw_agent_state JOIN gw_agent_lifecycle USING (agent_id) WHERE agent_id = ANY($1)`

func ReadAgents(ctx context.Context, q Querier, ids []string) ([]*Agent, error) {
	rows, err := q.Query(ctx, selectAgents, ids)
	if err == nil {
		var list []*Agent
		if list, err = pgx.CollectRows(rows, pgx.RowToAddrOfStructByPos[Agent]); err == nil {
			return list, nil
		}
	}
	return nil, fmt.Errorf("projection: read agents: %w", err)
}

// ReadAgent reads an agent, which may be deleted, or nil when there is none.
func ReadAgent(ctx context.Context, q Querier, id string) (*Agent, error) {
	list, err := ReadAgents(ctx, q, []string{id})
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// Live says that there is an agent and that nobody has deleted it.
func (a *Agent) Live() bool { return a != nil && !a.Deleted }

// Staged is the event that the next daemon's Hello appends, nil for none.
func (a *Agent) Staged() (*corev1.Event, error) {
	if a.StagedWake == nil {
		return nil, nil
	}
	e := &corev1.Event{}
	if err := proto.Unmarshal(a.StagedWake, e); err != nil {
		return nil, fmt.Errorf("projection: decode the staged wake: %w", err)
	}
	return e, nil
}

// change writes what no event records of an agent, and says whether it was there to change.
func change(ctx context.Context, q Execer, sql string, args ...any) (bool, error) {
	tag, err := q.Exec(ctx, sql, args...)
	if err != nil {
		return false, fmt.Errorf("projection: change an agent: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func SetDeliveryPaused(ctx context.Context, q Execer, agentID string, paused bool) error {
	_, err := change(ctx, q, `UPDATE gw_agent_lifecycle SET delivery_paused = $2 WHERE agent_id = $1`, agentID, paused)
	return err
}

func RecordWork(ctx context.Context, q Execer, agentID string, at time.Time) error {
	_, err := change(ctx, q, `UPDATE gw_agent_lifecycle SET work_at = greatest(work_at, $2) WHERE agent_id = $1`, agentID, at)
	return err
}

func SetInstanceIdleSleep(ctx context.Context, q Execer, agentID string, seconds int32) error {
	_, err := change(ctx, q, `UPDATE gw_agent_lifecycle SET idle_sleep = $2 WHERE agent_id = $1`, agentID, seconds)
	return err
}

func SetOwnIdleSleep(ctx context.Context, q Execer, agentID string, seconds *int32) error {
	_, err := change(ctx, q, `UPDATE gw_agent_lifecycle SET own_idle_sleep = $2 WHERE agent_id = $1`, agentID, seconds)
	return err
}

func StageWake(ctx context.Context, q Execer, e *corev1.Event) (bool, error) {
	raw, err := proto.Marshal(e)
	if err != nil {
		return false, fmt.Errorf("projection: encode the staged wake: %w", err)
	}
	return change(ctx, q, `UPDATE gw_agent_lifecycle SET staged_wake = $2 WHERE agent_id = $1 AND last_wake <> $3`, e.AgentId, raw, e.Id)
}

func BindReboot(ctx context.Context, q Execer, agentID, eventID, instanceID string) error {
	_, err := change(ctx, q, `UPDATE gw_agent_lifecycle SET bound_reboot = $2, bound_instance = $3 WHERE agent_id = $1`, agentID, eventID, instanceID)
	return err
}

// Hello ends the pause and the staged wake, and binds the last reboot to the daemon that comes from it.
func (a *Agent) Hello(ctx context.Context, q Execer, staged *corev1.Event, instanceID string, rebooted bool) error {
	a.LastWake = cmp.Or(staged.GetId(), a.LastWake)
	if rebooted && a.BoundReboot != a.RebootEvent {
		a.BoundReboot, a.BoundInstance = a.RebootEvent, instanceID
	}
	_, err := change(ctx, q, `UPDATE gw_agent_lifecycle SET delivery_paused = false, staged_wake = NULL, last_wake = $2, bound_reboot = $3, bound_instance = $4
WHERE agent_id = $1`, a.ID, a.LastWake, a.BoundReboot, a.BoundInstance)
	return err
}

func HoldFork(ctx context.Context, q Execer, agentID, op string) (bool, error) {
	return change(ctx, q, `UPDATE gw_agent_lifecycle SET forking_op = $2 WHERE agent_id = $1 AND forking_op IN ('', $2)`, agentID, op)
}

func EndFork(ctx context.Context, q Execer, agentID, op string) (bool, error) {
	return change(ctx, q, `UPDATE gw_agent_lifecycle SET forking_op = '' WHERE agent_id = $1 AND forking_op = $2`, agentID, op)
}
