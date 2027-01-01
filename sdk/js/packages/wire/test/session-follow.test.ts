// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { AgentHandle } from "../src/handles.js";
import type { SessionsFollow } from "../src/session-list.js";
import { Transport } from "../src/transport.js";
import type { Session } from "../src/types.js";
import { FakeServer, errorReply, type SseConnection } from "../testing/index.js";

const watchPath = "/agents/{agentId}/sessions/watch";

function session(id: string, created: string, metadata: Record<string, unknown> = {}, activity = created): Session {
  return {
    id,
    agentId: "agt_1",
    metadata,
    createdAt: `2026-12-08T10:00:${created}.000Z`,
    deleted: false,
    summary: { lastActivityAt: `2026-12-08T10:00:${activity}.000Z` },
  } as unknown as Session;
}

function setup() {
  const fake = new FakeServer();
  fake.sse(watchPath);
  const transport = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fake.fetch,
    sleep: async () => undefined,
    random: () => 0.5,
  });
  return { fake, sessions: new AgentHandle("agt_1", transport).sessions };
}

function begin(conn: SseConnection, sessions: Session[], hasMore: boolean): void {
  for (const s of sessions) conn.send("session", { session: s, cursor: "p0" }, "p0");
  conn.send("synced", { cursor: "p1", hasMore }, "p1");
}

function change(conn: SseConnection, cursor: string, s: Session | string): void {
  if (typeof s === "string") conn.send("sessionDeleted", { sessionId: s, agentId: "agt_1", cursor }, cursor);
  else conn.send("session", { session: s, cursor }, cursor);
}

/** Reads the lists one after the other: the ids of each, or null at the end. */
function reader(follow: SessionsFollow) {
  const it = follow[Symbol.asyncIterator]();
  return async () => {
    for (;;) {
      const { value, done } = await it.next();
      if (done) return null;
      if (value.kind !== "list") continue;
      return { ids: value.sessions.map((s) => s.id), hasMore: value.hasMore, sessions: value.sessions };
    }
  };
}

describe("AgentSessions.follow", () => {
  it("gives the newest sessions as one list, then the whole list again after each change", async () => {
    const { fake, sessions } = setup();
    const next = reader(sessions.follow({ limit: 2 }));
    const first = next();
    const conn = await fake.connection(0);
    expect(conn.request.path).toBe("/agents/agt_1/sessions/watch");
    expect(conn.request.query).toEqual({ order: "createdAt", limit: "2" });
    begin(conn, [session("ses_3", "03"), session("ses_2", "02")], true);
    expect(await first).toMatchObject({ ids: ["ses_3", "ses_2"], hasMore: true });

    change(conn, "p2", session("ses_4", "04"));
    expect(await next()).toMatchObject({ ids: ["ses_4", "ses_3", "ses_2"], hasMore: true });

    change(conn, "p3", session("ses_1", "01"));
    change(conn, "p4", "ses_0");
    change(conn, "p5", session("ses_3", "03", { team: "b" }));
    const changed = await next();
    expect(changed?.ids).toEqual(["ses_4", "ses_3", "ses_2"]);
    expect(changed?.sessions[1]?.metadata).toEqual({ team: "b" });

    change(conn, "p6", "ses_4");
    expect(await next()).toMatchObject({ ids: ["ses_3", "ses_2"], hasMore: true });
  });

  it("asks for the newest 50 unless told otherwise, and takes an older session in when there are no more", async () => {
    const { fake, sessions } = setup();
    const next = reader(sessions.follow());
    const first = next();
    const conn = await fake.connection(0);
    expect(conn.request.query.limit).toBe("50");
    begin(conn, [session("ses_3", "03")], false);
    expect(await first).toMatchObject({ ids: ["ses_3"], hasMore: false });
    change(conn, "p2", session("ses_1", "01"));
    expect(await next()).toMatchObject({ ids: ["ses_3", "ses_1"], hasMore: false });
  });

  it("keeps the order of lastActivityAt", async () => {
    const { fake, sessions } = setup();
    const next = reader(sessions.follow({ order: "lastActivityAt" }));
    const first = next();
    const conn = await fake.connection(0);
    expect(conn.request.query.order).toBe("lastActivityAt");
    begin(conn, [session("ses_1", "01", {}, "05"), session("ses_2", "02")], false);
    expect((await first)?.ids).toEqual(["ses_1", "ses_2"]);
    change(conn, "p2", session("ses_2", "02", {}, "09"));
    expect((await next())?.ids).toEqual(["ses_2", "ses_1"]);
  });

  it("begins again when it is cut before the list is whole, without what it had", async () => {
    const { fake, sessions } = setup();
    const first = reader(sessions.follow())();
    const c0 = await fake.connection(0);
    change(c0, "p0", session("ses_3", "03"));
    c0.drop();
    begin(await fake.connection(1), [session("ses_2", "02"), session("ses_1", "01")], false);
    expect((await first)?.ids).toEqual(["ses_2", "ses_1"]);
  });

  it("goes on from its cursor after a disconnect and after reconnect(), with the list kept", async () => {
    const { fake, sessions } = setup();
    const follow = sessions.follow({ limit: 1 });
    const next = reader(follow);
    const first = next();
    const c0 = await fake.connection(0);
    begin(c0, [session("ses_1", "01")], true);
    await first;
    c0.drop();
    const second = next();
    const c1 = await fake.connection(1);
    expect(c1.request.query.since).toBe("p1");
    change(c1, "p2", session("ses_2", "02"));
    c1.send("synced", { cursor: "p2" }, "p2");
    expect(await second).toMatchObject({ ids: ["ses_2", "ses_1"], hasMore: true });

    const third = next();
    follow.reconnect();
    const c2 = await fake.connection(2);
    expect(c1.closed).toBe(true);
    expect(c2.request.query.since).toBe("p2");
    change(c2, "p3", "ses_1");
    expect(await third).toMatchObject({ ids: ["ses_2"], hasMore: true });
  });

  it("empties the list and ends when the agent is deleted", async () => {
    const { fake, sessions } = setup();
    const next = reader(sessions.follow());
    const first = next();
    const conn = await fake.connection(0);
    begin(conn, [session("ses_1", "01")], false);
    await first;
    change(conn, "p2", "ses_1");
    conn.send("end", { reason: "deleted" });
    expect((await next())?.ids).toEqual([]);
    expect(await next()).toBeNull();
  });

  it("says what its connection does, also before there is a list, and that the agent is deleted", async () => {
    const { fake, sessions } = setup();
    fake.script("GET", watchPath, { network: true });
    const seen: unknown[] = [];
    const reading = (async () => {
      for await (const update of sessions.follow()) seen.push(update);
    })();
    const conn = await fake.connection(0);
    begin(conn, [session("ses_1", "01")], false);
    conn.send("end", { reason: "deleted" });
    await reading;
    expect(seen).toMatchObject([
      { kind: "connection", state: "connecting", error: null },
      {
        kind: "connection",
        state: "reconnecting",
        error: { message: "GET /agents/agt_1/sessions/watch: fetch failed" },
      },
      { kind: "connection", state: "connecting" },
      { kind: "connection", state: "open", error: null },
      { kind: "list", sessions: [{ id: "ses_1" }], hasMore: false },
      { kind: "end", reason: "deleted" },
    ]);
  });

  it("throws what the server refuses for good", async () => {
    const { fake, sessions } = setup();
    fake.sse(watchPath, () => errorReply(403, "forbidden"));
    await expect(reader(sessions.follow())()).rejects.toMatchObject({ status: 403, code: "forbidden" });
  });
});
