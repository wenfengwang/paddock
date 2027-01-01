// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"database/sql/driver"
	"strings"

	"google.golang.org/protobuf/proto"
)

var nul = strings.NewReplacer(`\\`, `\\`, `\u0000`, "\uFFFD")

// JSONB gives the JSON of an encoder of ours for a jsonb column, which takes no NUL.
func JSONB(raw []byte) []byte { return []byte(nul.Replace(string(raw))) }

// Column is a message as the value of a jsonb column, to write or to read into. A null leaves it empty.
type Column struct{ proto.Message }

func (c Column) Value() (driver.Value, error) {
	raw, err := Marshal(c.Message)
	return string(JSONB(raw)), err
}

func (c Column) ScanBytes(raw []byte) error {
	if raw == nil {
		return nil
	}
	return UnmarshalStored(raw, c.Message)
}
