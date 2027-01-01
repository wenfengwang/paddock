// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"os"
	"strings"
	"testing"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../api/fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUsageCommand(t *testing.T) {
	f := newFake(t)
	f.env(t)
	f.on("GET /v1/sessions/ses_1/usage", 200, readFixture(t, "UsageRows/models.json"))
	f.on("GET /v1/sessions/ses_1", 200, strings.Replace(sessionJSON, `"deleted":false}`, `"deleted":false,"summary":{"turns":4,"turnsDurationMs":41500}}`, 1))
	f.on("GET /v1/agents/agt_1/usage", 200, readFixture(t, "UsageRows/models.json"))
	f.on("GET /v1/projects/prj_test/usage", 200, readFixture(t, "UsageRows/hours.json"))

	r := run(t, "usage", "--session", "ses_1")
	for _, want := range []string{"Model time:", "7s", "Session age:", "Turns:", "4 (42s)", "Usage by model:",
		"claude-opus-5-5:", "1.0k input, 2.0k output, 3.0k cache read, 4.0k cache write", "anthropic/m1:",
		"Prompt cache:", "3 requests · 75% of input tokens from cache"} {
		if r.code != 0 || !strings.Contains(r.stdout, want) {
			t.Fatalf("session usage lacks %q: %+v", want, r)
		}
	}

	r = run(t, "usage", "--agent", "agt_1", "--from", "2026-12-09T00:00:00Z")
	if r.code != 0 || !strings.Contains(r.stdout, "Sandbox e2b:") || !strings.Contains(r.stdout, "30m 00s (1.0 vCPU-hours, 2.0 GiB-hours)") || strings.Contains(r.stdout, "Turns:") {
		t.Fatalf("agent usage: %+v", r)
	}
	got := f.requests()
	if q := got[len(got)-1].query; q != "from=2026-12-09T00%3A00%3A00Z&group=provider&group=model&group=mode" {
		t.Fatalf("agent usage query %q", q)
	}

	r = run(t, "usage", "--bucket", "hour", "--group", "agent", "--group", "mode")
	if r.code != 0 || !strings.Contains(r.stdout, "AGENT") || !strings.Contains(r.stdout, "fast") || !strings.Contains(r.stdout, "SANDBOX TIME") {
		t.Fatalf("project usage: %+v", r)
	}
	got = f.requests()
	if q := got[len(got)-1].query; q != "bucket=hour&group=agent&group=mode" {
		t.Fatalf("project usage query %q", q)
	}

	if r := run(t, "usage", "--session", "ses_1", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"durationMs": 6500`) || strings.Contains(r.stdout, `"turns`) {
		t.Fatalf("session usage JSON: %+v", r)
	}
	for _, bad := range [][]string{{"--session", "ses_1", "--agent", "agt_1"}, {"--agent", "agt_1", "--bucket", "day"}, {"--time-zone", "UTC"}, {"--from", "yesterday"}} {
		if r := run(t, append([]string{"usage"}, bad...)...); r.code != 2 {
			t.Errorf("usage %v: %+v", bad, r)
		}
	}
}
