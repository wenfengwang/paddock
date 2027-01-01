// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package agentdir

func limitMemory() error { return nil }
