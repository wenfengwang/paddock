// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"testing"
)

func testConn(agentID string, epoch int64) *conn {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &conn{agentID: agentID, epoch: epoch, ctx: ctx, cancel: cancel}
}

// Two Hellos of one agent overlap on one instance and the newer one
// attaches first: the older one is turned away and the newer one stays.
func TestAttachKeepsTheHigherEpoch(t *testing.T) {
	s := New(Options{Instance: "gw1"})
	newer, older := testConn("agt_1", 6), testConn("agt_1", 5)
	if !s.attach(newer) {
		t.Fatal("the first link was not attached")
	}
	if s.attach(older) {
		t.Fatal("a lower epoch was attached over a higher one")
	}
	if s.local("agt_1") != newer {
		t.Fatal("the newer link was replaced")
	}

	newest := testConn("agt_1", 7)
	if !s.attach(newest) || s.local("agt_1") != newest {
		t.Fatal("a higher epoch was not attached")
	}
}
