// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"embed"
	"io/fs"
)

// MigrationService is the service name the inbox's migrations are recorded
// under (internal/platform/migrate).
const MigrationService = "gateway.inbox"

//go:embed migrations
var migrationsFS embed.FS

// Migrations returns the SQL migrations of the inbox's tables.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}
