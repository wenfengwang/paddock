// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

type Directory struct {
	Live     string
	LastGood string
	SelfEdit bool
}

func ReadDirectory(ctx context.Context, q Querier, agentID string) (*Directory, error) {
	d := &Directory{}
	err := q.QueryRow(ctx, `SELECT live_commit, good_commit, self_edit FROM gw_agent_directory WHERE agent_id = $1`, agentID).Scan(&d.Live, &d.LastGood, &d.SelfEdit)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("projection: read the directory of %s: %w", agentID, err)
	}
	return d, nil
}
