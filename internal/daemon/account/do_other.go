// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package account

import "errors"

func (u *User) Do(fn func() error) error {
	if !u.Switch {
		return fn()
	}
	return errors.New("act as " + u.Name + ": needs Linux")
}
