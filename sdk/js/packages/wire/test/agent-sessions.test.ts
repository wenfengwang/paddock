// SPDX-License-Identifier: Apache-2.0

import { expect, it } from "vitest";
import { AgentHandle } from "../src/handles.js";
import { Transport } from "../src/transport.js";
import { FakeServer } from "../testing/index.js";

it("lists the agent's sessions in its order", async () => {
  const fake = new FakeServer();
  fake.on("GET", "/agents/{agentId}/sessions", () => ({ body: { data: [], nextCursor: null } }));
  const transport = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fake.fetch,
  });
  await new AgentHandle("agt_1", transport).sessions.list({ order: "lastActivityAt", limit: 5 });
  const r = fake.requests[0];
  expect(r?.path).toBe("/agents/agt_1/sessions");
  expect(r?.query).toEqual({ order: "lastActivityAt", limit: "5" });
});
