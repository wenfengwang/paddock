// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/types"
)

func TestStatusType(t *testing.T) {
	code := func(n int) *int { return &n }
	for _, c := range []struct {
		status *int
		want   types.ErrorType
	}{
		{code(401), types.ErrorAuthFailed},
		{code(403), types.ErrorAuthFailed},
		{code(429), types.ErrorRateLimited},
		{code(413), types.ErrorContextTooLong},
		{code(408), types.ErrorModelUnavailable},
		{code(500), types.ErrorModelUnavailable},
		{code(529), types.ErrorModelUnavailable},
		{code(400), types.ErrorHarnessFailed},
		{code(418), types.ErrorHarnessFailed},
		{nil, types.ErrorHarnessFailed},
	} {
		if got := StatusType(c.status); got != c.want {
			t.Errorf("StatusType(%v) = %s, want %s", c.status, got, c.want)
		}
	}
}

func TestDefaultStopGrace(t *testing.T) {
	var h Harness
	if err := h.Run(HarnessConfig{Command: Command{Name: "cat", Path: "/bin/cat"}}); err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if got := h.config.StopGrace; got != 30*time.Second {
		t.Fatalf("default stop grace = %v, want 30s", got)
	}
}
