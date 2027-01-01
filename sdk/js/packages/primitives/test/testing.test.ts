// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import type { Handler } from "../src/sources.js";
import { fakeAgent } from "../src/testing.js";

describe("fakeAgent", () => {
  it("keeps what a function sends", async () => {
    const deploys: Handler = async (req, agent) => {
      const { id, app, status } = await req.json();
      if (status !== "failed") return;
      await agent.session(`deploy-${id}`).send(`The deploy of ${app} failed. Find out why.`, { id });
      await agent.session("ses_01jexampleexampleexampleex").send("Told someone");
    };
    const call = async (body: object) => {
      const agent = fakeAgent();
      await deploys(new Request("https://example.com", { method: "POST", body: JSON.stringify(body) }), agent);
      return agent.sent;
    };
    expect(await call({ id: "7", app: "shop", status: "failed" })).toEqual([
      { session: "deploy-7", text: "The deploy of shop failed. Find out why.", id: "7" },
      { session: "ses_01jexampleexampleexampleex", text: "Told someone" },
    ]);
    expect(await call({ id: "8", app: "shop", status: "done" })).toEqual([]);
  });
});
