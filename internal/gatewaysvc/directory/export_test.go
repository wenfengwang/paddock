// SPDX-License-Identifier: AGPL-3.0-only

package directory

func (c *Cache) Limit(size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit = size
}
