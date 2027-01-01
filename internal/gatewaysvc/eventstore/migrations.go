// SPDX-License-Identifier: AGPL-3.0-only

package eventstore

import (
	"embed"
	"io/fs"
)

const MigrationService = "gateway.eventstore"

//go:embed migrations
var migrationsFS embed.FS

func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}
