// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { PaddockError } from "../src/errors.js";
import { ProjectSessions } from "../src/gen/server.js";
import { Transport } from "../src/transport.js";
import { FakeServer } from "../testing/index.js";

function setup() {
  const fake = new FakeServer();
  fake.on("GET", "/projects/{projectId}/sessions", () => ({ body: { data: [], nextCursor: null } }));
  const transport = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fake.fetch,
    sleep: async () => undefined,
    random: () => 0.5,
  });
  return { fake, sessions: new ProjectSessions(transport, "/projects/prj_1/sessions") };
}

describe("ProjectSessions.list", () => {
  it("sends the agents and the order", async () => {
    const { fake, sessions } = setup();
    await sessions.list({ agents: ["agt_1", "agt_2"], order: "lastActivityAt" });
    expect(fake.requests[0]?.search).toContain("agent=agt_1&agent=agt_2");
    expect(fake.requests[0]?.query).toMatchObject({ order: "lastActivityAt" });
  });

  it("refuses an empty agent set before sending", () => {
    const { fake, sessions } = setup();
    let err: unknown;
    try {
      sessions.list({ agents: [] });
    } catch (e) {
      err = e;
    }
    expect(PaddockError.is(err) && err.code === "invalid_request" && err.details).toEqual({ field: "agents" });
    expect(fake.requests).toHaveLength(0);
  });
});
