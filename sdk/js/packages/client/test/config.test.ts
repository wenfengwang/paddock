// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import type { ClientToken } from "@paddockai/wire";
import { FakeServer } from "@paddockai/wire/testing";
import { PaddockClient } from "../src/index.js";

describe("client.session(id).config", () => {
  it("reads and writes the session's own config with the session's token", async () => {
    const fake = new FakeServer();
    const layers = { agent: {}, session: {}, merged: {} };
    fake.on("GET", "/sessions/{sessionId}/config", () => ({ body: layers }));
    fake.on("PATCH", "/sessions/{sessionId}/config", () => ({ body: layers }));
    const client = new PaddockClient({
      token: async () => ({ token: "tok_ses" }) as ClientToken,
      baseUrl: fake.baseUrl,
      fetch: fake.fetch,
    });
    const config = client.session("ses_1").config;
    await config.get();
    await config.update({ permissionMode: "auto" });
    await config.mcpServers.setEnabled("github", false);
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual([
      "GET /sessions/ses_1/config",
      "PATCH /sessions/ses_1/config",
      "PATCH /sessions/ses_1/config",
    ]);
    expect(fake.requests[2]!.body).toEqual({ mcpServers: { github: { enabled: false } } });
    expect(fake.requests.every((r) => r.headers.authorization === "Bearer tok_ses")).toBe(true);
    expectTypeOf(client.agent("agt_1")).not.toHaveProperty("config");
    expectTypeOf(client.agent("agt_1")).not.toHaveProperty("secrets");
  });
});
