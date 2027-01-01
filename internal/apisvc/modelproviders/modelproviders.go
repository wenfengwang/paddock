// SPDX-License-Identifier: AGPL-3.0-only

package modelproviders

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/apisvc/things"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

// Providers has a project's model providers by name, each with its sealed key.
var Providers = things.Kind[*publicv1.ModelProvider]{Name: "model provider"}

func Qualified(provider, model string) string { return provider + "/" + model }

// Hold keeps the project's model providers as they are until the transaction ends.
func Hold(ctx context.Context, tx pgx.Tx, project string) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM api_things WHERE project_id = $1 AND kind = $2 FOR SHARE`, project, Providers.Name); err != nil {
		return fmt.Errorf("hold the model providers: %w", err)
	}
	return nil
}
