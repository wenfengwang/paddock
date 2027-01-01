// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"time"

	"github.com/wenfengwang/paddock/internal/route"
)

func SetTimings(beat, poll time.Duration) func() {
	oldBeat, oldPoll := route.Heartbeat, statePoll
	route.Heartbeat, statePoll = beat, poll
	return func() { route.Heartbeat, statePoll = oldBeat, oldPoll }
}

func SetSessionsBatch(n int) func() {
	old := sessionsBatch
	sessionsBatch = n
	return func() { sessionsBatch = old }
}
