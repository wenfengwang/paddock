// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"fmt"
	"sync"
	"testing"
)

func TestRepositoriesAreTakenAndGivenBackAtOnce(t *testing.T) {
	c := &Cache{repos: map[string]*cachedRepo{}, limit: -1}
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 20_000 {
				c.release(c.acquire(fmt.Sprint("agt_", i)))
			}
		})
	}
	wg.Wait()
	if len(c.repos) != 0 {
		t.Errorf("%d repositories are kept over the limit", len(c.repos))
	}
}
