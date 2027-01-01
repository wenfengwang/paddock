// SPDX-License-Identifier: AGPL-3.0-only

package internalapi

func SetChunkSize(n int) func() {
	old := chunkSize
	chunkSize = n
	return func() { chunkSize = old }
}
