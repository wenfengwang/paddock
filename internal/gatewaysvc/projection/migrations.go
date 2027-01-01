// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"embed"
	"io/fs"
)

const MigrationService = "gateway.projection"

//go:embed migrations
var migrationsFS embed.FS

func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}
