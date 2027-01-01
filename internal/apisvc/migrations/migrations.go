// SPDX-License-Identifier: AGPL-3.0-only

package migrations

import (
	"embed"
	"io/fs"
)

const Service = "api"

//go:embed *.sql
var files embed.FS

func FS() fs.FS { return files }
