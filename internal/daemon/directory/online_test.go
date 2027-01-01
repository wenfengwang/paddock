// SPDX-License-Identifier: AGPL-3.0-only

package directory

import "testing"

func TestACommitMadeBeforeTheLinkIsUpWaitsForIt(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.stop()
	e.gw.SetDown(true)
	early := e.hooked("Early")
	e.boot()
	e.eventually("the push is being decided", e.dir.Sending)
	e.gw.SetDown(false)
	early.printsLive()
}
