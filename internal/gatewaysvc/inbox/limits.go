// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"time"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	maxBody         = 5 << 20
	maxHead         = 64 << 10
	maxResponse     = 1 << 20
	requestRate     = 10
	requestBurst    = 100
	maxWaiting      = 1000
	maxWaitingBytes = 200 << 20
	maxRunning      = 4
	runTime         = 60 * time.Second
	maxMessages     = 20
	maxMessage      = 256 << 10
	maxOutput       = 64 << 10
	answerWithin    = 2 * time.Second
	questionLife    = time.Minute
	awaitedFor      = 30 * time.Second
	addressKept     = 30 * 24 * time.Hour
	failedKept      = 30 * 24 * time.Hour
	maxFailed       = 1000
	maxFailedBytes  = 200 << 20
	finishedKept    = 1000

	// The requests that one instance stores at a time have at most maxHeld of bodies. Small ones have places of their own.
	maxHeld     = 256 << 20
	smallBody   = 64 << 10
	smallBodies = 1024
	largeBodies = (maxHeld - smallBodies*smallBody) / maxBody
)

func (s *Service) RunLimits() *linkv1.RunLimits {
	return &linkv1.RunLimits{
		DurationMs: runTime.Milliseconds(), ResponseBytes: maxResponse,
		Messages: maxMessages, MessageBytes: maxMessage, OutputBytes: maxOutput,
	}
}
