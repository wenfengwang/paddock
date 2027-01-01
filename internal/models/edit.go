// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// rewrite changes single fields of a request and leaves every other byte as it came.
func rewrite(body []byte, model string, setModel bool) []byte {
	if !gjson.ValidBytes(body) {
		return body
	}
	if setModel {
		if b, err := sjson.SetBytes(body, "model", model); err == nil {
			body = b
		}
	}
	if b, err := sjson.DeleteBytes(body, "thinking.display"); err == nil {
		body = b
	}
	return body
}
