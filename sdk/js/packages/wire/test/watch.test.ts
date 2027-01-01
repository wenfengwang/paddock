// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it, vi } from "vitest";
import { Transport } from "../src/transport.js";
import type { Item, Marker, UnknownItem, UnknownKind, UnknownMarker } from "../src/types.js";
import { type AgentUpdate, type ViewUpdate } from "../src/view.js";
import { watchAgent, watchSession } from "../src/watch.js";
import { FakeServer } from "../testing/index.js";

function setup() {
  const fake = new FakeServer();
  fake.sse("/sessions/{sessionId}/watch");
  fake.sse("/agents/{agentId}/watch");
  const transport = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fake.fetch,
    sleep: async () => undefined,
    random: () => 0.5,
  });
  return { fake, transport };
}

async function collect<T>(sub: AsyncIterable<T>, into: T[]): Promise<void> {
  for await (const update of sub) into.push(update);
}

const stamp = { occurredAt: null, recordedAt: "2026-12-08T10:00:00.000Z" };

function text(id: string, value: string, state: "streaming" | "complete") {
  return {
    id,
    threadId: "main",
    turnId: "turn_1",
    at: stamp,
    position: "p1",
    state,
    message: { id, kind: "assistant.text", text: value, phase: null, replyTo: null, metadata: {} },
  };
}

function snapshot(cursor: string) {
  return {
    id: "ses_1",
    agentId: "agt_1",
    externalId: null,
    harness: "claude-code",
    cwd: null,
    metadata: {},
    config: {},
    createdAt: stamp.recordedAt,
    deleted: false,
    summary: {},
    threads: [],
    turns: [],
    nextCursor: null,
    tasks: [],
    queue: [],
    markers: [],
    cursor,
    live: null,
  };
}

function texts(updates: ViewUpdate[]): string[] {
  return updates.flatMap((u) =>
    u.kind === "item" && u.item.message?.kind === "assistant.text" ? [u.item.message.text] : [],
  );
}

describe("ses.watch", () => {
  it("puts each delta onto its item, yields the item whole at once, and yields no delta", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1", { turns: 5 });
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);

    const first = await fake.connection(0);
    expect(first.request.query).toEqual({ turns: "5" });
    first.send("snapshot", { session: snapshot("c1"), cursor: "c1" }, "c1");
    first.send("synced", { cursor: "c1" }, "c1");
    first.send("item", { item: text("msg_1", "Hel", "streaming"), cursor: null });
    first.send("delta", { turnId: "turn_1", itemId: "msg_2", append: "of no item here", cursor: null });
    for (const append of ["lo", " ", "wor"]) {
      first.send("delta", { turnId: "turn_1", itemId: "msg_1", append, cursor: null });
    }
    await vi.waitFor(() => expect(texts(updates)).toEqual(["Hel", "Hello", "Hello ", "Hello wor"]));
    expect(updates.at(-1)).toEqual({ kind: "item", item: text("msg_1", "Hello wor", "streaming"), cursor: null });
    first.drop();

    const second = await fake.connection(1);
    expect(second.request.query).toEqual({ turns: "5", since: "c1" });
    second.send("item", { item: text("msg_1", "Hello wor", "streaming"), cursor: null });
    second.send("delta", { turnId: "turn_1", itemId: "msg_1", append: "ld", cursor: null });
    second.send("synced", { cursor: "c1" }, "c1");
    second.send("item", { item: text("msg_1", "Hello world", "complete"), cursor: "c2" }, "c2");
    second.send("end", { reason: "deleted" });
    await done;

    expect(updates.some((u) => (u as { kind: string }).kind === "delta")).toBe(false);
    expect(texts(updates).slice(4)).toEqual(["Hello wor", "Hello world", "Hello world"]);
    expect(updates.at(-1)).toEqual({ kind: "end", reason: "deleted" });
    expect(sub.cursor).toBe("c2");
    expect(sub.state).toBe("ended");
  });

  it("keeps the source block through deltas and resumes between the text and its model message stop", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1");
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    const first = await fake.connection(0);
    const block = { modelMessageId: "m1", blockIndex: 0 };
    const item = { ...text("msg_1", "he", "streaming"), ...block };
    const turn = { id: item.turnId, threadId: item.threadId, modelMessageStops: {} };
    const session = { ...snapshot("c1"), turns: [{ ...turn, items: [item] }] };
    first.send("snapshot", { session, cursor: "c1" }, "c1");
    first.send("synced", { cursor: "c1" }, "c1");
    first.send("delta", { turnId: item.turnId, itemId: item.id, append: "llo", cursor: null });
    await vi.waitFor(() => expect(texts(updates)).toEqual(["hello"]));
    first.send("item", { item: { ...text("msg_1", "hello", "complete"), ...block }, cursor: "c2" }, "c2");
    await vi.waitFor(() => expect(sub.cursor).toBe("c2"));
    first.drop();

    const second = await fake.connection(1);
    expect(second.request.query).toEqual({ since: "c2" });
    const stopped = { ...turn, modelMessageStops: { m1: "tool_use" } };
    second.send("turn", { turn: stopped, cursor: "c2" }, "c2");
    second.send("synced", { cursor: "c3" }, "c3");
    second.send("end", { reason: "deleted" });
    await done;

    expect(updates.filter((u) => u.kind === "item" || u.kind === "turn")).toMatchObject([
      { kind: "item", item: { ...text("msg_1", "hello", "streaming"), ...block }, cursor: null },
      { kind: "item", item: { ...text("msg_1", "hello", "complete"), ...block }, cursor: "c2" },
      { kind: "turn", turn: stopped, cursor: "c2" },
    ]);
    expect(sub.cursor).toBe("c3");
  });

  it("types the watch without delta updates", () => {
    expectTypeOf<Extract<ViewUpdate, { kind: "delta" }>>().toBeNever();
  });

  it("moves the cursor only on frames that carry one", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1", { since: "c7" });
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    const conn = await fake.connection(0);
    expect(conn.request.query).toEqual({ since: "c7" });
    conn.send("item", { item: text("msg_1", "a", "streaming"), cursor: null });
    conn.send("delta", { turnId: "turn_1", itemId: "msg_1", append: "b", cursor: null });
    conn.send("synced", { cursor: "c7" }, "c7");
    conn.send("session", { session: { id: "ses_1" }, cursor: null });
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(sub.cursor).toBe("c7");
    conn.send("turn", { turn: { id: "turn_1" }, cursor: "c8" }, "c8");
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(sub.cursor).toBe("c8");
    sub.close();
    await done;
    expect(updates.at(-1)).toEqual({ kind: "end", reason: "closed" });
  });

  it("keeps the cursor of a grown item before the frame that comes next, for a slow app", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1", { since: "c7" });
    const seen: string[] = [];
    const done = (async () => {
      for await (const u of sub) {
        if (u.kind === "item") seen.push(`${texts([u]).join("")}@${sub.cursor}`);
        if (u.kind === "turn") seen.push(`turn@${sub.cursor}`);
        await new Promise((resolve) => setTimeout(resolve, 20));
      }
    })();
    const conn = await fake.connection(0);
    conn.send("item", { item: text("msg_1", "a", "streaming"), cursor: null });
    conn.send("delta", { turnId: "turn_1", itemId: "msg_1", append: "b", cursor: null });
    conn.send("turn", { turn: { id: "turn_2" }, cursor: "c8" }, "c8");
    await vi.waitFor(() => expect(seen).toContain("turn@c8"));
    sub.close();
    await done;
    expect(seen).toEqual(["a@c7", "ab@c7", "turn@c8"]);
  });

  it("reconnect() resumes from the last cursor without repeating a frame", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1");
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    const c0 = await fake.connection(0);
    c0.send("snapshot", { session: snapshot("c1"), cursor: "c1" }, "c1");
    c0.send("synced", { cursor: "c1" }, "c1");
    await vi.waitFor(() => expect(sub.cursor).toBe("c1"));
    sub.reconnect();
    const c1 = await fake.connection(1);
    expect(c1.request.query).toEqual({ since: "c1" });
    c1.send("synced", { cursor: "c1" }, "c1");
    await vi.waitFor(() => expect(updates.filter((u) => u.kind === "synced")).toHaveLength(2));
    sub.close();
    await done;
    expect(updates.filter((u) => u.kind === "snapshot")).toHaveLength(1);
  });

  it("passes an unknown frame kind through", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1");
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    const conn = await fake.connection(0);
    conn.send("hologram", { shape: "cube", cursor: null });
    conn.send("end", { reason: "deleted" });
    await done;
    expect(updates).toContainEqual({ kind: "hologram", shape: "cube", cursor: null });
  });

  it("reconnects with a new token on token_expired, unseen by the app", async () => {
    const fake = new FakeServer();
    fake.sse("/sessions/{sessionId}/watch");
    let n = 0;
    const renewed: Array<string | undefined> = [];
    const transport = new Transport({
      client: "test",
      baseUrl: fake.baseUrl,
      credential: () => `tok_${n}`,
      renew: (stale) => {
        renewed.push(stale);
        n++;
      },
      fetch: fake.fetch,
      sleep: async () => undefined,
    });
    const sub = watchSession(transport, "/sessions/ses_1", { since: "c1" });
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    (await fake.connection(0)).send("end", { reason: "token_expired" });
    const second = await fake.connection(1);
    expect(second.request.headers.authorization).toBe("Bearer tok_1");
    expect(second.request.query).toEqual({ since: "c1" });
    second.send("end", { reason: "deleted" });
    await done;
    expect(renewed).toEqual(["tok_0"]);
    expect(updates.filter((u) => u.kind === "connection").map((u) => (u.kind === "connection" ? u.state : ""))).toEqual(
      ["connecting", "open"],
    );
  });
});

describe("agt.watch", () => {
  it("resumes from a cursor with since and passes deleted sessions through", async () => {
    const { fake, transport } = setup();
    const sub = watchAgent(transport, "/agents/agt_1", { since: "a3" });
    const updates: AgentUpdate[] = [];
    const done = collect(sub, updates);
    const conn = await fake.connection(0);
    expect(conn.request.path).toBe("/agents/agt_1/watch");
    expect(conn.request.query).toEqual({ since: "a3" });
    conn.send("session", { session: { id: "ses_9", deleted: true }, cursor: "a4" }, "a4");
    conn.send("synced", { cursor: "a4" }, "a4");
    conn.send("end", { reason: "deleted" });
    await done;
    expect(updates).toContainEqual({ kind: "session", session: { id: "ses_9", deleted: true }, cursor: "a4" });
    expect(sub.cursor).toBe("a4");
  });

  it("reconnect() resumes the agent watch from its cursor", async () => {
    const { fake, transport } = setup();
    const sub = watchAgent(transport, "/agents/agt_1");
    const updates: AgentUpdate[] = [];
    const done = collect(sub, updates);
    const c0 = await fake.connection(0);
    c0.send("synced", { cursor: "a1" }, "a1");
    await vi.waitFor(() => expect(sub.cursor).toBe("a1"));
    sub.reconnect();
    const c1 = await fake.connection(1);
    expect(c0.closed).toBe(true);
    expect(c1.request.query).toEqual({ since: "a1" });
    sub.close();
    await done;
  });

  it("types the snapshot as the agent alone", () => {
    type Snapshot = Extract<AgentUpdate, { kind: "snapshot" }>;
    expectTypeOf<keyof Snapshot>().toEqualTypeOf<"kind" | "agent" | "cursor">();
  });
});

describe("session frames and unknown kinds", () => {
  it("passes the session frame with the whole Session", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1");
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    const conn = await fake.connection(0);
    const session = {
      id: "ses_1",
      agentId: "agt_1",
      externalId: null,
      harness: "claude-code",
      cwd: null,
      metadata: { title: "Plan" },
      config: {},
      createdAt: stamp.recordedAt,
      deleted: false,
      summary: {},
    };
    conn.send("session", { session, cursor: "c2" }, "c2");
    conn.send("end", { reason: "deleted" });
    await done;
    const frame = updates.find((u) => u.kind === "session");
    expect(frame?.kind === "session" && frame.session.metadata).toEqual({ title: "Plan" });
    expect(sub.cursor).toBe("c2");
  });

  it("passes the live frame with the session's last reported facts, without moving the cursor", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1");
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    const conn = await fake.connection(0);
    conn.send("snapshot", { session: snapshot("c1"), cursor: "c1" }, "c1");
    const live = { facts: { model: "claude-opus-5-5", commands: [] }, checkedAt: stamp.recordedAt };
    conn.send("live", { live, cursor: null });
    conn.send("end", { reason: "deleted" });
    await done;
    const frame = updates.find((u) => u.kind === "live");
    expect(frame?.kind === "live" && frame.live).toEqual(live);
    expect(sub.cursor).toBe("c1");
  });

  it("keeps an item of an unknown type with its id, its position and its data", async () => {
    const { fake, transport } = setup();
    const sub = watchSession(transport, "/sessions/ses_1");
    const updates: ViewUpdate[] = [];
    const done = collect(sub, updates);
    const conn = await fake.connection(0);
    const place = { id: "evt_9", threadId: "main", turnId: "turn_1", at: stamp, position: "p1", state: "complete" };
    const item = { ...place, type: "session.hologram.shown", data: { shape: "cube" } };
    conn.send("item", { item, cursor: "c3" }, "c3");
    conn.send("end", { reason: "deleted" });
    await done;
    const frame = updates.find((u) => u.kind === "item");
    expect(frame?.kind === "item" && frame.item).toEqual(item);
  });

  it("types the unknown item and marker with their base fields", () => {
    expectTypeOf<Extract<Item, { type: UnknownKind }>>().toEqualTypeOf<UnknownItem>();
    expectTypeOf<Extract<Marker, { type: UnknownKind }>>().toEqualTypeOf<UnknownMarker>();
    expectTypeOf<UnknownItem["id"]>().toEqualTypeOf<string>();
    expectTypeOf<UnknownItem["threadId"]>().toEqualTypeOf<string>();
    expectTypeOf<UnknownItem["turnId"]>().toEqualTypeOf<string | null>();
    expectTypeOf<UnknownItem["position"]>().toEqualTypeOf<string>();
    expectTypeOf<UnknownMarker["id"]>().toEqualTypeOf<string>();
    expectTypeOf<UnknownMarker["position"]>().toEqualTypeOf<string | null>();
  });
});
