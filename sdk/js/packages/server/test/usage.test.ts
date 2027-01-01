// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { setup } from "./helpers.js";

const row = {
  start: null,
  agent: null,
  session: null,
  scope: null,
  provider: null,
  model: null,
  mode: null,
  usage: { inputTokens: 1, outputTokens: 2, cacheReadTokens: 3, cacheWriteTokens: 4 },
  requests: 1,
  errors: 0,
  durationMs: 10,
  seconds: 0,
  vcpuSeconds: 0,
  gibSeconds: 0,
};

describe("usage", () => {
  it("reads a session's, an agent's and a project's usage with their queries", async () => {
    const { fake, paddock } = setup();
    fake.on("GET", "/sessions/{sessionId}/usage", () => ({ body: { rows: [row] } }));
    fake.on("GET", "/agents/{agentId}/usage", () => ({ body: { rows: [row] } }));
    fake.on("GET", "/projects/{projectId}/usage", () => ({ body: { rows: [] } }));
    const ses = await paddock.session("ses_1").usage();
    expect(ses.rows).toEqual([row]);
    await paddock.session("ses_1").usage({ group: ["model", "mode"] });
    await paddock.agent("agt_1").usage({ from: "2026-12-01T00:00:00Z" });
    await paddock.agent("agt_1").usage();
    await paddock.project("prj_1").usage({
      to: "2026-12-10T00:00:00Z",
      bucket: "day",
      group: ["agent", "model"],
      agents: ["agt_1", "agt_2"],
    });
    expect(fake.requests.map((r) => `${r.path}${r.search}`)).toEqual([
      "/sessions/ses_1/usage",
      "/sessions/ses_1/usage?group=model&group=mode",
      "/agents/agt_1/usage?from=2026-12-01T00%3A00%3A00Z",
      "/agents/agt_1/usage",
      "/projects/prj_1/usage?to=2026-12-10T00%3A00%3A00Z&bucket=day&group=agent&group=model&agent=agt_1&agent=agt_2",
    ]);
  });

  it("refuses an empty agent set before sending", async () => {
    const { fake, paddock } = setup();
    await expect(paddock.project("prj_1").usage({ agents: [] })).rejects.toMatchObject({
      code: "invalid_request",
      details: { field: "agents" },
    });
    expect(fake.requests).toHaveLength(0);
  });
});
