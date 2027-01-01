// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/publicapi"
	"github.com/wenfengwang/paddock/internal/atomicfile"
)

func (h Home) ensureLocalProject(ctx context.Context, db *pgxpool.Pool) error {
	var project string
	err := db.QueryRow(ctx, `SELECT id FROM api_projects WHERE name = $1 ORDER BY created_at DESC LIMIT 1`, LocalProjectName).Scan(&project)
	if errors.Is(err, pgx.ErrNoRows) {
		project, err = publicapi.CreateProject(ctx, db, LocalProjectName)
	}
	if err != nil {
		return fmt.Errorf("find the local project: %w", err)
	}
	return atomicfile.Write(h.LocalProjectFile(), strings.NewReader(project+"\n"), 0o600)
}
