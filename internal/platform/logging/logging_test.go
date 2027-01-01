// SPDX-License-Identifier: AGPL-3.0-only

package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
)

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(b), &m); err != nil {
		t.Fatalf("log line is not JSON: %v: %s", err, b)
	}
	return m
}

func TestServiceField(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, "gateway", slog.LevelInfo).Info("started")
	m := decode(t, buf.Bytes())
	if m["service"] != "gateway" || m["msg"] != "started" {
		t.Fatalf("line = %v, want service=gateway msg=started", m)
	}
}

func TestContextFields(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "gateway", slog.LevelInfo)
	ctx := WithAgentID(context.Background(), "agt_1")
	log.InfoContext(ctx, "delivered")
	m := decode(t, buf.Bytes())
	want := map[string]any{"agent_id": "agt_1"}
	for k, v := range want {
		if m[k] != v {
			t.Fatalf("%s = %v, want %v (line %v)", k, m[k], v, m)
		}
	}
}

func TestUnknownFieldsAbsent(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, "api", slog.LevelInfo).InfoContext(context.Background(), "x")
	m := decode(t, buf.Bytes())
	for _, k := range []string{"agent_id"} {
		if _, ok := m[k]; ok {
			t.Fatalf("%s present without being known: %v", k, m)
		}
	}
}

func TestContextFieldsSurviveWith(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "api", slog.LevelInfo).With("component", "http")
	log.InfoContext(WithAgentID(context.Background(), "agt_2"), "x", "path", "/v1")
	m := decode(t, buf.Bytes())
	if m["agent_id"] != "agt_2" || m["component"] != "http" {
		t.Fatalf("line = %v", m)
	}
}
