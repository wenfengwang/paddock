// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/definitionapi"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/paging"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

type storedVersion struct {
	name        string
	version     int64
	harness     string
	model       string
	smallModel  string
	digest      string
	description *string
	message     *string
	createdAt   time.Time
	secrets     []*publicv1.TemplateSecret
	bundle      []byte
}

const (
	versionColumns = `v.name, v.version, v.harness, v.model, coalesce(v.small_model, ''), v.description, v.message, v.digest, v.secrets, v.created_at`
	withoutBundle  = versionColumns + `, ''::bytea`
	withBundle     = versionColumns + `, v.bundle`
)

func scanVersion(row pgx.CollectableRow) (*storedVersion, error) {
	v := &storedVersion{}
	err := row.Scan(&v.name, &v.version, &v.harness, &v.model, &v.smallModel, &v.description, &v.message, &v.digest,
		&v.secrets, &v.createdAt, &v.bundle)
	v.createdAt = v.createdAt.UTC()
	return v, err
}

func noTemplate(name string, version int64) error {
	if version == 0 {
		return apierror.NotFound("no template %s", name)
	}
	return apierror.NotFound("no template version %s@%d", name, version)
}

// loadVersion reads a version of a template, or its newest one for 0.
func (s *Service) loadVersion(ctx context.Context, q registry.Querier, project, name string, version int64,
	columns string) (*storedVersion, error) {
	rows, err := q.Query(ctx, `SELECT `+columns+` FROM api_template_versions v
WHERE v.project_id = $1 AND v.name = $2 AND ($3::bigint = 0 OR v.version = $3) ORDER BY v.version DESC LIMIT 1`, project, name, version)
	if err != nil {
		return nil, err
	}
	v, err := pgx.CollectExactlyOneRow(rows, scanVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, noTemplate(name, version)
	}
	if err != nil {
		return nil, fmt.Errorf("load template version %s@%d: %w", name, version, err)
	}
	return v, nil
}

func (v *storedVersion) template() *publicv1.Template {
	return &publicv1.Template{Name: v.name, Version: v.version, Harness: v.harness, Model: v.modelOrNull(),
		Description: v.description, Digest: v.digest, CreatedAt: corejson.FormatTime(v.createdAt), Message: v.message}
}

func (v *storedVersion) release() *svcv1.TemplateRelease {
	r := &svcv1.TemplateRelease{Name: v.name, Version: v.version, Digest: v.digest,
		CreatedAt: corejson.FormatTime(v.createdAt)}
	if v.message != nil {
		r.Message = *v.message
	}
	return r
}

func (v *storedVersion) modelOrNull() *string {
	if v.model == "" {
		return nil
	}
	return &v.model
}

func (v *storedVersion) resource() *publicv1.TemplateVersion {
	return &publicv1.TemplateVersion{Name: v.name, Version: v.version, Harness: v.harness, Model: v.modelOrNull(),
		Description: v.description, Digest: v.digest, CreatedAt: corejson.FormatTime(v.createdAt), Message: v.message,
		Secrets: v.secrets}
}

func (s *Service) CreateTemplateVersion(ctx context.Context,
	in *publicv1.CreateTemplateVersionRequest) (*publicv1.CreateVersionResponse, error) {
	v, err := uploadedVersion(in.GetName(), in.GetBundle(), in.GetMessage())
	if err != nil {
		return nil, err
	}
	tx, project, name := route.Of(ctx).Tx, in.GetProjectId(), v.name
	if err := tx.QueryRow(ctx, `INSERT INTO api_template_numbers (project_id, name, last_version) VALUES ($1, $2, 0)
ON CONFLICT (project_id, name) DO UPDATE SET last_version = api_template_numbers.last_version RETURNING last_version + 1`, project, name).Scan(&v.version); err != nil {
		return nil, fmt.Errorf("lock the number of template %s: %w", name, err)
	}
	have, err := s.loadVersion(ctx, tx, project, name, 0, withoutBundle)
	var missing *apierror.Error
	switch {
	case err != nil && !errors.As(err, &missing):
		return nil, err
	case err == nil && have.digest == v.digest:
		return &publicv1.CreateVersionResponse{Version: have.resource(), Created: false}, nil
	}
	if err := modelproviders.Hold(ctx, tx, project); err != nil {
		return nil, err
	}
	if err := s.checkModels(ctx, tx, project, v.harness, namedModel{"config.model", v.model},
		namedModel{"config.small_model", v.smallModel}); err != nil {
		return nil, err
	}
	v.createdAt = s.now()
	if _, err := tx.Exec(ctx, `UPDATE api_template_numbers SET last_version = $3 WHERE project_id = $1 AND name = $2`, project, name, v.version); err != nil {
		return nil, fmt.Errorf("number template %s@%d: %w", name, v.version, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO api_template_versions (project_id, name, version, harness, model, small_model, description, message, digest, secrets, bundle, created_at)
VALUES ($1, $2, $3, $4, $5, nullif($6, ''), $7, $8, $9, $10, $11, $12)`, project, name, v.version, v.harness, v.model, v.smallModel, v.description, v.message, v.digest, v.secrets, v.bundle, v.createdAt); err != nil {
		return nil, fmt.Errorf("store template %s@%d: %w", name, v.version, err)
	}
	return &publicv1.CreateVersionResponse{Version: v.resource(), Created: true}, nil
}

func (s *Service) DeleteTemplate(ctx context.Context, in *publicv1.DeleteTemplateRequest) (*emptypb.Empty, error) {
	return s.deleteVersions(ctx, in.GetProjectId(), in.GetName(), 0)
}

func (s *Service) DeleteTemplateVersion(ctx context.Context,
	in *publicv1.DeleteTemplateVersionRequest) (*emptypb.Empty, error) {
	if err := checkVersion(in.GetVersion()); err != nil {
		return nil, err
	}
	return s.deleteVersions(ctx, in.GetProjectId(), in.GetName(), in.GetVersion())
}

func checkVersion(version int64) error {
	if version < 1 {
		return apierror.Invalid("version", "want a version of 1 or more")
	}
	return nil
}

func (s *Service) deleteVersions(ctx context.Context, project, name string, version int64) (*emptypb.Empty, error) {
	deleted, err := route.Of(ctx).Tx.Exec(ctx, `DELETE FROM api_template_versions WHERE project_id = $1 AND name = $2 AND ($3::bigint = 0 OR version = $3)`, project, name, version)
	if err != nil {
		return nil, fmt.Errorf("delete template %s: %w", name, err)
	}
	if deleted.RowsAffected() == 0 {
		return nil, noTemplate(name, version)
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) ListTemplates(ctx context.Context,
	in *publicv1.ListTemplatesRequest) (*publicv1.TemplatePage, error) {
	after, err := route.After(in.GetCursor(), route.Newest)
	if err != nil {
		return nil, err
	}
	at := func(v *storedVersion) paging.TimeID { return paging.TimeID{T: v.createdAt, I: v.name} }
	newest, next, err := route.Page(ctx, s.DB, in.GetLimit(), scanVersion, at, `SELECT `+withoutBundle+` FROM api_template_versions v
WHERE v.project_id = $1 AND (v.created_at, v.name) < ($2, $3)
  AND NOT EXISTS (SELECT 1 FROM api_template_versions n WHERE n.project_id = v.project_id AND n.name = v.name AND n.version > v.version)
ORDER BY v.created_at DESC, v.name DESC LIMIT $4`, in.GetProjectId(), after.T, after.I)
	page := &publicv1.TemplatePage{Data: []*publicv1.Template{}, NextCursor: next}
	for _, v := range newest {
		page.Data = append(page.Data, v.template())
	}
	return page, err
}

func (s *Service) GetTemplate(ctx context.Context, in *publicv1.GetTemplateRequest) (*publicv1.Template, error) {
	v, err := s.loadVersion(ctx, s.DB, in.GetProjectId(), in.GetName(), 0, withoutBundle)
	if err != nil {
		return nil, err
	}
	return v.template(), nil
}

func (s *Service) GetTemplateVersion(ctx context.Context,
	in *publicv1.GetTemplateVersionRequest) (*publicv1.TemplateVersion, error) {
	if err := checkVersion(in.GetVersion()); err != nil {
		return nil, err
	}
	v, err := s.loadVersion(ctx, s.DB, in.GetProjectId(), in.GetName(), in.GetVersion(), withoutBundle)
	if err != nil {
		return nil, err
	}
	return v.resource(), nil
}

func (s *Service) ListTemplateVersions(ctx context.Context,
	in *publicv1.ListTemplateVersionsRequest) (*publicv1.TemplateVersionPage, error) {
	if _, err := s.loadVersion(ctx, s.DB, in.GetProjectId(), in.GetName(), 0, withoutBundle); err != nil {
		return nil, err
	}
	before, err := route.After(in.GetCursor(), int64(math.MaxInt64))
	if err != nil {
		return nil, err
	}
	scan := func(row pgx.CollectableRow) (*publicv1.TemplateVersion, error) {
		v, err := scanVersion(row)
		if err != nil {
			return nil, err
		}
		return v.resource(), nil
	}
	versions, next, err := route.Page(ctx, s.DB, in.GetLimit(), scan, (*publicv1.TemplateVersion).GetVersion, `SELECT `+withoutBundle+`
FROM api_template_versions v WHERE v.project_id = $1 AND v.name = $2 AND v.version < $3::bigint ORDER BY v.version DESC LIMIT $4`, in.GetProjectId(), in.GetName(), before)
	return &publicv1.TemplateVersionPage{Data: versions, NextCursor: next}, err
}

func (s *Service) versionTree(ctx context.Context, project, name string, version int64) (agentdir.Tree, error) {
	if err := checkVersion(version); err != nil {
		return nil, err
	}
	v, err := s.loadVersion(ctx, s.DB, project, name, version, withBundle)
	if err != nil {
		return nil, err
	}
	return agentdir.Unpack(v.bundle)
}

func (s *Service) ListTemplateVersionFiles(ctx context.Context,
	in *publicv1.ListTemplateVersionFilesRequest) (*publicv1.DefinitionFilePage, error) {
	t, err := s.versionTree(ctx, in.GetProjectId(), in.GetName(), in.GetVersion())
	if err != nil {
		return nil, err
	}
	return definitionapi.Files(t, in.GetCursor(), in.GetLimit())
}

func (s *Service) ReadTemplateVersionFile(ctx context.Context,
	in *publicv1.ReadTemplateVersionFileRequest) (*httpbody.HttpBody, error) {
	t, err := s.versionTree(ctx, in.GetProjectId(), in.GetName(), in.GetVersion())
	if err != nil {
		return nil, err
	}
	content, err := definitionapi.File(t, in.GetPath())
	if err != nil {
		return nil, err
	}
	return definitionapi.Content(ctx, content)
}
