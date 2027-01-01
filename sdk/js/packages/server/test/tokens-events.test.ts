// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { errorReply } from "@paddockai/wire/testing";
import type { EventFrame } from "../src/index.js";
import { caught, setup } from "./helpers.js";

describe("prj.tokens", () => {
  it("sends a create once even on a 500", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/projects/{projectId}/tokens", () => errorReply(500, "internal"));
    const req = {
      session: "ses_1",
      author: { id: "u1", name: "Ann" },
      grants: ["sessions:send" as const],
      ttlSeconds: 600,
    };
    expect((await caught(paddock.project("prj_1").tokens.create(req))).status).toBe(500);
    expect(fake.requests).toHaveLength(1);
    expect(fake.requests[0]?.body).toEqual(req);
    expect(fake.requests[0]?.headers["idempotency-key"]).toBeUndefined();
  });
});

describe("agt.events and ses.events", () => {
  it("lists the agent's log and a session's log on their routes", async () => {
    const { fake, paddock } = setup();
    fake.collection("/agents/{agentId}/events", () => [{ seq: 1 }]);
    fake.collection("/sessions/{sessionId}/events", () => [{ seq: 2 }]);
    await paddock
      .agent("agt_1")
      .events.list({ session: "ses_1", types: ["message.created", "session.turn.ended"], after: 4 });
    await paddock.session("ses_1").events.list({ before: "head", limit: 1 });
    expect(fake.requests.map((r) => [r.path, r.query])).toEqual([
      ["/agents/agt_1/events", { session: "ses_1", types: "message.created,session.turn.ended", after: "4" }],
      ["/sessions/ses_1/events", { before: "head", limit: "1" }],
    ]);
  });

  it("pages the log by its cursor until the last page", async () => {
    const { fake, paddock } = setup();
    fake.on("GET", "/sessions/{sessionId}/events", (req) => {
      const { cursor, after, limit } = req.query;
      if (cursor !== undefined && after !== undefined) {
        return errorReply(400, "invalid_request", { details: { field: "cursor" } });
      }
      const from = cursor === undefined ? Number(after ?? 0) : Number(cursor.slice("evc:".length));
      const to = Math.min(from + Number(limit), 7);
      const data = Array.from({ length: to - from }, (_, i) => ({ seq: from + i + 1 }));
      return { body: { data, nextCursor: to < 7 ? `evc:${to}` : null } };
    });
    const events = await paddock
      .session("ses_1")
      .events.list({ after: 1, limit: 2, types: ["message.queued"] })
      .all();
    expect(events.map((e) => e.seq)).toEqual([2, 3, 4, 5, 6, 7]);
    expect(fake.requests.map((r) => r.query)).toEqual([
      { after: "1", limit: "2", types: "message.queued" },
      { cursor: "evc:3", limit: "2", types: "message.queued" },
      { cursor: "evc:5", limit: "2", types: "message.queued" },
    ]);
  });

  it("streams a session's events on the session route", async () => {
    const { fake, paddock } = setup();
    fake.sse("/sessions/{sessionId}/stream");
    const stream = paddock
      .session("ses_1")
      .events.stream({ after: 10, types: ["message.created", "session.model_message.stopped"] });
    const frames: EventFrame[] = [];
    const done = (async () => {
      for await (const f of stream) frames.push(f);
    })();
    const conn = await fake.connection(0);
    expect(conn.request.path).toBe("/sessions/ses_1/stream");
    expect(conn.request.query).toEqual({ after: "10", types: "message.created,session.model_message.stopped" });
    const stop = {
      seq: 12,
      type: "session.model_message.stopped",
      data: { modelMessageId: "m1", stopReason: "tool_use" },
    };
    conn.send("event", { seq: 11, type: "message.created" }, "11");
    conn.send("live", { type: "message.partial" });
    conn.send("event", stop, "12");
    conn.send("synced", { seq: 12 });
    conn.send("end", { reason: "deleted" });
    await done;
    expect(frames.filter((f) => f.kind !== "connection")).toEqual([
      { kind: "event", event: { seq: 11, type: "message.created" } },
      { kind: "live", event: { type: "message.partial" } },
      { kind: "event", event: stop },
      { kind: "synced", seq: 12 },
      { kind: "end", reason: "deleted" },
    ]);
    expect(stream.cursor).toBe("12");
  });
});
