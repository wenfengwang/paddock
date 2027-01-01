// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"testing"
	"time"
)

func TestUsageRoutes(t *testing.T) {
	c, f := newFixtureClient(t, map[string]reply{
		"GET /v1/sessions/ses_1/usage?group=provider&group=model&group=mode":                                      {200, "UsageRows/models.json"},
		"GET /v1/agents/agt_1/usage?from=2026-12-09T00%3A00%3A00Z":                                                {200, "UsageRows/models.json"},
		"GET /v1/projects/prj_1/usage?agent=agt_1&bucket=hour&group=agent&group=mode&to=2026-12-10T00%3A00%3A00Z": {200, "UsageRows/hours.json"},
	})
	ctx := context.Background()
	ses, err := c.Session("ses_1").Usage(ctx, UsageQuery{Group: []UsageGroup{UsageGroupProvider, UsageGroupModel, UsageGroupMode}})
	if err != nil || len(ses.Rows) != 3 || *ses.Rows[2].Model != "m1" || ses.Rows[0].Usage.CacheReadTokens != 3000 {
		t.Fatalf("session usage %+v %v", ses, err)
	}
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	agt, err := c.Agent("agt_1").Usage(ctx, UsageQuery{From: day})
	if err != nil || len(agt.Rows) != 3 || agt.Rows[1].VcpuSeconds != 3600 || agt.Rows[1].Model != nil {
		t.Fatalf("agent usage %+v %v", agt, err)
	}
	prj, err := c.Project("prj_1").Usage(ctx, ProjectUsageQuery{UsageQuery: UsageQuery{To: day.AddDate(0, 0, 1), Bucket: "hour",
		Group: []UsageGroup{UsageGroupAgent, UsageGroupMode}}, Agents: []string{"agt_1"}})
	if err != nil || len(prj.Rows) != 2 || prj.Rows[1].Mode == nil || *prj.Rows[1].Mode != "fast" || prj.Rows[1].Session != nil {
		t.Fatalf("project usage %+v %v", prj, err)
	}
	if len(f.got) != 3 {
		t.Errorf("routes %q", f.got)
	}
}
