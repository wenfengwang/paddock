// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
)

const MigrationService = "gateway.receipts"

//go:embed migrations
var migrationsFS embed.FS

func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

// Purge deletes the receipts of an agent's writes, whose scope is project/agent.
func Purge(ctx context.Context, tx pgx.Tx, agentID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM gw_receipts WHERE split_part(scope, '/', 2) = $1`, agentID); err != nil {
		return fmt.Errorf("public: purge the receipts: %w", err)
	}
	return nil
}
