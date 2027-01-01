// SPDX-License-Identifier: Apache-2.0

import { createElement as h, type ReactNode } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PaddockError, type PaddockClient } from "@paddockai/client";
import { errorReply } from "@paddockai/wire/testing";
import {
  PaddockProvider,
  SessionScope,
  useComposer,
  useItem,
  useSession,
  useSessionUsage,
  useTask,
  useTasks,
  useThread,
  useThreadList,
  useThreads,
  useTimeline,
  useTurn,
} from "../src/index";
import { closeDelayMs } from "../src/watched-store";
import { FakeClient, header, input, marker, snapshot, synced, task, text, thread, turn } from "./fake";

let fake: FakeClient;
let client: PaddockClient;
let renderer: ReactTestRenderer | null = null;

beforeEach(() => {
  vi.useFakeTimers();
  fake = new FakeClient();
  client = fake.asClient();
});

afterEach(() => {
  act(() => renderer?.unmount());
  renderer = null;
  vi.useRealTimers();
});

async function tick(ms = 0): Promise<void> {
  await act(async () => {
    for (let i = 0; i < 20; i++) await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(ms);
    for (let i = 0; i < 20; i++) await vi.advanceTimersByTimeAsync(0);
  });
}

async function show(node: ReactNode): Promise<void> {
  const tree = h(PaddockProvider, { client }, node);
  await act(async () => {
    if (renderer) renderer.update(tree);
    else renderer = create(tree);
  });
}

async function open<T extends Record<string, () => unknown>>(hooks: T, id = "ses_1") {
  const seen = {} as { [K in keyof T]: ReturnType<T[K]> };
  const renders = {} as Record<keyof T, number>;
  const probes = Object.keys(hooks).map((name: keyof T & string) => {
    const Probe = () => {
      seen[name] = hooks[name]!() as ReturnType<T[typeof name]>;
      renders[name] = (renders[name] ?? 0) + 1;
      return null;
    };
    return h(Probe, { key: name });
  });
  await show(h(SessionScope, { key: id, sessionId: id }, probes));
  return { seen, renders, watch: fake.watch(id), session: fake.ses(id) };
}

async function close(): Promise<void> {
  await show(null);
  await tick(closeDelayMs);
}

const ids = (entries: readonly { id: string }[]) => entries.map((e) => e.id);

describe("frame application", () => {
  it("orders the timeline by position, whatever order frames arrive in", async () => {
    const { seen, watch } = await open({ session: useSession, timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t2", "0200")] }), synced);
    await tick();
    expect(seen.session.connection).toBe("live");
    watch.push({ kind: "turn", turn: header(turn("t3", "0300")), cursor: "c" });
    watch.push({ kind: "turn", turn: header(turn("t1", "0100")), cursor: "c" });
    watch.push({ kind: "marker", marker: marker("m1", "agent.sandbox.lost", "0250", null), cursor: "c" });
    await tick();
    expect(seen.timeline.entries).toEqual([
      { kind: "turn", id: "t1" },
      { kind: "turn", id: "t2" },
      { kind: "marker", id: "m1" },
      { kind: "turn", id: "t3" },
    ]);
  });

  it("puts items and markers of a turn in position order inside it", async () => {
    const { seen, watch } = await open({ timeline: useTimeline, turn: () => useTurn("t1") });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    watch.push({ kind: "item", item: text("i2", "t1", "0120", "b"), cursor: "c" });
    watch.push({ kind: "item", item: text("i1", "t1", "0110", "a"), cursor: "c" });
    watch.push({ kind: "marker", marker: marker("m1", "session.config.applied", "0115", "t1"), cursor: "c" });
    await tick();
    expect(seen.turn.entries).toEqual([
      { kind: "item", id: "i1" },
      { kind: "marker", id: "m1" },
      { kind: "item", id: "i2" },
    ]);
    expect(seen.timeline.entries).toEqual([{ kind: "turn", id: "t1" }]);
  });

  it("shows a marker of a turn it does not hold on the timeline, and in the turn once a page brings it", async () => {
    const { seen, watch, session } = await open({ timeline: useTimeline, turn: () => useTurn("t1") });
    watch.push(
      snapshot("ses_1", {
        turns: [turn("t2", "0200")],
        markers: [marker("m1", "session.config.applied", "0205", "t1")],
        nextCursor: "e",
      }),
      synced,
    );
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t2", "m1"]);
    session.history.mockResolvedValueOnce({
      turns: [turn("t1", "0100", { items: [text("i1", "t1", "0110", "a")] })],
      items: [],
      markers: [],
      nextCursor: null,
    });
    await act(() => seen.timeline.loadMore());
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t1", "t2"]);
    expect(ids(seen.turn.entries)).toEqual(["i1", "m1"]);
  });

  it("places the items in no turn on their thread's timeline by position", async () => {
    const cancelled = input("msg_c", null, "0150", "cancelled");
    const ref = {
      id: "evt_task",
      threadId: "main",
      turnId: null,
      at: cancelled.at,
      position: "0160",
      type: "session.task.started",
      data: { taskId: "task_1" },
    };
    const err = { ...ref, id: "evt_err", threadId: "sub", position: "0510", type: "session.error.raised", data: {} };
    fake.ses("ses_1").history.mockResolvedValueOnce({
      turns: [turn("ct1", "0500", { threadId: "sub" })],
      items: [err as never],
      markers: [],
      nextCursor: null,
    });
    const { seen, watch } = await open({
      timeline: useTimeline,
      turn: () => useTurn("t1"),
      item: () => useItem("msg_c"),
      sub: () => useThread("sub"),
    });
    watch.push(
      snapshot("ses_1", { threads: [thread("main"), thread("sub")], turns: [turn("t1", "0100")], items: [cancelled] }),
      { kind: "item", item: ref as never, cursor: "c" },
      { kind: "task", task: task("task_1", "0160"), cursor: "c" },
      synced,
    );
    await tick();
    expect(seen.timeline.entries).toEqual([
      { kind: "turn", id: "t1" },
      { kind: "item", id: "msg_c" },
      { kind: "item", id: "evt_task" },
    ]);
    expect(seen.item).toEqual(cancelled);
    expect(seen.turn.entries).toEqual([]);
    expect(seen.sub.entries).toEqual([
      { kind: "turn", id: "ct1" },
      { kind: "item", id: "evt_err" },
    ]);
  });

  it("keeps a queued input off the timeline until it leaves the queue", async () => {
    const { seen, watch } = await open({ timeline: useTimeline, item: () => useItem("msg_q") });
    watch.push(
      snapshot("ses_1", { turns: [turn("t1", "0100")], queue: [input("msg_q", null, "0050", "queued")] }),
      synced,
    );
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t1", "msg_q"]);
    watch.push({ kind: "item", item: input("msg_q", null, "0070", "cancelled"), cursor: "c" });
    await tick();
    expect(seen.timeline.entries).toEqual([
      { kind: "item", id: "msg_q" },
      { kind: "turn", id: "t1" },
    ]);
    expect(seen.item).toMatchObject({ state: "cancelled", position: "0070" });
  });

  it("keeps items and markers of unknown types that carry an id and a position", async () => {
    const { seen, watch } = await open({ timeline: useTimeline, turn: () => useTurn("t1") });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    const unknown = { ...text("u1", "t1", "0110", ""), message: undefined, type: "hologram", data: {} };
    watch.push({ kind: "item", item: unknown as never, cursor: "c" });
    watch.push({ kind: "item", item: { type: "hologram", turnId: "t1" } as never, cursor: "c" });
    watch.push({ kind: "marker", marker: marker("m9", "eclipse", "0300", null), cursor: "c" });
    await tick();
    expect(seen.turn.entries).toEqual([{ kind: "item", id: "u1" }]);
    expect(seen.timeline.entries).toEqual([
      { kind: "turn", id: "t1" },
      { kind: "marker", id: "m9" },
    ]);
  });

  it("shows the deltas of a watched streaming item, put onto it by the SDK", async () => {
    const { seen, watch } = await open({ item: () => useItem("i1"), other: () => useItem("nope") });
    watch.push(
      snapshot("ses_1", { turns: [turn("t1", "0100", { items: [text("i1", "t1", "0110", "he", "streaming")] })] }),
      synced,
    );
    watch.push({ kind: "delta", turnId: "t1", itemId: "i1", append: "llo", cursor: null });
    watch.push({ kind: "delta", turnId: "t1", itemId: "nope", append: "x", cursor: null });
    await tick();
    expect(seen.item).toMatchObject({ message: { text: "hello" } });
    expect(seen.other).toBeUndefined();
    watch.push({ kind: "item", item: text("i1", "t1", "0110", "hello!"), cursor: "c" });
    watch.push({ kind: "delta", turnId: "t1", itemId: "i1", append: "zzz", cursor: null });
    await tick();
    expect(seen.item).toMatchObject({ message: { text: "hello!" }, state: "complete" });
  });

  it("applies replayed model stops only to their turn, preserving the original items", async () => {
    const a = { ...text("i1", "t1", "0110", "same"), modelMessageId: "m1", blockIndex: 0 };
    const b = { ...text("i2", "t1", "0120", "same"), modelMessageId: "m2", blockIndex: 0 };
    const t1 = turn("t1", "0100", {
      state: "running",
      endedAt: null,
      items: [a, b],
      modelMessageStops: { m1: "tool_use" },
    });
    const earlier = turn("t0", "0001", { modelMessageStops: { m1: "end_turn" } });
    const { seen, watch } = await open({
      a: () => useItem("i1"),
      b: () => useItem("i2"),
      t0: () => useTurn("t0"),
      t1: () => useTurn("t1"),
    });
    watch.push(snapshot("ses_1", { turns: [earlier, t1] }), synced);
    await tick();
    const original = seen.a;
    expect(original).toEqual(a);
    expect(seen.t1.turn?.modelMessageStops).toEqual({ m1: "tool_use" });
    const stops = { m1: "tool_use", m2: "end_turn" };
    const updated = { ...header(t1), modelMessageStops: stops };
    for (let i = 0; i < 2; i++) {
      watch.push({ kind: "turn", turn: updated, cursor: "c2" });
      await tick();
      expect(seen.t1.turn?.modelMessageStops).toEqual(stops);
      expect(seen.t0.turn?.modelMessageStops).toEqual({ m1: "end_turn" });
      expect(seen.a).toBe(original);
      expect(seen.b).toEqual(b);
      expect(ids(seen.t1.entries)).toEqual([a.id, b.id]);
    }
  });

  it("keeps a streaming item read from history until the watch pushes it whole", async () => {
    const streaming = (body: string) =>
      ({ ...text("ci1", "ct1", "0510", body, "streaming"), threadId: "sub" }) as never;
    fake.ses("ses_1").history.mockResolvedValueOnce({
      turns: [turn("ct1", "0500", { threadId: "sub", items: [streaming("par")] })],
      items: [],
      markers: [],
      nextCursor: null,
    });
    const { seen, watch } = await open({ sub: () => useThread("sub"), item: () => useItem("ci1") });
    watch.push(snapshot("ses_1", { threads: [thread("main"), thread("sub")] }), synced);
    await tick();
    expect(seen.sub.entries).toEqual([{ kind: "turn", id: "ct1" }]);
    watch.push({ kind: "delta", turnId: "ct1", itemId: "ci1", append: "tial", cursor: null });
    await tick(100);
    expect(seen.item).toMatchObject({ message: { text: "par" } });
    watch.push({ kind: "item", item: streaming("partial"), cursor: null });
    watch.push({ kind: "delta", turnId: "ct1", itemId: "ci1", append: "!", cursor: null });
    await tick(100);
    expect(seen.item).toMatchObject({ message: { text: "partial!" } });
  });

  it("keeps a stream that ended with its turn as an unfinished item", async () => {
    const { seen, watch } = await open({ turn: () => useTurn("t1"), item: () => useItem("cut") });
    watch.push(
      snapshot("ses_1", { turns: [turn("t1", "0100", { state: "running" })] }),
      synced,
      { kind: "item", item: text("cut", "t1", "0110", "half", "streaming"), cursor: null },
      { kind: "item", item: text("cut", "t1", "0119", "half", "unfinished"), cursor: "c" },
      { kind: "turn", turn: header(turn("t1", "0100", { state: "stopped" })), cursor: "c" },
    );
    await tick();
    expect(seen.item).toMatchObject({ state: "unfinished", message: { text: "half" } });
    expect(seen.turn.entries).toEqual([{ kind: "item", id: "cut" }]);
  });

  it("shows a text that was never recorded as unfinished once its turn has ended", async () => {
    const { seen, watch } = await open({ cut: () => useItem("cut"), other: () => useItem("other") });
    const streams = (id: string, turnId: string, position: string) => text(id, turnId, position, "half", "streaming");
    const t1 = turn("t1", "0100", { state: "running", endedAt: null, items: [streams("cut", "t1", "0110")] });
    watch.push(snapshot("ses_1", { turns: [t1] }), synced);
    watch.push({ kind: "item", item: streams("other", "ct1", "0120"), cursor: null });
    await tick();
    expect(seen.cut).toMatchObject({ state: "streaming" });
    watch.drop();
    await tick(30_000);
    watch.push({ kind: "turn", turn: header(turn("t1", "0100", { state: "interrupted" })), cursor: "c" }, synced);
    await tick();
    expect(seen.cut).toMatchObject({ state: "unfinished", message: { text: "half" } });
    expect(seen.other).toMatchObject({ state: "streaming" });
  });

  it("keeps the turn header and items from frames over a later read of the same objects", async () => {
    const { seen, watch, session } = await open({ timeline: useTimeline, turn: () => useTurn("t1") });
    watch.push(snapshot("ses_1", { turns: [turn("t2", "0200")], nextCursor: "e" }), synced);
    const updated = header(turn("t1", "0100", { state: "failed", modelMessageStops: { m1: "tool_use" } }));
    watch.push({ kind: "turn", turn: updated, cursor: "c" });
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t2"]);
    session.history.mockResolvedValueOnce({
      turns: [turn("t1", "0100", { state: "running" })],
      items: [],
      markers: [],
      nextCursor: null,
    });
    await act(() => seen.timeline.loadMore());
    await tick();
    expect(seen.turn.turn).toEqual(updated);
    expect(ids(seen.timeline.entries)).toEqual(["t1", "t2"]);
  });

  it("drops a page when a snapshot arrived during the request, and shares one request per thread", async () => {
    const { seen, watch, session } = await open({ timeline: useTimeline, turn: () => useTurn("t1") });
    watch.push(snapshot("ses_1", { turns: [turn("t2", "0200")], nextCursor: "e" }), synced);
    await tick();
    let resolve: (p: unknown) => void = () => undefined;
    session.history.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    const a = seen.timeline.loadMore();
    const b = seen.timeline.loadMore();
    expect(a).toBe(b);
    await tick();
    expect(session.history).toHaveBeenCalledTimes(1);
    expect(seen.timeline.loadingMore).toBe(true);
    watch.push(snapshot("ses_1", { turns: [turn("t2", "0200")], nextCursor: "e2" }), synced);
    await tick();
    resolve({ turns: [turn("t1", "0100")], items: [], markers: [], nextCursor: null });
    await act(() => a);
    await tick();
    expect(seen.turn.turn).toBeUndefined();
    expect(seen.timeline).toMatchObject({ hasMore: true, loadingMore: false });
  });

  it("keeps a turn earlier than the window out of the timeline until paging reaches it", async () => {
    const { seen, watch, session } = await open({ timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t5", "0500")], nextCursor: "e" }), synced);
    watch.push({ kind: "turn", turn: header(turn("t3", "0300")), cursor: "c" });
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t5"]);
    session.history.mockResolvedValueOnce({ turns: [turn("t2", "0200")], items: [], markers: [], nextCursor: null });
    await act(() => seen.timeline.loadMore());
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t2", "t3", "t5"]);
    expect(seen.timeline.hasMore).toBe(false);
  });

  it("ends the main timeline with the queue, kept from the input items in position order", async () => {
    const { seen, watch } = await open({ timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    watch.push(
      { kind: "item", item: input("msg_b", null, "0310", "queued"), cursor: "c" },
      { kind: "item", item: input("msg_a", null, "0300", "queued"), cursor: "c" },
    );
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t1", "msg_a", "msg_b"]);
    watch.push({ kind: "item", item: input("msg_a", "t1", "0120", "accepted"), cursor: "c" });
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t1", "msg_b"]);
  });

  it("loads a child thread's timeline while it is used, and reloads it after a new snapshot", async () => {
    const { seen, watch, session } = await open({ sub: () => useThread("sub") });
    const page = { turns: [turn("ct1", "0500", { threadId: "sub" })], items: [], markers: [], nextCursor: null };
    session.history.mockResolvedValue(page);
    expect(seen.sub.loading).toBe(true);
    watch.push(snapshot("ses_1", { threads: [thread("main"), thread("sub")] }), synced);
    await tick();
    expect(session.history).toHaveBeenCalledWith({ threadId: "sub" });
    expect(seen.sub.entries).toEqual([{ kind: "turn", id: "ct1" }]);
    watch.push(snapshot("ses_1", { threads: [thread("main"), thread("sub")] }), synced);
    await tick();
    expect(session.history).toHaveBeenCalledTimes(2);
    expect(seen.sub.entries).toEqual([{ kind: "turn", id: "ct1" }]);
  });

  it("knows the whole timeline of a thread that starts while it watches, and reads that of an older one", async () => {
    const { watch, session } = await open({ session: useSession });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    watch.push({ kind: "thread", thread: thread("late", { position: "0890" }), cursor: "c" });
    watch.push({ kind: "turn", turn: header(turn("lt1", "0900", { threadId: "late" })), cursor: "c" });
    watch.push({ kind: "thread", thread: thread("old", { position: "0001" }), cursor: "c" });
    await tick();
    session.history.mockReturnValue(new Promise(() => undefined));
    const { seen } = await open({ late: () => useThread("late"), old: () => useThread("old") });
    await tick();
    expect(seen.late).toMatchObject({ loading: false, hasMore: false, entries: [{ kind: "turn", id: "lt1" }] });
    expect(seen.old).toMatchObject({ loading: true, entries: [] });
    expect(session.history.mock.calls).toEqual([[{ threadId: "old" }]]);
  });

  it("keeps the data through a reconnect, and ends in error with the error that ended the watch", async () => {
    const { seen, watch, session } = await open({ session: useSession, timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    await tick();
    watch.drop();
    await tick();
    expect(seen.session.connection).toBe("reconnecting");
    expect(seen.session.retryInMs).toBeGreaterThan(0);
    expect(ids(seen.timeline.entries)).toEqual(["t1"]);
    await tick(seen.session.retryInMs!);
    watch.push(synced);
    await tick();
    expect(seen.session.connection).toBe("live");
    watch.refuse(errorReply(403, "forbidden"));
    await tick(30_000);
    expect(seen.session.connection).toBe("error");
    expect(seen.session.error).toMatchObject({ status: 403, code: "forbidden" });
    act(() => seen.session.reconnect());
    expect(seen.session.connection).toBe("connecting");
    await tick();
    expect(session.watches).toHaveLength(3);
  });

  it("reconnect() resumes at once from the last cursor, from live and from reconnecting, keeping the data", async () => {
    const { seen, watch, session } = await open({ session: useSession, timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), { kind: "synced", cursor: "c5" });
    await tick();
    expect(seen.session.connection).toBe("live");
    seen.session.reconnect();
    await tick();
    const { watches } = session;
    expect(watches).toHaveLength(2);
    expect(watches[0]?.closed).toBe(true);
    expect(watches[1]?.request.query.since).toBe("c5");
    expect(ids(seen.timeline.entries)).toEqual(["t1"]);
    watch.push({ kind: "synced", cursor: "c5" });
    await tick();
    expect(seen.session.connection).toBe("live");
    watch.drop();
    await tick();
    expect(seen.session.connection).toBe("reconnecting");
    expect(seen.session.retryInMs).toBeGreaterThan(0);
    seen.session.reconnect();
    await tick();
    expect(seen.session.connection).toBe("reconnecting");
    expect(seen.session.retryInMs).toBe(0);
    expect(watches).toHaveLength(3);
    expect(watches[2]?.request.query.since).toBe("c5");
    watch.push({ kind: "synced", cursor: "c5" });
    await tick();
    expect(seen.session.connection).toBe("live");
    expect(ids(seen.timeline.entries)).toEqual(["t1"]);
  });

  it("shows a deleted session as deleted and keeps it", async () => {
    const { seen, watch } = await open({ session: useSession, timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced, { kind: "end", reason: "deleted" });
    await tick();
    expect(seen.session.connection).toBe("deleted");
    expect(seen.timeline.entries).toHaveLength(1);
  });

  it("replaces the session on session frames", async () => {
    const { seen, watch } = await open({ session: useSession, main: () => useThread("main") });
    watch.push(snapshot("ses_1"), synced);
    await tick();
    const s = seen.session.session!;
    watch.push({ kind: "session", session: { ...s, metadata: { title: "x" } }, cursor: "c" });
    watch.push({
      kind: "session",
      session: { ...s, metadata: { title: "x" }, summary: { ...s.summary, running: true } },
      cursor: "c",
    });
    await tick();
    expect(seen.session.session).toMatchObject({ metadata: { title: "x" }, summary: { running: true } });
    expect(seen.main.canStop).toBe(true);
  });
});

describe("notifications", () => {
  it("notifies at the snapshot, then once for its catch-up, at synced", async () => {
    const { seen, renders, watch } = await open({ session: useSession, turn: () => useTurn("t1") });
    const before = renders.turn;
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }));
    await tick();
    expect(renders.turn).toBe(before + 1);
    expect(seen.session.connection).toBe("connecting");
    expect(seen.turn.turn?.id).toBe("t1");
    for (let i = 0; i < 50; i++)
      watch.push({ kind: "item", item: text(`i${i}`, "t1", `01${10 + i}`, "x"), cursor: "c" });
    await tick();
    expect(renders.turn).toBe(before + 1);
    watch.push(synced);
    await tick();
    expect(renders.turn).toBe(before + 2);
    expect(seen.turn.entries).toHaveLength(50);
    expect(seen.session.connection).toBe("live");
  });

  it("shows nothing of a catch-up before it is complete, also to a component that mounts meanwhile", async () => {
    const { watch } = await open({ timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }));
    watch.push({ kind: "turn", turn: header(turn("t2", "0200")), cursor: "c" });
    await tick();
    const { seen } = await open({ timeline: useTimeline });
    expect(ids(seen.timeline.entries)).toEqual(["t1"]);
    watch.push(synced);
    await tick();
    expect(ids(seen.timeline.entries)).toEqual(["t1", "t2"]);
  });

  it("tells the error of an action at once, while the timeline still catches up", async () => {
    const { seen, watch, session } = await open({ session: useSession, timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }));
    watch.push({ kind: "turn", turn: header(turn("t2", "0200")), cursor: "c" });
    await tick();
    session.compact.mockRejectedValueOnce(new PaddockError({ status: 409, code: "conflict", message: "x" }));
    await act(() => seen.session.compact());
    await tick();
    expect(seen.session.error).toMatchObject({ status: 409, code: "conflict" });
    expect(ids(seen.timeline.entries)).toEqual(["t1"]);
  });

  it("notifies once for the frames of one batch, deltas too", async () => {
    const { renders, watch } = await open({ timeline: useTimeline, item: () => useItem("i1") });
    watch.push(
      snapshot("ses_1", { turns: [turn("t1", "0100", { items: [text("i1", "t1", "0110", "", "streaming")] })] }),
      synced,
    );
    await tick();
    const before = { ...renders };
    watch.push(
      { kind: "turn", turn: header(turn("t2", "0200")), cursor: "c" },
      { kind: "turn", turn: header(turn("t3", "0300")), cursor: "c" },
    );
    await tick();
    expect(renders).toEqual({ ...before, timeline: before.timeline + 1 });
    for (let i = 0; i < 20; i++) watch.push({ kind: "delta", turnId: "t1", itemId: "i1", append: "a", cursor: null });
    await tick();
    expect(renders).toEqual({ timeline: before.timeline + 1, item: before.item + 1 });
  });
});

describe("opening and closing", () => {
  it("opens one watch per session however many users, and closes it after the last leaves", async () => {
    const { watch, session } = await open({ one: useSession, two: useTimeline });
    watch.push(snapshot("ses_1"), synced);
    await tick();
    expect(session.watches).toHaveLength(1);
    await show(null);
    await tick(closeDelayMs / 2);
    await open({ one: useSession });
    await tick();
    expect(session.watches).toHaveLength(1);
    expect(watch.closed).toBe(false);
    await close();
    expect(watch.closed).toBe(true);
    await open({ one: useSession });
    await tick();
    expect(session.watches).toHaveLength(2);
  });

  it("keeps a closed session's state and resumes it with since when it opens again", async () => {
    const { watch, session } = await open({ timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), { kind: "synced", cursor: "c5" });
    await tick();
    await close();
    expect(watch.closed).toBe(true);
    const { seen } = await open({ session: useSession, timeline: useTimeline });
    expect(seen.session.connection).toBe("reconnecting");
    expect(ids(seen.timeline.entries)).toEqual(["t1"]);
    await tick();
    expect(session.watches).toHaveLength(2);
    expect(session.watches[1]?.request.query.since).toBe("c5");
    watch.push({ kind: "turn", turn: header(turn("t2", "0200")), cursor: "c6" }, { kind: "synced", cursor: "c6" });
    await tick();
    expect(seen.session.connection).toBe("live");
    expect(ids(seen.timeline.entries)).toEqual(["t1", "t2"]);
  });

  it("keeps the eight sessions closed last, and opens an older one from a new snapshot", async () => {
    for (let i = 0; i < 9; i++) {
      const { watch } = await open({ timeline: useTimeline }, `ses_${i}`);
      watch.push(snapshot(`ses_${i}`), { kind: "synced", cursor: `c${i}` });
      await tick();
      await close();
    }
    const oldest = await open({ timeline: useTimeline }, "ses_0");
    expect(oldest.seen.timeline.loading).toBe(true);
    await open({ timeline: useTimeline }, "ses_8");
    await tick();
    expect(fake.ses("ses_0").watches.at(-1)?.request.query.since).toBeUndefined();
    expect(fake.ses("ses_8").watches.at(-1)?.request.query.since).toBe("c8");
  });

  it("keeps a resumed session when the token callback, not the watch, refuses with a 400", async () => {
    const { watch } = await open({ timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), { kind: "synced", cursor: "c5" });
    await tick();
    await close();
    vi.setSystemTime(new Date("2999-01-01T00:00:00Z"));
    const refusal = Object.freeze(
      new PaddockError({
        status: 400,
        code: "invalid_request",
        details: { field: "since" },
        message: "Scope refused",
        retryable: false,
      }),
    );
    fake.token.mockRejectedValue(refusal);
    const { seen } = await open({ session: useSession, timeline: useTimeline });
    await tick(10_000);
    expect(seen.session).toMatchObject({ connection: "error", retryInMs: null });
    expect(seen.session.error).toBe(refusal);
    expect(ids(seen.timeline.entries)).toEqual(["t1"]);
    expect(fake.token).toHaveBeenCalledTimes(2);
    expect(fake.server.requests).toHaveLength(1);
  });

  it("opens from a new snapshot when the server refuses the kept cursor, and reads again what is in use", async () => {
    const hooks = { session: useSession, timeline: useTimeline, sub: () => useThread("sub") };
    const { watch, session } = await open(hooks);
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), { kind: "synced", cursor: "c5" });
    await tick();
    await close();
    watch.refuse(errorReply(400, "invalid_request"));
    const { seen } = await open(hooks);
    await tick();
    expect(session.watches.at(-1)?.request.query.since).toBeUndefined();
    expect(seen.session.connection).toBe("connecting");
    expect(seen.sub.loading).toBe(true);
    watch.push(snapshot("ses_1", { turns: [turn("t9", "0900")] }), synced);
    await tick();
    expect(seen.session.connection).toBe("live");
    expect(ids(seen.timeline.entries)).toEqual(["t9"]);
    expect(seen.sub.loading).toBe(false);
  });
});

describe("threads, tasks and usage", () => {
  it("fills threads and tasks from history pages, and reads one it does not hold", async () => {
    const { seen, watch, session } = await open({
      timeline: useTimeline,
      threads: useThreads,
      tasks: () => useTasks(),
    });
    watch.push(snapshot("ses_1", { turns: [turn("t5", "0500")], nextCursor: "h1" }), synced);
    await tick();
    expect(seen.threads).toEqual([]);
    session.history.mockResolvedValue({
      turns: [turn("t1", "0100")],
      items: [],
      markers: [],
      threads: [thread("sub_1", { position: "0110" })],
      tasks: [task("bash_1", "0120")],
      nextCursor: null,
    });
    await act(() => seen.timeline.loadMore());
    await tick();
    expect(seen.threads).toEqual([thread("sub_1", { position: "0110" })]);
    expect(ids(seen.tasks)).toEqual(["bash_1"]);
    const more = await open({ threads: useThreads, sub: () => useThread("sub_9"), task: () => useTask("bash_9") });
    await tick();
    expect(session.getThread).toHaveBeenCalledWith("sub_9");
    expect(more.seen.sub.thread?.id).toBe("sub_9");
    expect(ids(more.seen.threads)).toEqual(["sub_9", "sub_1"]);
    expect(more.seen.task.task?.id).toBe("bash_9");
    await open({ task: () => useTask("bash_9") });
    await tick();
    expect(session.getTask).toHaveBeenCalledTimes(1);
  });

  it("reads a task that was asked for before the first snapshot, and again when a new one does not hold it", async () => {
    const { seen, watch, session } = await open({ task: () => useTask("bash_1"), held: () => useTask("bash_2") });
    const held = { tasks: [task("bash_2", "0120")] };
    watch.push(snapshot("ses_1", held), synced);
    await tick();
    expect(seen.task.task?.id).toBe("bash_1");
    session.getTask.mockImplementation(async (id: string) => task(id, "0000", { state: "completed" }));
    watch.push(snapshot("ses_1", held), synced);
    await tick();
    expect(seen.task.task?.state).toBe("completed");
    expect(session.getTask.mock.calls).toEqual([["bash_1"], ["bash_1"]]);
  });

  it("lists child threads newest first, a page at a time, with newer ones from the watch", async () => {
    const { seen, watch, session } = await open({ list: useThreadList });
    session.threads.mockImplementation(async (q: { cursor?: string }) =>
      q.cursor
        ? { data: [thread("sub_1", { position: "0100" })], nextCursor: null }
        : { data: [thread("sub_3", { position: "0300" }), thread("sub_2", { position: "0200" })], nextCursor: "l1" },
    );
    watch.push(snapshot("ses_1", { threads: [thread("main"), thread("sub_3", { position: "0300" })] }), synced);
    await tick();
    expect(seen.list).toMatchObject({ loading: false, hasMore: true });
    expect(ids(seen.list.items)).toEqual(["sub_3", "sub_2"]);
    watch.push({ kind: "thread", thread: thread("sub_4", { position: "0400" }), cursor: "c" });
    await tick();
    expect(ids(seen.list.items)).toEqual(["sub_4", "sub_3", "sub_2"]);
    await act(() => seen.list.loadMore());
    await tick();
    expect(seen.list.hasMore).toBe(false);
    expect(ids(seen.list.items)).toEqual(["sub_4", "sub_3", "sub_2", "sub_1"]);
  });

  it("reads a list again after a new snapshot only while a component uses it", async () => {
    const { watch, session } = await open({ list: useThreadList });
    watch.push(snapshot("ses_1"), synced);
    await tick();
    watch.push(snapshot("ses_1"), synced);
    await tick();
    expect(session.threads).toHaveBeenCalledTimes(2);
    await open({ session: useSession });
    watch.push(snapshot("ses_1"), synced);
    await tick();
    expect(session.threads).toHaveBeenCalledTimes(2);
  });

  it("does not read the usage again for the turns that it counted before the session was closed", async () => {
    const usage = vi.fn(() => ({ body: {} }));
    fake.server.on("GET", "/sessions/{sessionId}/usage", usage);
    const hooks = { usage: () => useSessionUsage("ses_1") };
    const { watch } = await open(hooks);
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    await tick();
    expect(usage).toHaveBeenCalledTimes(2);
    for (let i = 0; i < 8; i++) {
      const other = await open({ session: useSession }, `ses_other_${i}`);
      other.watch.push(snapshot(`ses_other_${i}`), synced);
      await tick();
    }
    await close();
    await open(hooks);
    await tick();
    expect(fake.ses("ses_1").watches.at(-1)?.request.query.since).toBeUndefined();
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    await tick();
    expect(usage).toHaveBeenCalledTimes(3);
  });
});

describe("a send that the server recorded", () => {
  it("is pending until the view holds everything up to its receipt, also when its turn is on no page read", async () => {
    const { seen, watch } = await open({ composer: useComposer, timeline: useTimeline });
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
    await tick();
    act(() => seen.composer.setText("hi"));
    act(() => seen.composer.send());
    await tick(5);
    expect(seen.composer.pending).toMatchObject([{ text: "hi", state: "sending" }]);
    watch.drop();
    await tick(30_000);
    expect(ids(seen.timeline.entries)).toEqual(["t1", seen.composer.pending[0]!.messageId]);
    watch.push(snapshot("ses_1", { turns: [turn("t30", "3000")], nextCursor: "3000" }));
    await tick();
    expect(seen.composer.pending).toHaveLength(1);
    watch.push(synced);
    await tick();
    expect(seen.composer.pending).toEqual([]);
    expect(ids(seen.timeline.entries)).toEqual(["t30"]);
  });
});
