// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { errorReply } from "@paddockai/wire/testing";
import type { InboxEntry, InboxEvent } from "../src/index.js";
import { caught, setup } from "./helpers.js";

const github: InboxEntry = {
  name: "github",
  file: "inbox/github.ts",
  status: "open",
  url: "https://paddock.example.com/v1/inbox/k3f9x2",
  nextRunAt: null,
  commit: "63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34",
  queuedEvents: 0,
  failedEvents: 1,
  error: null,
};
const weekly: InboxEntry = { ...github, name: "weekly", file: "inbox/weekly.ts", url: null, failedEvents: 0 };
const failed: InboxEvent = {
  number: 3,
  status: "failed",
  receivedAt: "2026-12-26T09:00:00.000Z",
  runs: 1,
  commit: github.commit,
  durationMs: 41,
  httpStatus: null,
  error: "TypeError: Cannot read properties of undefined (reading 'number')",
  sessionIds: [],
};

describe("agt.inbox", () => {
  it("lists the entries", async () => {
    const { fake, paddock } = setup();
    fake.collection("/agents/{agentId}/inbox", () => [github, weekly]);
    const names: string[] = [];
    for await (const entry of paddock.agent("agt_1").inbox.list({ limit: 1 })) names.push(entry.name);
    expect(names).toEqual(["github", "weekly"]);
  });

  it("lists an entry's events, or only those of a status", async () => {
    const { fake, paddock } = setup();
    fake.collection("/agents/{agentId}/inbox/{name}/events", () => [failed]);
    const { inbox } = paddock.agent("agt_1");
    expect((await inbox.events("github")).data).toEqual([failed]);
    expect(await inbox.events("github", { status: "failed", limit: 10 }).all()).toEqual([failed]);
    expect(fake.requests.map((r) => `${r.path}${r.search}`)).toEqual([
      "/agents/agt_1/inbox/github/events",
      "/agents/agt_1/inbox/github/events?status=failed&limit=10",
    ]);
  });

  it("reruns every failed event or one, and returns those it queued", async () => {
    const { fake, paddock } = setup();
    const queued: InboxEvent = { ...failed, status: "queued" };
    fake.on("POST", "/agents/{agentId}/inbox/{name}/rerun", () => ({ body: { data: [queued] } }));
    const { inbox } = paddock.agent("agt_1");
    expect(await inbox.rerun("github")).toEqual([queued]);
    expect(await inbox.rerun("github", { event: 3 }, { author: { id: "usr_1" } })).toEqual([queued]);
    expect(fake.requests.map((r) => r.body)).toEqual([{}, { event: 3 }]);
    expect(fake.requests.every((r) => r.headers["idempotency-key"])).toBe(true);
    expect(fake.requests[1]!.headers["paddock-author"]).toBeTruthy();
  });

  it("throws a 404 for an entry or an event the agent does not have", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/agents/{agentId}/inbox/{name}/rerun", () => errorReply(404, "not_found"));
    const err = await caught(paddock.agent("agt_1").inbox.rerun("github", { event: 9 }));
    expect(err).toMatchObject({ status: 404, code: "not_found" });
  });
});
