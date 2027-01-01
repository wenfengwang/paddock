// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestModelCallBudget(t *testing.T) {
	for _, child := range []bool{false, true} {
		limit := 256
		if child {
			limit = 64
		}
		turn := &turn{session: &session{ctx: t.Context(), child: child}, ctx: t.Context(), trips: limit}
		if _, err := turn.stream(Request{}, nil); err == nil || !strings.Contains(err.Error(), "limit") || turn.trips != limit {
			t.Fatalf("limit %d: %d calls, %v", limit, turn.trips, err)
		}
	}
}

type silentTools struct{ Tools }

func (silentTools) Run(ctx context.Context, _ string, _ json.RawMessage) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func TestToolTimeLimit(t *testing.T) {
	limit := toolTimeout
	toolTimeout = 10 * time.Millisecond
	defer func() { toolTimeout = limit }()
	const name = "mcp__example__act"
	tr := &turn{session: &session{ctx: t.Context(), tools: silentTools{}, base: Request{Tools: []Definition{{Name: name}}}}, ctx: t.Context()}
	if _, err := tr.tool(Call{Name: name}); err == nil || !strings.Contains(err.Error(), "no answer within 10ms") || !strings.Contains(err.Error(), "may already have taken effect") {
		t.Fatalf("time limit: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tr.ctx = ctx
	if _, err := tr.tool(Call{Name: name}); err != context.Canceled {
		t.Fatalf("stop: %v", err)
	}
}
