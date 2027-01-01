// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package adaptercore

import (
	"fmt"

	"go.paddockai.dev/agentsdk/adapter"
)

func As(u *adapter.User, fn func() error) error {
	if u == nil {
		return fn()
	}
	return fmt.Errorf("act as uid %d: needs Linux", u.UID)
}
