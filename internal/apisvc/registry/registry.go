// SPDX-License-Identifier: AGPL-3.0-only

package registry

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
)

const (
	Creating = "creating"
	Active   = "active"
	Deleting = "deleting"
	Deleted  = "deleted"
)

// patience is how long an agent stays with the request that wants something of it before Due names it.
const patience = time.Minute

type Agent struct {
	ID              string
	ProjectID       string
	Template        *string
	SandboxProvider string
	CreatedEvent    string
	State           string
	CreatedAt       time.Time
	// Wanted is the request to another service that brings an agent that is creating or deleting to its next state. A
	// deleted agent keeps the one that deleted it.
	Wanted proto.Message
}

type Querier interface {
	QueryRow(ctx context.Context, query string, args ...any) pgx.Row
	Query(ctx context.Context, query string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error)
}

const columns = `id, project_id, template_name, sandbox_provider, created_event, state, created_at, wanted`

func scan(row pgx.CollectableRow) (*Agent, error) {
	var a Agent
	var wanted []byte
	if err := row.Scan(&a.ID, &a.ProjectID, &a.Template, &a.SandboxProvider, &a.CreatedEvent, &a.State, &a.CreatedAt, &wanted); err != nil {
		return nil, err
	}
	a.CreatedAt = a.CreatedAt.UTC()
	if wanted == nil {
		return &a, nil
	}
	var any anypb.Any
	err := proto.Unmarshal(wanted, &any)
	if err == nil {
		a.Wanted, err = any.UnmarshalNew()
	}
	return &a, err
}

func pack(wanted proto.Message) ([]byte, error) {
	any, err := anypb.New(wanted)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(any)
}

// write changes the row of an agent, and says whether there was one to change.
func write(ctx context.Context, q Querier, what, id, query string, args ...any) (bool, error) {
	tag, err := q.Exec(ctx, query, append([]any{id}, args...)...)
	if err != nil {
		return false, fmt.Errorf("registry: %s %s: %w", what, id, err)
	}
	return tag.RowsAffected() > 0, nil
}

// Claim takes the id for a new agent, unless another agent has it.
func Claim(ctx context.Context, q Querier, a Agent) (bool, error) {
	wanted, err := pack(a.Wanted)
	if err != nil {
		return false, err
	}
	return write(ctx, q, "claim", a.ID, `INSERT INTO api_agent_registry (id, project_id, template_name, sandbox_provider, created_event, state, created_at, wanted, due_at)
VALUES ($1, $2, $3, $4, $5, 'creating', $6, $7, $8) ON CONFLICT (id) DO NOTHING`,
		a.ProjectID, a.Template, a.SandboxProvider, a.CreatedEvent, a.CreatedAt, wanted, a.CreatedAt.Add(patience))
}

type Mode string

const (
	Plain     Mode = ""
	ForUpdate Mode = " FOR UPDATE"
)

func Get(ctx context.Context, q Querier, id string, mode Mode) (*Agent, error) {
	rows, err := q.Query(ctx, `SELECT `+columns+` FROM api_agent_registry WHERE id = $1`+string(mode), id)
	if err != nil {
		return nil, fmt.Errorf("registry: read %s: %w", id, err)
	}
	a, err := pgx.CollectExactlyOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("registry: read %s: %w", id, err)
	}
	return a, nil
}

// Live is an agent that is there for whoever asks for it.
func Live(ctx context.Context, q Querier, id string, mode Mode) (*Agent, error) {
	a, err := Get(ctx, q, id, mode)
	if err == nil && (a == nil || a.State != Active) {
		return nil, apierror.NotFound("no agent %s", id)
	}
	return a, err
}

// Delete asks for the end of an agent. One that is on its way out already keeps the first request.
func Delete(ctx context.Context, q Querier, id string, wanted proto.Message, now time.Time) error {
	packed, err := pack(wanted)
	if err != nil {
		return err
	}
	_, err = write(ctx, q, "delete", id, `UPDATE api_agent_registry SET state = 'deleting', wanted = $2, due_at = $3 WHERE id = $1 AND state IN ('creating', 'active')`,
		packed, now.Add(patience))
	return err
}

// Created ends the making of an agent, unless it is to be deleted by now.
func Created(ctx context.Context, q Querier, id string) error {
	_, err := write(ctx, q, "finish", id, `UPDATE api_agent_registry SET state = 'active', wanted = NULL, due_at = NULL WHERE id = $1 AND state = 'creating'`)
	return err
}

// Gone ends the deletion of an agent, once.
func Gone(ctx context.Context, q Querier, id string, now time.Time) (bool, error) {
	return write(ctx, q, "end", id, `UPDATE api_agent_registry SET state = 'deleted', deleted_at = $2, due_at = NULL WHERE id = $1 AND state = 'deleting'`, now)
}

func Release(ctx context.Context, q Querier, id, createdEvent string) (bool, error) {
	return write(ctx, q, "release", id, `DELETE FROM api_agent_registry WHERE id = $1 AND created_event = $2 AND state = 'creating'`, createdEvent)
}

// Due names the agents of which something is wanted for too long, each to one caller at a time.
func Due(ctx context.Context, q Querier, now time.Time) ([]string, error) {
	rows, err := q.Query(ctx, `UPDATE api_agent_registry SET due_at = $2 WHERE due_at <= $1 RETURNING id`, now, now.Add(patience))
	if err != nil {
		return nil, fmt.Errorf("registry: find unfinished agents: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func List(ctx context.Context, q Querier, project string, after paging.TimeID, limit int) ([]*Agent, error) {
	rows, err := q.Query(ctx, `SELECT `+columns+` FROM api_agent_registry WHERE project_id = $1 AND state = 'active' AND (created_at, id) < ($2, $3)
ORDER BY created_at DESC, id DESC LIMIT $4`, project, after.T, after.I, limit)
	if err != nil {
		return nil, fmt.Errorf("registry: list: %w", err)
	}
	return pgx.CollectRows(rows, scan)
}

func SetSandboxProvider(ctx context.Context, q Querier, id, provider string) error {
	_, err := write(ctx, q, "set the sandbox provider of", id, `UPDATE api_agent_registry SET sandbox_provider = $2 WHERE id = $1`, provider)
	return err
}

func Naming(ctx context.Context, q Querier, provider, except string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT id FROM api_agent_registry WHERE sandbox_provider = $1 AND id <> $2 AND state <> 'deleted' ORDER BY id LIMIT 1`,
		provider, except).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("registry: find an agent naming %s: %w", provider, err)
	}
	return id, nil
}
