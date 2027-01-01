// SPDX-License-Identifier: AGPL-3.0-only

package projection_test

import (
	"context"
	"errors"
	"testing"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func TestReadDirectory(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t, storetest.Migrations{Service: projection.MigrationService, FS: projection.Migrations()})
	agent := ids.New("agt")
	if _, err := projection.ReadDirectory(ctx, db.Pool, agent); !errors.Is(err, projection.ErrNotFound) {
		t.Fatalf("an agent without a directory: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO gw_agent_directory (agent_id, live_commit) VALUES ($1, 'c1')`, agent); err != nil {
		t.Fatal(err)
	}
	d, err := projection.ReadDirectory(ctx, db.Pool, agent)
	if err != nil {
		t.Fatal(err)
	}
	if *d != (projection.Directory{Live: "c1", SelfEdit: true}) {
		t.Fatalf("the directory of an agent whose version nothing has proven: %+v", d)
	}
}
