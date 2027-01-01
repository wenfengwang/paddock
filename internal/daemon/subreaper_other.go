// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package daemon

func setSubreaper() error { return nil }
