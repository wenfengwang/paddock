// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func CreateProject(ctx context.Context, q registry.Querier, name string) (string, error) {
	p, err := insertProject(ctx, q, ids.New("prj"), name, time.Now().UTC().Truncate(time.Millisecond))
	return p.GetId(), err
}

const projectColumns = `id, name, created_at, updated_at`

func scanProject(row pgx.CollectableRow) (*publicv1.Project, error) {
	var p publicv1.Project
	var created, updated time.Time
	err := row.Scan(&p.Id, &p.Name, &created, &updated)
	p.CreatedAt, p.UpdatedAt = corejson.FormatTime(created), corejson.FormatTime(updated)
	return &p, err
}

func project(ctx context.Context, q registry.Querier, id, query string, args ...any) (*publicv1.Project, error) {
	rows, err := q.Query(ctx, query, append([]any{id}, args...)...)
	if err != nil {
		return nil, err
	}
	p, err := pgx.CollectExactlyOneRow(rows, scanProject)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apierror.NotFound("no project %s", id)
	}
	if err != nil {
		return nil, fmt.Errorf("project %s: %w", id, err)
	}
	return p, nil
}

func insertProject(ctx context.Context, q registry.Querier, id, name string, now time.Time) (*publicv1.Project, error) {
	return project(ctx, q, id, `INSERT INTO api_projects (id, name, created_at, updated_at) VALUES ($1, $2, $3, $3) RETURNING `+projectColumns, name, now)
}

func (s *Service) CreateProject(ctx context.Context, in *publicv1.CreateProjectRequest) (*publicv1.Project, error) {
	if err := checkName("name", in.GetName()); err != nil {
		return nil, err
	}
	c := route.Of(ctx)
	return insertProject(ctx, c.Tx, c.Project, in.GetName(), s.now())
}

func (s *Service) reachable(ctx context.Context) (authz.Projects, error) {
	reach, err := s.Plugin.Projects(ctx, route.Of(ctx).Identity)
	if err != nil {
		return authz.Projects{}, fmt.Errorf("%w: %w", apierror.AuthorizationUnavailable(), err)
	}
	if reach.IDs == nil {
		reach.IDs = []string{}
	}
	return reach, nil
}

func (s *Service) ListProjects(ctx context.Context, in *publicv1.ListProjectsRequest) (*publicv1.ProjectPage, error) {
	reach, err := s.reachable(ctx)
	if err != nil {
		return nil, err
	}
	after, err := route.After(in.GetCursor(), route.Newest)
	if err != nil {
		return nil, err
	}
	at := func(p *publicv1.Project) paging.TimeID {
		created, _ := corejson.ParseTime(p.GetCreatedAt())
		return paging.TimeID{T: created, I: p.GetId()}
	}
	projects, next, err := route.Page(ctx, s.DB, in.GetLimit(), scanProject, at, `SELECT `+projectColumns+` FROM api_projects
WHERE ($1 OR id = ANY($2)) AND (created_at, id) < ($3, $4) ORDER BY created_at DESC, id DESC LIMIT $5`, reach.All, reach.IDs, after.T, after.I)
	return &publicv1.ProjectPage{Data: projects, NextCursor: next}, err
}

func (s *Service) GetProject(ctx context.Context, in *publicv1.GetProjectRequest) (*publicv1.Project, error) {
	reach, err := s.reachable(ctx)
	if err != nil {
		return nil, err
	}
	if !reach.All && !slices.Contains(reach.IDs, in.GetProjectId()) {
		return nil, apierror.Forbidden("the credential does not reach project %s", in.GetProjectId())
	}
	return project(ctx, s.DB, in.GetProjectId(), `SELECT `+projectColumns+` FROM api_projects WHERE id = $1`)
}

func (s *Service) UpdateProject(ctx context.Context,
	in *publicv1.UpdateProjectProjectRequest) (*publicv1.Project, error) {
	name := in.GetBody().GetName()
	if err := checkName("name", name); err != nil {
		return nil, err
	}
	return project(ctx, route.Of(ctx).Tx, in.GetProjectId(), `UPDATE api_projects SET name = $2, updated_at = $3 WHERE id = $1 RETURNING `+projectColumns, name, s.now())
}

const projectContents = `SELECT kind FROM (VALUES
  (1, 'agents', EXISTS (SELECT 1 FROM api_agent_registry WHERE project_id = $1 AND state <> 'deleted')),
  (2, 'templates', EXISTS (SELECT 1 FROM api_template_versions WHERE project_id = $1)),
  (3, 'modelProviders', EXISTS (SELECT 1 FROM api_things WHERE project_id = $1 AND kind = 'model provider')),
  (4, 'sandboxProviders', EXISTS (SELECT 1 FROM api_things WHERE project_id = $1 AND kind = 'sandbox provider'))) AS held (n, kind, here)
WHERE here ORDER BY n`

func (s *Service) DeleteProject(ctx context.Context, in *publicv1.DeleteProjectRequest) (*emptypb.Empty, error) {
	tx, id := route.Of(ctx).Tx, in.GetProjectId()
	if _, err := project(ctx, tx, id, `SELECT `+projectColumns+` FROM api_projects WHERE id = $1 FOR UPDATE`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, projectContents, id)
	if err != nil {
		return nil, fmt.Errorf("look into project %s: %w", id, err)
	}
	contents, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("look into project %s: %w", id, err)
	}
	if len(contents) > 0 {
		e := apierror.Conflict("project_not_empty", "project %s holds %s; delete them first", id,
			strings.Join(contents, ", "))
		e.Details.Contents = contents
		return nil, e
	}
	for _, q := range []string{
		`DELETE FROM api_things WHERE project_id = $1`,
		`DELETE FROM api_template_numbers WHERE project_id = $1`,
		`DELETE FROM api_receipts WHERE scope = $1 OR starts_with(scope, $1 || '/')`,
		`DELETE FROM api_usage WHERE project_id = $1`,
		`DELETE FROM api_usage_records WHERE project_id = $1`,
		`DELETE FROM api_projects WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			return nil, fmt.Errorf("delete project %s: %w", id, err)
		}
	}
	return &emptypb.Empty{}, nil
}
