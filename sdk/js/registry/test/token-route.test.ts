// SPDX-License-Identifier: Apache-2.0

import { beforeAll, expect, it, vi } from "vitest";

const agentOf: Record<string, string> = { ses_mine: "agt_mine", ses_other: "agt_other" };

beforeAll(() => {
  vi.stubEnv("PADDOCK_CREDENTIAL", "pdk_test");
  vi.stubEnv("PADDOCK_BASE_URL", "http://paddock.test");
  vi.stubEnv("PADDOCK_PROJECT", "prj_1");
  vi.stubEnv("PADDOCK_AGENT_ID", "agt_mine");
  vi.stubGlobal("fetch", async (_url: string, init: RequestInit) => {
    const { agents, session } = JSON.parse(init.body as string) as { agents?: string[]; session?: string };
    return Response.json({ token: "ct_secret", agents: agents ?? [agentOf[session!]] });
  });
});

it.each([
  { scope: { sessionId: "ses_mine" }, status: 200 },
  { scope: { sessionId: "ses_other" }, status: 403 },
  { scope: { agentIds: ["agt_mine"] }, status: 200 },
  { scope: { agentIds: ["agt_mine", "agt_other"] }, status: 403 },
])("answers $status for $scope, a token only for the user's own agents", async ({ scope, status }) => {
  const { POST } = await import("../src/app/api/paddock-token/route");
  const res = await POST(new Request("http://app.test", { method: "POST", body: JSON.stringify(scope) }));
  expect(res.status).toBe(status);
  expect((await res.text()).includes("ct_secret")).toBe(status === 200);
});
