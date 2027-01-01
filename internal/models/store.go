// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/modelproviders"
	"github.com/wenfengwang/paddock/internal/apisvc/registry"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

type Store struct {
	DB            *pgxpool.Pool
	EncryptionKey []byte
}

func (s Store) Provider(ctx context.Context, project, name string) (*vendors.Provider, error) {
	row, sealed, err := modelproviders.Providers.Get(ctx, s.DB, project, name, registry.Plain)
	var missing *apierror.Error
	if errors.As(err, &missing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return vendors.Opened(s.EncryptionKey, project, row, sealed)
}

func (s Store) SetStatus(ctx context.Context, project, name, status, lastError string) error {
	_, err := s.DB.Exec(ctx, `UPDATE api_things SET doc = doc || jsonb_build_object('status', $4::text, 'lastError', NULLIF($5, ''), 'statusChangedAt', $6::text)
WHERE project_id = $1 AND kind = $2 AND id = $3 AND doc->>'status' <> $4`, project, modelproviders.Providers.Name, name, status, lastError, corejson.FormatTime(time.Now()))
	return err
}

func (s Store) AgentLive(ctx context.Context, agentID string) (bool, error) {
	a, err := registry.Get(ctx, s.DB, agentID, registry.Plain)
	return a != nil && a.State == registry.Active, err
}
