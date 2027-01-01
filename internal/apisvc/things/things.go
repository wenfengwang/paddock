// SPDX-License-Identifier: AGPL-3.0-only

// Package things keeps what a project holds, and what one of its agents holds.
// A thing is stored as the message with which the API answers for it, beside
// the one secret that it may have.
package things

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

// Kind is the things of one kind, each a T: those of an agent, if it names one.
type Kind[T proto.Message] struct{ Name, Agent string }

func (k Kind[T]) decode(doc []byte) (T, error) {
	var none T
	t := none.ProtoReflect().New().Interface().(T)
	return t, corejson.UnmarshalStored(doc, t)
}

// Get reads a thing and its secret.
func (k Kind[T]) Get(ctx context.Context, q registry.Querier, project, id string,
	mode registry.Mode) (T, []byte, error) {
	var none T
	var doc, sealed []byte
	err := q.QueryRow(ctx, `SELECT doc, sealed FROM api_things WHERE project_id = $1 AND kind = $2 AND agent_id = $3 AND id = $4`+string(mode), project, k.Name, k.Agent, id).Scan(&doc, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil, apierror.NotFound("no %s %s", k.Name, id)
	}
	if err != nil {
		return none, nil, fmt.Errorf("read the %s %s: %w", k.Name, id, err)
	}
	t, err := k.decode(doc)
	return t, sealed, err
}

// List reads the things after the one with the id after, and the secret of each: at most limit of them, or all for 0.
func (k Kind[T]) List(ctx context.Context, q registry.Querier, project, after string,
	limit int32) (list []T, sealed [][]byte, err error) {
	rows, err := q.Query(ctx, `SELECT doc, sealed FROM api_things WHERE project_id = $1 AND kind = $2 AND agent_id = $3 AND id > $4 ORDER BY id LIMIT nullif($5, 0)`, project, k.Name, k.Agent, after, limit)
	if err == nil {
		var doc, secret []byte
		_, err = pgx.ForEachRow(rows, []any{&doc, &secret}, func() error {
			t, err := k.decode(doc)
			list, sealed = append(list, t), append(sealed, secret)
			return err
		})
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list the %ss: %w", k.Name, err)
	}
	return list, sealed, nil
}

const uniqueViolation = "23505"

func (k Kind[T]) write(ctx context.Context, q registry.Querier, query, project, id string, t T, sealed []byte) error {
	doc, err := corejson.Marshal(t)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, query, project, k.Name, k.Agent, id, doc, sealed)
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == uniqueViolation {
		return apierror.Conflict("name_exists", "the project already has a %s of that name", k.Name)
	}
	if err != nil {
		return fmt.Errorf("store the %s %s: %w", k.Name, id, err)
	}
	return nil
}

const add = `INSERT INTO api_things (project_id, kind, agent_id, id, doc, sealed) VALUES ($1, $2, $3, $4, $5, $6)`

func (k Kind[T]) Add(ctx context.Context, q registry.Querier, project, id string, t T, sealed []byte) error {
	return k.write(ctx, q, add, project, id, t, sealed)
}

// Put adds a thing, or replaces the one with the id.
func (k Kind[T]) Put(ctx context.Context, q registry.Querier, project, id string, t T, sealed []byte) error {
	return k.write(ctx, q, add+` ON CONFLICT (project_id, kind, agent_id, id) DO UPDATE SET doc = EXCLUDED.doc, sealed = EXCLUDED.sealed`, project, id, t, sealed)
}

func (k Kind[T]) Replace(ctx context.Context, q registry.Querier, project, id string, t T, sealed []byte) error {
	return k.write(ctx, q, `UPDATE api_things SET doc = $5, sealed = $6 WHERE project_id = $1 AND kind = $2 AND agent_id = $3 AND id = $4`, project, id, t, sealed)
}

func (k Kind[T]) Delete(ctx context.Context, q registry.Querier, project, id string) error {
	if _, err := q.Exec(ctx, `DELETE FROM api_things WHERE project_id = $1 AND kind = $2 AND agent_id = $3 AND id = $4`, project, k.Name, k.Agent, id); err != nil {
		return fmt.Errorf("delete the %s %s: %w", k.Name, id, err)
	}
	return nil
}
