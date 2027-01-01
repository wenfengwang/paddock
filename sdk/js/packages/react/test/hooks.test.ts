// SPDX-License-Identifier: Apache-2.0

import { createElement as h, Fragment, memo, StrictMode, useEffect, type ReactNode } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { afterEach, beforeEach, describe, expect, expectTypeOf, it, vi } from "vitest";
import {
  PaddockConnectionError,
  PaddockError,
  PaddockTimeoutError,
  type ClientToken,
  type PaddockClient,
  type PaddockClientOptions,
  type SessionLive,
  type Thread,
} from "@paddockai/client";
import { errorReply, type SentAttachment } from "@paddockai/wire/testing";
import { asActionError } from "../src/errors";
import {
  PaddockProvider,
  SessionScope,
  useAgent,
  useAgentUsage,
  useComposer,
  useItem,
  useLive,
  useQuestionForm,
  useSession,
  useSessionUsage,
  useSessions,
  useTask,
  useTasks,
  useThread,
  useThreadList,
  useThreads,
  useTimeline,
  useTurn,
} from "../src/index";
import { FakeClient, header, input, session, snapshot, summary, synced, task, text, thread, turn } from "./fake";
import { closeDelayMs } from "../src/watched-store";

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

async function settle(): Promise<void> {
  for (let i = 0; i < 20; i++) await vi.advanceTimersByTimeAsync(0);
}

async function flush(ms = 0): Promise<void> {
  await act(async () => {
    await settle();
    await vi.advanceTimersByTimeAsync(ms);
    await settle();
  });
}

async function render(node: ReactNode): Promise<void> {
  await act(async () => {
    renderer = create(h(PaddockProvider, { client }, node));
  });
}

function capture<T>(use: () => T): { current: () => T; Probe: () => null } {
  let value: T | undefined;
  return {
    current: () => value as T,
    Probe: () => {
      value = use();
      return null;
    },
  };
}

describe("per-item re-render", () => {
  it("re-renders only the item a delta changes, and not the timeline or the turn", async () => {
    const counts: Record<string, number> = {};
    const bump = (k: string) => (counts[k] = (counts[k] ?? 0) + 1);
    const ItemView = memo(function ItemView({ id }: { id: string }) {
      useItem(id);
      bump(id);
      return null;
    });
    function TurnView({ id }: { id: string }) {
      const { entries } = useTurn(id);
      bump(`turn:${id}`);
      return h("div", null, ...entries.map((e) => h(ItemView, { key: e.id, id: e.id })));
    }
    function Timeline() {
      const { entries } = useTimeline();
      bump("timeline");
      return h("div", null, ...entries.map((e) => h(TurnView, { key: e.id, id: e.id })));
    }
    await render(h(SessionScope, { sessionId: "ses_1" }, h(Timeline)));
    const watch = fake.watch("ses_1");
    watch.push(
      snapshot("ses_1", {
        turns: [
          turn("t1", "0100", { items: [text("a", "t1", "0110", "done")] }),
          turn("t2", "0200", { state: "running", items: [text("b", "t2", "0210", "", "streaming")] }),
        ],
      }),
      synced,
    );
    await flush();
    const before = { ...counts };
    for (let i = 0; i < 10; i++) watch.push({ kind: "delta", turnId: "t2", itemId: "b", append: "x", cursor: null });
    await flush(100);
    expect(counts.b! - before.b!).toBe(1);
    expect(counts.a).toBe(before.a);
    expect(counts["turn:t2"]).toBe(before["turn:t2"]);
    expect(counts.timeline).toBe(before.timeline);
    const stops = { state: "running", endedAt: null, modelMessageStops: { m1: "end_turn" } } as const;
    watch.push({ kind: "turn", turn: header(turn("t2", "0200", stops)), cursor: "c" });
    await flush();
    expect(counts["turn:t2"]! - before["turn:t2"]!).toBe(1);
    expect(counts.timeline).toBe(before.timeline);
    expect(counts.b! - before.b!).toBe(1);
  });
});

describe("Provider and SessionScope", () => {
  it("throws outside a Provider or a SessionScope", async () => {
    const quiet = vi.spyOn(console, "error").mockImplementation(() => undefined);
    function Bare() {
      useSession();
      return null;
    }
    expect(() => act(() => void create(h(Bare)))).toThrow(/PaddockProvider/);
    expect(() => act(() => void create(h(PaddockProvider, { client }, h(Bare))))).toThrow(/SessionScope/);
    quiet.mockRestore();
  });

  it("shares one watch between hooks and survives a StrictMode remount", async () => {
    const a = capture(() => useSession());
    const b = capture(() => useTimeline());
    await act(async () => {
      renderer = create(
        h(
          StrictMode,
          null,
          h(PaddockProvider, { client }, h(SessionScope, { sessionId: "ses_1" }, h(a.Probe), h(b.Probe))),
        ),
      );
    });
    await flush(5000);
    expect(fake.ses("ses_1").watches).toHaveLength(1);
    expect(fake.watch("ses_1").closed).toBe(false);
    act(() => renderer!.unmount());
    renderer = null;
    await flush(5000);
    expect(fake.watch("ses_1").closed).toBe(true);
  });

  it("switches to the new session when the scope's sessionId changes", async () => {
    const s = capture(() => useSession());
    const tree = (id: string) => h(PaddockProvider, { client }, h(SessionScope, { sessionId: id }, h(s.Probe)));
    await act(async () => {
      renderer = create(tree("ses_1"));
    });
    fake.watch("ses_1").push(snapshot("ses_1"), synced);
    await flush();
    expect(s.current().session?.id).toBe("ses_1");
    await act(async () => renderer!.update(tree("ses_2")));
    expect(s.current().connection).toBe("connecting");
    fake.watch("ses_2").push(snapshot("ses_2"), synced);
    await flush(5000);
    expect(s.current().session?.id).toBe("ses_2");
    expect(fake.watch("ses_1").closed).toBe(true);
  });
});

describe("useSession", () => {
  it("can stop with queued input and no running turn, maps the main thread to no target, and never rejects", async () => {
    const s = capture(() => useSession());
    const m = capture(() => useThread("main"));
    await render(h(SessionScope, { sessionId: "ses_1" }, h(s.Probe), h(m.Probe)));
    fake.watch("ses_1").push(snapshot("ses_1", { summary: summary({ queued: 1 }) } as never), synced);
    await flush();
    expect(m.current().canStop).toBe(true);
    await act(() => s.current().stop({ threadId: "main" }));
    expect(fake.ses("ses_1").stop).toHaveBeenLastCalledWith({ messageId: expect.stringMatching(/^msg_/) });
    await act(() => s.current().stop({ taskId: "task_1" }));
    expect(fake.ses("ses_1").stop).toHaveBeenLastCalledWith({
      target: { taskId: "task_1" },
      messageId: expect.stringMatching(/^msg_/),
    });
    const refused = new PaddockError({ status: 409, code: "conflict", message: "x" });
    fake.ses("ses_1").compact.mockRejectedValueOnce(refused);
    await act(() => s.current().compact());
    await flush();
    expect(s.current().error).toMatchObject({ status: 409, code: "conflict" });
    await act(() => s.current().stop());
    await flush();
    expect(s.current().error).toBeNull();
  });
});

describe("useLive", () => {
  const reported = (model: string, checkedAt: string): SessionLive =>
    ({ facts: { model, commands: [] }, checkedAt }) as unknown as SessionLive;

  it("is null before any report, takes the snapshot's facts, then each live frame, from the session's one watch", async () => {
    const l = capture(() => useLive("ses_1"));
    const s = capture(() => useSession());
    await render(h(SessionScope, { sessionId: "ses_1" }, h(l.Probe), h(s.Probe)));
    expect(l.current()).toBeNull();
    const watch = fake.watch("ses_1");
    watch.push(snapshot("ses_1"), synced);
    await flush();
    expect(l.current()).toBeNull();
    const first = reported("claude-opus-5-5", "2026-12-09T10:00:00.000Z");
    watch.push({ kind: "live", live: first, cursor: null });
    await flush();
    expect(l.current()).toEqual(first);
    const second = reported("claude-haiku-5-5", "2026-12-09T10:05:00.000Z");
    watch.push({ kind: "live", live: second, cursor: null });
    await flush();
    expect(l.current()).toEqual(second);
    expect(fake.ses("ses_1").watches).toHaveLength(1);
    expect(s.current().session).not.toHaveProperty("live");
  });

  it("takes the facts a snapshot carries and replaces them with the next snapshot's", async () => {
    const l = capture(() => useLive("ses_1"));
    await render(h(l.Probe));
    const stored = reported("claude-opus-5-5", "2026-12-09T09:00:00.000Z");
    fake.watch("ses_1").push(snapshot("ses_1", { live: stored }), synced);
    await flush();
    expect(l.current()).toEqual(stored);
    fake.watch("ses_1").push(snapshot("ses_1", { live: null }), synced);
    await flush();
    expect(l.current()).toBeNull();
  });

  it("is the one way to read the facts: useSession has no live field", async () => {
    const s = capture(() => useSession());
    await render(h(SessionScope, { sessionId: "ses_1" }, h(s.Probe)));
    fake.watch("ses_1").push(snapshot("ses_1", { live: reported("m", "2026-12-09T09:00:00.000Z") }), synced);
    await flush();
    expectTypeOf<ReturnType<typeof useSession>>().not.toHaveProperty("live");
    expectTypeOf<NonNullable<ReturnType<typeof useSession>["session"]>>().not.toHaveProperty("live");
    expect(s.current()).not.toHaveProperty("live");
    expect(s.current().session).not.toHaveProperty("live");
  });
});

describe("useThreads", () => {
  it("keeps open children older than both the main timeline and the newest 50 finished threads", async () => {
    expectTypeOf(useThreads).toEqualTypeOf<() => readonly Thread[]>();
    const known = capture(useThreads);
    const timeline = capture(useTimeline);
    const list = capture(useThreadList);
    const flow = thread("flow", { kind: "workflow", position: "0100", state: "running" });
    const worker = thread("worker", {
      kind: "workflow_agent",
      parentThreadId: flow.id,
      position: "0200",
      state: "unknown",
      reason: "daemon_unreachable",
    });
    const finished = Array.from({ length: 50 }, (_, i) =>
      thread(`done-${i}`, { position: String(1000 + i), state: "completed" }),
    );
    const s = fake.ses("ses_1");
    s.threads.mockResolvedValue({ data: [...finished].reverse(), nextCursor: "l1" });
    await render(scoped(known.Probe, timeline.Probe));
    expect(known.current()).toEqual([]);
    s.watch.push(
      snapshot("ses_1", {
        threads: [thread("main"), flow, worker],
        turns: [turn("latest", "2000")],
        nextCursor: "h1",
      }),
      synced,
    );
    await flush();
    expect(timeline.current().entries).toEqual([{ kind: "turn", id: "latest" }]);
    expect(known.current()).toEqual([flow, worker]);
    expect(s.watches).toHaveLength(1);
    expect(fake.server.requests).toHaveLength(1);

    await act(async () =>
      renderer!.update(h(PaddockProvider, { client }, scoped(known.Probe, timeline.Probe, list.Probe))),
    );
    await flush();
    expect(list.current().items).toEqual([...finished].reverse());
    expect(list.current().hasMore).toBe(true);
    expect(known.current()).toEqual([flow, worker, ...finished]);
    expect(s.threads).toHaveBeenCalledTimes(1);
    expect(fake.server.requests).toHaveLength(2);
  });

  it("tracks thread frames and replacement snapshots in the nearest scope, not streamed text or main", async () => {
    let renders = 0;
    const known = capture(() => {
      renders++;
      return useThreads();
    });
    const state = capture(useSession);
    const tree = (sessionId: string) =>
      h(
        PaddockProvider,
        { client },
        h(SessionScope, { sessionId: "outer" }, h(SessionScope, { sessionId }, h(known.Probe), h(state.Probe))),
      );
    await act(async () => {
      renderer = create(tree("ses_1"));
    });
    const watch = fake.watch("ses_1");
    const idle = thread("idle", { position: "0300" });
    watch.push(
      snapshot("ses_1", {
        threads: [thread("main"), idle],
        turns: [turn("t1", "0100", { items: [text("i1", "t1", "0400", "", "streaming")] })],
      }),
      synced,
    );
    await flush();
    expect(known.current()).toEqual([idle]);
    const before = renders;
    watch.push(
      { kind: "delta", turnId: "t1", itemId: "i1", append: "x", cursor: null },
      { kind: "thread", thread: thread("main", { state: "running" }), cursor: "c2" },
    );
    await flush(100);
    expect(renders).toBe(before);
    const older = thread("older", { position: "0200", state: "running" });
    watch.push({ kind: "thread", thread: older, cursor: "c3" });
    await flush();
    expect(known.current()).toEqual([older, idle]);
    act(() => state.current().reconnect());
    await flush();
    expect(watch.connections[1]?.request.query.since).toBe("c3");
    expect(known.current()).toEqual([older, idle]);
    const done = thread("older", { position: "0200", state: "completed" });
    watch.push({ kind: "thread", thread: done, cursor: "c4" }, { kind: "synced", cursor: "c5" });
    await flush();
    expect(known.current()).toEqual([done, idle]);
    watch.push(snapshot("ses_1", { threads: [thread("main"), idle] }), synced);
    await flush();
    expect(known.current()).toEqual([idle]);
    await act(async () => renderer!.update(tree("ses_2")));
    expect(known.current()).toEqual([]);
    fake.watch("ses_2").push(snapshot("ses_2", { threads: [thread("main"), older] }), synced);
    await flush();
    expect(known.current()).toEqual([older]);
    expect(fake.server.requests).toHaveLength(3);
  });
});

describe("useThread, useTasks, useTask", () => {
  it("does not re-render a child thread on main timeline changes or sends", async () => {
    let renders = 0;
    function Child() {
      useThread("sub");
      renders++;
      return null;
    }
    const c = capture(() => useComposer());
    fake.ses("ses_1").history.mockResolvedValue({ turns: [], items: [], markers: [], nextCursor: null });
    fake.ses("ses_1").send.mockReturnValue(new Promise(() => undefined));
    await render(h(SessionScope, { sessionId: "ses_1" }, h(Child), h(c.Probe)));
    fake.watch("ses_1").push(snapshot("ses_1", { threads: [thread("main"), thread("sub")] }), synced);
    await flush();
    await flush();
    const before = renders;
    fake.watch("ses_1").push({ kind: "turn", turn: header(turn("t9", "0900")), cursor: "c" });
    await flush();
    act(() => c.current().setText("hi"));
    act(() => c.current().send());
    await flush();
    expect(renders).toBe(before);
  });

  it("loads a child thread when used and says when it can stop", async () => {
    const t = capture(() => useThread("sub"));
    const m = capture(() => useThread("main"));
    const tasks = capture(() => useTasks());
    const all = capture(() => useTasks({ allThreads: true }));
    const one = capture(() => useTask("task_2"));
    fake.ses("ses_1").history.mockResolvedValue({
      turns: [turn("ct", "0500", { threadId: "sub" })],
      items: [],
      markers: [],
      nextCursor: null,
    });
    await render(
      h(SessionScope, { sessionId: "ses_1" }, h(t.Probe), h(m.Probe), h(tasks.Probe), h(all.Probe), h(one.Probe)),
    );
    fake.watch("ses_1").push(
      snapshot("ses_1", {
        threads: [thread("main"), thread("sub", { state: "unknown" })],
        turns: [turn("t1", "0100")],
        tasks: [task("task_2", "0300", { threadId: "sub", state: "completed" }), task("task_1", "0200")],
      }),
      synced,
    );
    await flush();
    await flush();
    expect(t.current()).toMatchObject({ canStop: true, loading: false, entries: [{ kind: "turn", id: "ct" }] });
    expect(m.current().entries).toEqual([{ kind: "turn", id: "t1" }]);
    expect(tasks.current().map((x) => x.id)).toEqual(["task_1"]);
    expect(all.current().map((x) => x.id)).toEqual(["task_1", "task_2"]);
    expect(one.current().canStop).toBe(false);
  });
});

function scoped(...probes: Array<() => null>) {
  return h(SessionScope, { sessionId: "ses_1" }, ...probes.map((p) => h(p)));
}

async function live() {
  fake.watch("ses_1").push(snapshot("ses_1", { turns: [turn("t1", "0100")] }), synced);
  await flush();
}

describe.each(["new", "existing"])("useComposer send window: %s session", (kind) => {
  const fresh = kind === "new";
  const path = fresh ? "/agents/{agentId}/sessions" : "/sessions/{sessionId}/messages";
  const posts = () => fake.server.requests.filter((r) => r.method === "POST");
  const attachment = { name: "a.txt", data: new Uint8Array([1, 2]) };
  const token = { token: "ct_test", expiresAt: "2999-01-01T00:00:00Z" } as ClientToken;

  async function compose() {
    const created = vi.fn();
    const c = capture(() => useComposer(fresh ? { agentId: "agt_1", onSessionCreated: created } : undefined));
    fake.agt("agt_1").create.mockResolvedValue({ session: session("ses_new"), created: true });
    await render(fresh ? h(c.Probe) : scoped(c.Probe));
    act(() => c.current().setText("hello"));
    return { c, created };
  }

  it("never posts after timing out and discarding while another caller waits for the same token", async () => {
    const getToken = vi.fn(() => new Promise<ClientToken>((resolve) => setTimeout(() => resolve(token), 35_000)));
    client = fake.asClient({ token: getToken });
    const { c } = await compose();
    fake.server.on("GET", fresh ? "/agents/agt_1" : "/sessions/ses_1", () => ({ body: { id: "read" } }));
    const read = (fresh ? client.agent("agt_1") : client.session("ses_1")).get();
    act(() => c.current().send());
    await flush(30_000);
    expect(PaddockTimeoutError.is(c.current().error)).toBe(true);
    expect(posts()).toHaveLength(0);
    act(() => c.current().discard(c.current().pending[0]!.messageId));
    await flush(5_000);
    await expect(read).resolves.toMatchObject({ id: "read" });
    expect(getToken).toHaveBeenCalledTimes(1);
    expect(posts()).toHaveLength(0);
    expect(c.current().pending).toEqual([]);
  });

  it("checks wall time after getting the credential, even before a suspended deadline timer runs", async () => {
    let release!: (value: ClientToken) => void;
    client = fake.asClient({ token: () => new Promise((resolve) => (release = resolve)) });
    const { c } = await compose();
    act(() => c.current().send());
    await flush();
    vi.setSystemTime(Date.now() + 30_000);
    release(token);
    await flush();
    expect(posts()).toHaveLength(0);
    expect(c.current().pending[0]?.state).toBe("failed");
  });

  it("stops preparing a send with files when the deadline passes during a read", async () => {
    const { c } = await compose();
    const slow = new Blob(["a"]);
    const next = new Blob(["b"]);
    vi.spyOn(slow, "arrayBuffer").mockImplementation(
      () => new Promise((r) => setTimeout(() => r(new ArrayBuffer(1)), 35_000)),
    );
    const second = vi.spyOn(next, "arrayBuffer");
    act(() =>
      c.current().addAttachments([
        { name: "a", data: slow },
        { name: "b", data: next },
      ]),
    );
    act(() => c.current().send());
    await flush(35_000);
    expect(c.current().pending[0]?.state).toBe("failed");
    expect(second).not.toHaveBeenCalled();
    expect(fake.server.requests.filter((r) => r.method !== "GET")).toEqual([]);
  });

  it("stops a transport backoff that would retry after the deadline", async () => {
    client = fake.asClient({ maxRetries: 2 });
    fake.server.on("POST", path, async () => {
      await new Promise((r) => setTimeout(r, 29_900));
      return errorReply(503, "unavailable", { reason: "disconnected" });
    });
    const { c } = await compose();
    act(() => c.current().send());
    await flush(31_000);
    expect(c.current().pending[0]?.state).toBe("failed");
    expect(posts()).toHaveLength(1);
  });

  it.each([0, 2])("does not let a suspended retry timer reopen the send (maxRetries %i)", async (maxRetries) => {
    client = fake.asClient({ maxRetries });
    fake.server.script("POST", path, errorReply(503, "unavailable", { reason: "disconnected" }));
    const { c } = await compose();
    act(() => c.current().send());
    await flush();
    expect(c.current().pending[0]?.state).toBe("sending");
    vi.setSystemTime(Date.now() + 31_000);
    await flush(1_000);
    expect(posts()).toHaveLength(1);
    expect(c.current().pending[0]?.state).toBe("failed");
  });

  it("aborts in flight and gives only an explicit retry a new deadline with the original ids", async () => {
    client = fake.asClient({ maxRetries: 2 });
    const signals: AbortSignal[] = [];
    fake.server.on("POST", path, async (_r, _p, signal) => {
      signals.push(signal);
      if (signals.length > 1) return { hang: true };
      await new Promise((r) => setTimeout(r, 35_000));
      return { network: true };
    });
    const { c } = await compose();
    act(() => c.current().send());
    const id = c.current().pending[0]!.messageId;
    await flush(30_000);
    expect(signals[0]!.aborted).toBe(true);
    act(() => c.current().retry(id));
    await flush(29_999);
    expect(c.current().pending[0]?.state).toBe("sending");
    expect(signals[1]!.aborted).toBe(false);
    expect(posts().map((p) => p.body)).toEqual(
      Array(2).fill({ ...(fresh ? { externalId: id } : {}), message: { messageId: id, text: "hello" } }),
    );
    await flush(1);
    expect(signals[1]!.aborted).toBe(true);
    expect(c.current().pending[0]?.state).toBe("failed");
  });

  it("does not revive a discarded send when a receipt for its only POST arrives late", async () => {
    const { c, created } = await compose();
    const send = fresh ? fake.agt("agt_1").create : fake.ses("ses_1").send;
    send.mockImplementationOnce(async () => {
      await new Promise((r) => setTimeout(r, 35_000));
      return { session: session("ses_new") };
    });
    act(() => c.current().send());
    const id = c.current().pending[0]!.messageId;
    await flush();
    expect(posts()).toHaveLength(1);
    await flush(30_000);
    expect(c.current().pending[0]?.state).toBe("failed");
    act(() => c.current().discard(id));
    await flush(5_000);
    expect(posts()).toHaveLength(1);
    expect(c.current()).toMatchObject({ pending: [], error: null });
    expect(created).not.toHaveBeenCalled();
  });

  it("returns wake_failed with retryAt immediately and does not resend attachments until asked", async () => {
    client = fake.asClient({ maxRetries: 2 });
    const details = { retryAt: new Date(Date.now() + 200).toISOString() };
    const file = `${fresh ? "/agents" : "/sessions"}/{ownerId}/messages/{messageId}/attachments/{name}`;
    fake.server.script("PUT", file, errorReply(503, "unavailable", { reason: "wake_failed", details }));
    const { c, created } = await compose();
    const files = () => fake.server.requests.filter((r) => r.method === "PUT");
    act(() => c.current().addAttachments([attachment]));
    act(() => c.current().send());
    const id = c.current().pending[0]!.messageId;
    await flush();
    expect(c.current().pending[0]).toMatchObject({
      state: "failed",
      error: { reason: "wake_failed", retryable: false, details },
    });
    await flush(31_000);
    expect([files().length, posts().length]).toEqual([1, 0]);
    expect(created).not.toHaveBeenCalled();
    act(() => c.current().retry(id));
    await flush();
    expect([files().length, posts().length]).toEqual([2, 1]);
    expect(files()[1]!.path).toBe(files()[0]!.path);
    if (fresh) expect(created).toHaveBeenCalledWith("ses_new");
  });
});

describe("useComposer in a session", () => {
  it.each([0, 2])(
    "still accepts a watch confirmation after an unknown outcome then a failed wake (maxRetries %i)",
    async (maxRetries) => {
      client = fake.asClient({ maxRetries });
      const c = capture(() => useComposer());
      const tl = capture(() => useTimeline());
      await render(scoped(c.Probe, tl.Probe));
      await live();
      fake.server.script(
        "POST",
        "/sessions/{sessionId}/messages",
        { network: true },
        errorReply(503, "unavailable", { reason: "wake_failed" }),
      );
      act(() => c.current().addAttachments([{ name: "a", data: new Uint8Array([1]) }]));
      act(() => c.current().send());
      const id = c.current().pending[0]!.messageId;
      await flush(5_000);
      expect(c.current().error).toMatchObject({ reason: "wake_failed" });
      expect(fake.server.requests.filter((r) => r.method === "POST")).toHaveLength(2);
      if (maxRetries) act(() => c.current().discard(id));
      fake.watch("ses_1").push({ kind: "item", item: input(id, null, "0200", "queued"), cursor: "c" });
      await flush();
      expect(tl.current().entries.at(-1)).toEqual({ kind: "item", id });
      expect(c.current()).toMatchObject({ pending: [], error: null });
    },
  );

  it("resends transient and unknown outcomes until watch confirmation stops even an in-flight retry", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const path = "/sessions/{sessionId}/messages";
    const signals: AbortSignal[] = [];
    fake.server.on("POST", path, (_req, _params, signal) => {
      signals.push(signal);
      return { hang: true };
    });
    fake.server.script(
      "POST",
      path,
      errorReply(503, "unavailable", { reason: "provider_unreachable" }),
      errorReply(409, "conflict", { reason: "request_in_progress" }),
      { status: 502 },
    );
    act(() => c.current().setText("hello"));
    act(() => c.current().send());
    const id = c.current().pending[0]!.messageId;
    await flush(7_000);
    expect(signals[0]!.aborted).toBe(false);
    fake.watch("ses_1").push({ kind: "item", item: input(id, null, "0200", "queued"), cursor: "c" });
    await flush(30_000);
    expect(signals[0]!.aborted).toBe(true);
    expect(c.current()).toMatchObject({ pending: [], error: null });
    expect(fake.server.requests.filter((r) => r.method === "POST")).toHaveLength(4);
  });

  it("shows a send at the end of the timeline until the watch confirms it", async () => {
    const c = capture(() => useComposer());
    const tl = capture(() => useTimeline());
    await render(scoped(c.Probe, tl.Probe));
    await live();
    act(() => c.current().setText("  hello  "));
    expect(c.current().canSend).toBe(true);
    act(() => c.current().send());
    const id = c.current().pending[0]!.messageId;
    expect(c.current()).toMatchObject({ text: "", pending: [{ text: "hello", state: "sending" }] });
    expect(tl.current().entries.at(-1)).toEqual({ kind: "pending", id });
    await flush();
    expect(fake.ses("ses_1").send).toHaveBeenCalledWith({ messageId: id, text: "hello" });
    expect(c.current().pending[0]!.state).toBe("sending");
    fake.watch("ses_1").push({ kind: "item", item: input(id, null, "0200", "queued"), cursor: "c" });
    await flush();
    expect(c.current().pending).toEqual([]);
    expect(tl.current().entries).toEqual([
      { kind: "turn", id: "t1" },
      { kind: "item", id },
    ]);
  });

  it("sends the metadata given to send and keeps it on the pending send", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    act(() => c.current().setText("see this"));
    act(() => c.current().send({ metadata: { replyTo: "msg_1", refs: [{ kind: "thread", id: "ses_2" }] } }));
    const id = c.current().pending[0]!.messageId;
    expect(c.current().pending[0]).toMatchObject({
      text: "see this",
      metadata: { replyTo: "msg_1", refs: [{ kind: "thread", id: "ses_2" }] },
    });
    await flush();
    expect(fake.ses("ses_1").send).toHaveBeenCalledWith({
      messageId: id,
      text: "see this",
      metadata: { replyTo: "msg_1", refs: [{ kind: "thread", id: "ses_2" }] },
    });
    act(() => c.current().setText("plain"));
    act(() => c.current().send());
    expect(c.current().pending[1]).toMatchObject({ text: "plain", metadata: null });
  });

  it("keeps the metadata when a refused send is retried", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const send = fake.ses("ses_1").send;
    send.mockRejectedValueOnce(new PaddockError({ status: 403, code: "forbidden", message: "no" }));
    act(() => c.current().setText("again"));
    act(() => c.current().send({ metadata: { replyTo: "msg_1" } }));
    await flush();
    const id = c.current().pending[0]!.messageId;
    expect(c.current().pending[0]).toMatchObject({ state: "failed", metadata: { replyTo: "msg_1" } });
    act(() => c.current().retry(id));
    await flush();
    expect(send.mock.lastCall![0]).toEqual({ messageId: id, text: "again", metadata: { replyTo: "msg_1" } });
  });

  it("fails a send that went out nowhere with the SDK's input error, never a connection error", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const send = fake.ses("ses_1").send;
    act(() => c.current().setText("see this"));
    act(() => c.current().addAttachments([{ name: "a.png", data: { uri: "file:///a.png" } as unknown as Blob }]));
    act(() => c.current().send());
    await flush();
    expect(send).not.toHaveBeenCalled();
    const pending = c.current().pending[0]!;
    expect(pending.state).toBe("failed");
    expect(PaddockConnectionError.is(pending.error)).toBe(false);
    expect(PaddockError.is(pending.error) && [pending.error.status, pending.error.details.field]).toEqual([
      400,
      "attachments",
    ]);
    expect(pending.error?.message).toContain('"a.png"');
  });

  it("keeps an error that is neither a PaddockError nor a PaddockConnectionError as thrown", () => {
    const thrown = new TypeError("Network request failed");
    expect(asActionError(thrown)).toBe(thrown);
    expect(PaddockConnectionError.is(asActionError("down"))).toBe(false);
    expect(asActionError("down").message).toBe("down");
  });

  it("resends with the same id while the outcome is unknown, and fails after the window", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const send = fake.ses("ses_1").send;
    send.mockRejectedValue(new PaddockConnectionError("offline"));
    act(() => c.current().setText("hi"));
    act(() => c.current().send());
    await flush(10_000);
    expect(send.mock.calls.length).toBeGreaterThan(2);
    const ids = new Set(send.mock.calls.map((call) => (call[0] as { messageId: string }).messageId));
    expect(ids.size).toBe(1);
    expect(c.current().pending[0]!.state).toBe("sending");
    await flush(25_000);
    expect(c.current().pending[0]).toMatchObject({ state: "failed" });
    expect(PaddockConnectionError.is(c.current().error)).toBe(true);
    const calls = send.mock.calls.length;
    await flush(60_000);
    expect(send.mock.calls.length).toBe(calls);
    send.mockResolvedValueOnce({ messageId: "x", sessionId: "ses_1" });
    const id = c.current().pending[0]!.messageId;
    act(() => c.current().retry(id));
    expect(c.current().pending[0]!.state).toBe("sending");
    expect(c.current().error).toBeNull();
    await flush();
    expect(send.mock.lastCall![0]).toMatchObject({ messageId: id });
    await flush(60_000);
    expect(c.current().pending[0]!.state).toBe("sending");
  });

  it("fails at once on a refusal, and discards locally", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const refused = new PaddockError({ status: 400, code: "invalid_request", message: "bad" });
    fake.ses("ses_1").send.mockRejectedValueOnce(refused);
    act(() => c.current().setText("hi"));
    act(() => c.current().send());
    await flush();
    expect(c.current().pending[0]).toMatchObject({ state: "failed", error: { code: refused.code } });
    expect(c.current().error).toMatchObject({ status: 400, code: "invalid_request" });
    act(() => c.current().discard(c.current().pending[0]!.messageId));
    expect(c.current().pending).toEqual([]);
    expect(c.current().error).toBeNull();
  });

  it("keeps text, attachments and failed sends per session across unmounts", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    fake.ses("ses_1").send.mockRejectedValueOnce(new PaddockError({ status: 403, code: "forbidden", message: "no" }));
    act(() => c.current().setText("first"));
    act(() => c.current().send());
    await flush();
    act(() => c.current().setText("draft"));
    act(() => c.current().addAttachments([{ name: "a.txt", data: new Uint8Array(3) }]));
    await act(async () => renderer!.update(h(PaddockProvider, { client }, null)));
    await act(async () => renderer!.update(h(PaddockProvider, { client }, scoped(c.Probe))));
    expect(c.current()).toMatchObject({ text: "draft", pending: [{ text: "first", state: "failed" }] });
    expect(c.current().attachments).toHaveLength(1);
  });

  it("checks attachment limits before sending", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const file = (n: number) => ({ name: `f${n}`, data: new Uint8Array(1) });
    act(() => c.current().addAttachments(Array.from({ length: 11 }, (_, i) => file(i))));
    expect(c.current()).toMatchObject({ attachmentProblem: "too_many", canSend: false });
    act(() => c.current().removeAttachment(0));
    expect(c.current()).toMatchObject({ attachmentProblem: null, canSend: true });
    act(() => c.current().removeAttachment(0));
    const big = { name: "big", data: new Uint8Array(21 * 1024 * 1024) };
    act(() => c.current().addAttachments([big]));
    expect(c.current().attachmentProblem).toBe("file_too_large");
    act(() => c.current().send());
    expect(c.current().pending).toEqual([]);
  });

  it("reports more than 32 MiB together as total_too_large", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const part = (n: number) => ({ name: `p${n}`, data: new Uint8Array(11 * 1024 * 1024) });
    act(() => c.current().addAttachments([part(1), part(2)]));
    expect(c.current().attachmentProblem).toBeNull();
    act(() => c.current().addAttachments([part(3)]));
    expect(c.current()).toMatchObject({ attachmentProblem: "total_too_large", canSend: false });
  });

  it("takes a File as an AttachmentInput and sends attachments without text", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const photo = new File([new Uint8Array([1, 2, 3, 4])], "photo.png", { type: "image/png" });
    const raw = { name: "raw.bin", data: new Uint8Array(2) };
    const blob = { name: "notes.txt", data: new Blob(["hi"], { type: "text/plain" }) };
    act(() => c.current().addAttachments([photo, raw, blob]));
    expect(c.current().attachments).toEqual([
      { name: "photo.png", data: photo, mediaType: "image/png" },
      { name: "raw.bin", data: raw.data, mediaType: "application/octet-stream" },
      { name: "notes.txt", data: blob.data, mediaType: "text/plain" },
    ]);
    expect(c.current().canSend).toBe(true);
    act(() => c.current().send());
    expect(c.current()).toMatchObject({ text: "", attachments: [] });
    expect(c.current().pending[0]).toMatchObject({
      text: "",
      state: "sending",
      attachments: [
        { name: "photo.png", mediaType: "image/png", size: 4 },
        { name: "raw.bin", mediaType: "application/octet-stream", size: 2 },
        { name: "notes.txt", mediaType: "text/plain", size: 2 },
      ],
    });
    await flush();
    const [message] = fake.ses("ses_1").send.mock.lastCall as [{ text: string; attachments: SentAttachment[] }];
    expect(message.text).toBe("");
    expect(message.attachments.map((a) => [a.name, a.mediaType, Array.from(a.data)])).toEqual([
      ["photo.png", "image/png", [1, 2, 3, 4]],
      ["raw.bin", "application/octet-stream", [0, 0]],
      ["notes.txt", "text/plain", [104, 105]],
    ]);
  });

  it("fails a send the server refuses for its attachments, and retries it with the same id and bytes", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    const send = fake.ses("ses_1").send;
    const refused = new PaddockError({ status: 400, code: "invalid_request", message: "bad attachment name" });
    send.mockRejectedValueOnce(refused);
    send.mockRejectedValueOnce(new PaddockConnectionError("offline"));
    const data = new Uint8Array([7, 7, 7]);
    act(() => c.current().setText("look"));
    act(() => c.current().addAttachments([{ name: "a.png", data, mediaType: "image/png" }]));
    act(() => c.current().send());
    await flush();
    expect(c.current().pending[0]).toMatchObject({ state: "failed", error: { code: refused.code } });
    const id = c.current().pending[0]!.messageId;
    act(() => c.current().retry(id));
    await flush(5_000);
    expect(send).toHaveBeenCalledTimes(3);
    for (const [o] of send.mock.calls as [{ text: string; messageId: string; attachments: SentAttachment[] }][]) {
      expect(o.text).toBe("look");
      expect(o.messageId).toBe(id);
      expect(o.attachments.map((a) => Array.from(a.data))).toEqual([Array.from(data)]);
    }
    expect(c.current().pending[0]).toMatchObject({ messageId: id, state: "sending" });
  });

  it("stays deleted after the store closes and a component mounts again", async () => {
    const s = capture(() => useSession());
    await render(scoped(s.Probe));
    fake.watch("ses_1").push(snapshot("ses_1"), synced, { kind: "end", reason: "deleted" });
    await flush();
    await act(async () => renderer!.update(h(PaddockProvider, { client }, null)));
    await flush(5000);
    await act(async () => renderer!.update(h(PaddockProvider, { client }, scoped(s.Probe))));
    await flush();
    expect(s.current().connection).toBe("deleted");
    expect(fake.ses("ses_1").watches).toHaveLength(1);
  });

  it("reopens the stores with a new client and keeps the drafts", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    act(() => c.current().setText("draft"));
    const other = new FakeClient();
    await act(async () => renderer!.update(h(PaddockProvider, { client: other.asClient() }, scoped(c.Probe))));
    await flush(5000);
    expect(other.ses("ses_1").watches).toHaveLength(1);
    expect(fake.watch("ses_1").closed).toBe(true);
    expect(c.current().text).toBe("draft");
  });

  it("retries a failed send through the new client after a client swap", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    await live();
    fake.ses("ses_1").send.mockRejectedValueOnce(new PaddockError({ status: 403, code: "forbidden", message: "no" }));
    act(() => c.current().setText("hi"));
    act(() => c.current().send());
    await flush();
    const id = c.current().pending[0]!.messageId;
    const other = new FakeClient();
    await act(async () => renderer!.update(h(PaddockProvider, { client: other.asClient() }, scoped(c.Probe))));
    act(() => c.current().retry(id));
    await flush();
    expect(fake.ses("ses_1").send).toHaveBeenCalledTimes(1);
    expect(other.ses("ses_1").send).toHaveBeenCalledWith({ messageId: id, text: "hi" });
  });

  it("cannot send to a deleted session", async () => {
    const c = capture(() => useComposer());
    await render(scoped(c.Probe));
    fake.watch("ses_1").push(snapshot("ses_1"), synced, { kind: "end", reason: "deleted" });
    await flush();
    act(() => c.current().setText("hi"));
    expect(c.current().canSend).toBe(false);
  });
});

describe("useComposer for a new session", () => {
  function newComposer(agentId: () => string, created: (id: string) => void) {
    return capture(() => useComposer({ agentId: agentId(), onSessionCreated: created }));
  }

  it("creates the session with the first message under one externalId, and hands the message to the new session", async () => {
    const created = vi.fn();
    const c = newComposer(() => "agt_1", created);
    const create = fake.agt("agt_1").create;
    let resolve: (v: unknown) => void = () => undefined;
    create.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    await render(h(c.Probe));
    act(() => c.current().setText("start"));
    act(() => c.current().send());
    const id = c.current().pending[0]!.messageId;
    expect(c.current().canSend).toBe(false);
    act(() => c.current().setText("again"));
    act(() => c.current().addAttachments([{ name: "a.txt", data: new Uint8Array(3) }]));
    act(() => c.current().send());
    await flush();
    expect(create).toHaveBeenCalledTimes(1);
    expect(create).toHaveBeenCalledWith({ externalId: id, message: { messageId: id, text: "start" } });
    await act(async () => resolve({ session: session("ses_new"), created: true, messageId: id }));
    await flush();
    expect(created).toHaveBeenCalledWith("ses_new");
    expect(c.current()).toMatchObject({ pending: [], text: "", attachments: [] });
    const tl = capture(() => useTimeline());
    const sc = capture(() => useComposer());
    await act(async () =>
      renderer!.update(
        h(PaddockProvider, { client }, h(SessionScope, { sessionId: "ses_new" }, h(tl.Probe), h(sc.Probe))),
      ),
    );
    expect(tl.current().entries).toEqual([{ kind: "pending", id }]);
    expect(sc.current().pending[0]).toMatchObject({ messageId: id, state: "sending" });
    fake
      .watch("ses_new")
      .push(snapshot("ses_new", { turns: [turn("t1", "0100", { items: [input(id, "t1", "0101")] })] }), synced);
    await flush();
    expect(tl.current().entries).toEqual([{ kind: "turn", id: "t1" }]);
    expect(sc.current().pending).toEqual([]);
  });

  it("creates the session with the first message's metadata and keeps it on the pending send", async () => {
    const c = newComposer(() => "agt_1", vi.fn());
    const create = fake.agt("agt_1").create;
    create.mockReturnValueOnce(new Promise(() => undefined));
    await render(h(c.Probe));
    act(() => c.current().setText("start"));
    act(() => c.current().send({ metadata: { source: "terminal" } }));
    const id = c.current().pending[0]!.messageId;
    expect(c.current().pending[0]).toMatchObject({ text: "start", metadata: { source: "terminal" } });
    await flush();
    expect(create).toHaveBeenCalledWith({
      externalId: id,
      message: { messageId: id, text: "start", metadata: { source: "terminal" } },
    });
  });

  it("creates one session when send runs twice before a render, with the text set in the same tick", async () => {
    const c = newComposer(() => "agt_1", vi.fn());
    const create = fake.agt("agt_1").create;
    create.mockReturnValueOnce(new Promise(() => undefined));
    await render(h(c.Probe));
    act(() => {
      c.current().setText("start");
      c.current().send();
      c.current().send();
    });
    await flush();
    expect(create).toHaveBeenCalledTimes(1);
    expect(create.mock.calls[0]![0]).toMatchObject({ message: { text: "start" } });
    expect(c.current().pending).toHaveLength(1);
  });

  it("retries a failed create with the same externalId and message id", async () => {
    const c = newComposer(() => "agt_1", vi.fn());
    const create = fake.agt("agt_1").create;
    create.mockRejectedValueOnce(new PaddockError({ status: 422, code: "unsupported", message: "x" }));
    await render(h(c.Probe));
    act(() => c.current().setText("start"));
    act(() => c.current().send());
    await flush();
    expect(c.current()).toMatchObject({ canSend: false, pending: [{ state: "failed" }] });
    create.mockResolvedValueOnce({ session: session("ses_new"), created: true, messageId: "x" });
    act(() => c.current().retry(c.current().pending[0]!.messageId));
    await flush();
    expect(create.mock.calls[0]![0]).toEqual(create.mock.calls[1]![0]);
  });

  it("retries a failed create through the new client after a client swap", async () => {
    const c = newComposer(() => "agt_1", vi.fn());
    const create = fake.agt("agt_1").create;
    create.mockRejectedValueOnce(new PaddockError({ status: 422, code: "unsupported", message: "x" }));
    await render(h(c.Probe));
    act(() => c.current().setText("start"));
    act(() => c.current().send());
    await flush();
    const other = new FakeClient();
    const otherCreate = other.agt("agt_1").create;
    otherCreate.mockResolvedValueOnce({ session: session("ses_new"), created: true, messageId: "x" });
    await act(async () => renderer!.update(h(PaddockProvider, { client: other.asClient() }, h(c.Probe))));
    act(() => c.current().retry(c.current().pending[0]!.messageId));
    await flush();
    expect(create).toHaveBeenCalledTimes(1);
    expect(otherCreate.mock.calls[0]![0]).toEqual(create.mock.calls[0]![0]);
  });

  it("ignores the result of a create on the agent it switched away from", async () => {
    const created = vi.fn();
    let agent = "agt_1";
    const c = newComposer(() => agent, created);
    let resolve: (v: unknown) => void = () => undefined;
    fake.agt("agt_1").create.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    await render(h(c.Probe));
    act(() => c.current().setText("start"));
    act(() => c.current().send());
    act(() => c.current().setText("next"));
    act(() => c.current().addAttachments([{ name: "a.txt", data: new Uint8Array(3) }]));
    agent = "agt_2";
    await act(async () => renderer!.update(h(PaddockProvider, { client }, h(c.Probe))));
    expect(c.current()).toMatchObject({ pending: [], text: "", attachments: [] });
    await act(async () => resolve({ session: session("ses_x"), created: true, messageId: "m" }));
    await flush();
    expect(created).not.toHaveBeenCalled();
  });

  it("discards a failed first message back to an empty new conversation", async () => {
    const c = newComposer(() => "agt_1", vi.fn());
    fake.agt("agt_1").create.mockRejectedValueOnce(new PaddockError({ status: 403, code: "forbidden", message: "x" }));
    await render(h(c.Probe));
    act(() => c.current().setText("start"));
    act(() => c.current().send());
    await flush();
    act(() => c.current().setText("meanwhile"));
    act(() => c.current().discard(c.current().pending[0]!.messageId));
    expect(c.current()).toMatchObject({ pending: [], error: null, text: "", attachments: [] });
    act(() => c.current().setText("again"));
    expect(c.current().canSend).toBe(true);
  });

  it("creates the session with the first message's attachments, the same on every attempt", async () => {
    const created = vi.fn();
    const c = newComposer(() => "agt_1", created);
    const create = fake.agt("agt_1").create;
    create.mockRejectedValueOnce(new PaddockConnectionError("offline"));
    create.mockResolvedValueOnce({ session: session("ses_new"), created: true, messageId: "x" });
    await render(h(c.Probe));
    const photo = new File([new Uint8Array([1, 2])], "photo.png", { type: "image/png" });
    act(() => c.current().addAttachments([photo]));
    expect(c.current().canSend).toBe(true);
    act(() => c.current().send());
    const id = c.current().pending[0]!.messageId;
    expect(c.current().pending[0]!.attachments).toEqual([{ name: "photo.png", mediaType: "image/png", size: 2 }]);
    await flush(5_000);
    expect(create).toHaveBeenCalledTimes(2);
    for (const [request] of create.mock.calls) {
      expect(request).toEqual({
        externalId: id,
        message: {
          messageId: id,
          text: "",
          attachments: [{ name: "photo.png", data: new Uint8Array([1, 2]), mediaType: "image/png" }],
        },
      });
    }
    expect(created).toHaveBeenCalledWith("ses_new");
  });
});

describe("useQuestionForm", () => {
  const questions = [
    {
      id: "q1",
      header: null,
      prompt: "Pick",
      options: [
        { id: "a", label: "A", description: null },
        { id: "b", label: "B", description: null },
      ],
      multiSelect: false,
      freeText: false,
    },
    {
      id: "q2",
      header: null,
      prompt: "Many",
      options: [
        { id: "x", label: "X", description: null },
        { id: "y", label: "Y", description: null },
      ],
      multiSelect: true,
      freeText: true,
    },
  ];

  it("answers a pending question from the summary, keeps the draft valid, and clears it after submit", async () => {
    const f = capture(() => useQuestionForm("qr_1"));
    await render(h(SessionScope, { sessionId: "ses_1" }, h(f.Probe)));
    expect(f.current()).toMatchObject({ state: undefined, questions: [], canSubmit: false });
    fake.watch("ses_1").push(
      snapshot("ses_1", {
        summary: summary({ pendingQuestions: [{ id: "qr_1", threadId: "sub", turnId: "ct", questions }] }),
      } as never),
      synced,
    );
    await flush();
    expect(f.current()).toMatchObject({ state: "pending", canSubmit: true });
    act(() => f.current().toggleOption("q1", "a"));
    act(() => f.current().toggleOption("q1", "b"));
    act(() => f.current().toggleOption("q2", "x"));
    act(() => f.current().toggleOption("q2", "y"));
    act(() => f.current().toggleOption("q2", "x"));
    act(() => f.current().setText("q1", "ignored"));
    act(() => f.current().setText("q2", "note"));
    act(() => f.current().toggleOption("q1", "nope"));
    expect(f.current().draft).toEqual({ q1: { optionIds: ["b"] }, q2: { optionIds: ["y"], text: "note" } });
    await act(() => f.current().submit());
    expect(fake.ses("ses_1").answer).toHaveBeenCalledWith("qr_1", {
      messageId: expect.stringMatching(/^msg_/),
      answers: { q1: { optionIds: ["b"] }, q2: { optionIds: ["y"], text: "note" } },
    });
    expect(f.current().draft).toEqual({});
  });

  it("clears a single choice when its option is toggled again, so the answer can be text only", async () => {
    const f = capture(() => useQuestionForm("qr_1"));
    await render(h(SessionScope, { sessionId: "ses_1" }, h(f.Probe)));
    const single = { ...questions[1]!, multiSelect: false };
    fake.watch("ses_1").push(
      snapshot("ses_1", {
        summary: summary({ pendingQuestions: [{ id: "qr_1", threadId: "main", turnId: "t1", questions: [single] }] }),
      } as never),
      synced,
    );
    await flush();
    act(() => f.current().toggleOption("q2", "x"));
    act(() => f.current().setText("q2", "my own"));
    expect(f.current().draft).toEqual({ q2: { optionIds: ["x"], text: "my own" } });
    act(() => f.current().toggleOption("q2", "x"));
    expect(f.current().draft).toEqual({ q2: { optionIds: [], text: "my own" } });
    act(() => f.current().setText("q2", ""));
    expect(f.current().draft).toEqual({ q2: { optionIds: [], text: "" } });
  });

  it("does not re-render on a session frame that leaves the question unchanged", async () => {
    let renders = 0;
    function Form() {
      useQuestionForm("qr_1");
      renders++;
      return null;
    }
    await render(h(SessionScope, { sessionId: "ses_1" }, h(Form)));
    const pendingQuestions = () => [{ id: "qr_1", threadId: "sub", turnId: "ct", questions }];
    const watch = fake.watch("ses_1");
    watch.push(snapshot("ses_1", { summary: summary({ pendingQuestions: pendingQuestions() }) } as never), synced);
    await flush();
    const before = renders;
    watch.push({
      kind: "session",
      session: {
        ...snapshot("ses_1"),
        summary: summary({ running: true, pendingQuestions: pendingQuestions() }),
      } as never,
      cursor: "c",
    });
    await flush();
    expect(renders).toBe(before);
  });

  it("keeps the state from the watch on question_not_pending", async () => {
    const f = capture(() => useQuestionForm("qr_1"));
    await render(h(SessionScope, { sessionId: "ses_1" }, h(f.Probe)));
    fake.watch("ses_1").push(
      snapshot("ses_1", {
        summary: summary({ pendingQuestions: [{ id: "qr_1", threadId: "main", turnId: "t1", questions }] }),
      } as never),
      synced,
    );
    await flush();
    const gone = new PaddockError({ status: 409, code: "conflict", reason: "question_not_pending", message: "x" });
    fake.ses("ses_1").answer.mockRejectedValueOnce(gone);
    await act(() => f.current().dismiss());
    expect(f.current()).toMatchObject({
      error: { code: "conflict", reason: "question_not_pending" },
      state: "pending",
      submitting: false,
    });
  });
});

describe("useAgent and useSessions", () => {
  it("follows the agent alone with useAgent", async () => {
    const a = capture(() => useAgent("agt_1"));
    await render(h(a.Probe));
    const agent = { id: "agt_1" } as never;
    fake.agentWatch("agt_1").push({ kind: "snapshot", agent, cursor: "c" }, { kind: "synced", cursor: "c" });
    await flush();
    expect(a.current()).toMatchObject({ connection: "live", agent });
    expect(fake.sessionsWatch.connections).toHaveLength(0);
  });

  it("reports the original token refusal when an agent's live watch expires", async () => {
    const a = capture(() => useAgent("agt_1"));
    await render(h(a.Probe));
    const watch = fake.agentWatch("agt_1");
    watch.push({ kind: "snapshot", agent: { id: "agt_1" } as never, cursor: "c" }, { kind: "synced", cursor: "c" });
    await flush();
    expect(a.current().connection).toBe("live");
    const refusal = new PaddockError({ status: 403, code: "forbidden", message: "Access revoked", retryable: false });
    fake.token.mockRejectedValue(refusal);
    watch.connections[0]!.send("end", { reason: "token_expired" });
    await flush(10_000);
    expect(a.current()).toMatchObject({ connection: "error", retryInMs: null, agent: { id: "agt_1" } });
    expect(a.current().error).toBe(refusal);
    expect(fake.token).toHaveBeenCalledTimes(2);
    expect(fake.server.requests).toHaveLength(1);
  });

  const newest = (n: number, first = n) =>
    Array.from({ length: n }, (_, i) =>
      session(`ses_${first - i}`, { createdAt: new Date(1_800_000_000_000 + (first - i) * 1000).toISOString() }),
    );

  it("reads a list to its end from an effect, 50 sessions more each time", async () => {
    const l = capture(() => {
      const list = useSessions("agt_1");
      useEffect(() => {
        if (!list.loading && !list.loadingMore && list.hasMore) void list.loadMore();
      }, [list]);
      return list;
    });
    fake.agentSessions = newest(230);
    await render(h(l.Probe));
    await flush();
    const { connections } = fake.sessionsWatch;
    expect(connections.map((c) => c.request.query.limit)).toEqual(["50", "100", "150", "200", "250"]);
    expect(connections.map((c) => c.closed)).toEqual([true, true, true, true, false]);
    expect(l.current()).toMatchObject({ loading: false, loadingMore: false, hasMore: false, error: null });
    expect(l.current().sessions).toHaveLength(230);
  });

  it("lists an agent's sessions and keeps the list live from the agent's session watch", async () => {
    const l = capture(() => useSessions("agt_1", { order: "createdAt" }));
    fake.agentSessions = [session("ses_2", { createdAt: "2026-01-02T00:00:00Z" }), session("ses_1")];
    await render(h(l.Probe));
    await flush();
    expect(l.current().loading).toBe(false);
    expect(l.current().sessions.map((s) => s.id)).toEqual(["ses_2", "ses_1"]);
    expect(fake.sessionsWatch.connections[0]?.request.path).toBe("/agents/agt_1/sessions/watch");
    fake.sessionsWatch.push(
      { kind: "session", session: session("ses_3", { createdAt: "2026-01-03T00:00:00Z" }), cursor: "p2" },
      { kind: "sessionDeleted", sessionId: "ses_1", agentId: "agt_1", cursor: "p3" },
      {
        kind: "session",
        session: session("ses_2", { createdAt: "2026-01-02T00:00:00Z", metadata: { t: "x" } }),
        cursor: "p4",
      },
    );
    await flush();
    expect(l.current().sessions.map((s) => [s.id, s.metadata])).toEqual([
      ["ses_3", {}],
      ["ses_2", { t: "x" }],
    ]);
  });

  it("keeps the list on the screen while loadMore() reads 50 more than it shows, for all who call it", async () => {
    const l = capture(() => useSessions("agt_1"));
    fake.agentSessions = newest(100);
    await render(h(l.Probe));
    await flush();
    const added = newest(10, 110);
    fake.agentSessions = [...added, ...fake.agentSessions];
    fake.sessionsWatch.push(...added.map((s) => ({ kind: "session" as const, session: s, cursor: "p2" })));
    await flush();
    expect(l.current().sessions).toHaveLength(60);
    let read = 0;
    act(() => {
      for (let i = 0; i < 2; i++)
        void l
          .current()
          .loadMore()
          .then(() => read++);
    });
    expect(l.current()).toMatchObject({ loadingMore: true, loading: false });
    expect(l.current().sessions).toHaveLength(60);
    await flush();
    expect(fake.sessionsWatch.connections.map((c) => c.request.query.limit)).toEqual(["50", "110"]);
    expect(l.current()).toMatchObject({ loadingMore: false, hasMore: false });
    expect(l.current().sessions).toHaveLength(110);
    expect(read).toBe(2);
  });

  const paths = ["/sessions/{sessionId}/watch", "/agents/{agentId}/watch", "/agents/{agentId}/sessions/watch"];

  async function renderAll() {
    const reasons: (string | undefined)[] = [];
    const noted = <T extends { error: Error | null }>(hook: T) => (reasons.push(hook.error?.message), hook);
    const ses = capture(() => noted(useSession()));
    const own = capture(() => noted(useAgent()));
    const agt = capture(() => noted(useAgent("agt_1")));
    const list = capture(() => noted(useSessions("agt_1")));
    fake.agentSessions = [session("ses_1")];
    const agent = { id: "agt_1" } as never;
    fake.watch("ses_1").push(snapshot("ses_1"), synced);
    fake.agentWatch("agt_1").push({ kind: "snapshot", agent, cursor: "c" }, { kind: "synced", cursor: "c" });
    const scoped = h(SessionScope, { sessionId: "ses_1" }, h(ses.Probe), h(own.Probe));
    await render(h(Fragment, null, scoped, h(agt.Probe), h(list.Probe)));
    await flush();
    const expectAll = (want: object) => {
      for (const hook of [ses, own, agt, list]) expect(hook.current()).toMatchObject(want);
    };
    return { list, reasons, expectAll };
  }

  const refused = (message: string) => Promise.reject(new Error(message));
  it.each<[string, string, (away: () => boolean) => Partial<PaddockClientOptions>]>([
    [
      "the token route answers 500",
      "paddock token: 500",
      (away) => ({ token: () => (away() ? refused("paddock token: 500") : fake.token()) }),
    ],
    [
      "nothing answers at the address of the server",
      "fetch failed",
      (away) => ({ fetch: (...request) => (away() ? refused("fetch failed") : fake.server.fetch(...request)) }),
    ],
    [
      "another server answers at the address",
      "the stream ended",
      (away) => ({ fetch: async (...request) => (away() ? new Response("a page") : fake.server.fetch(...request)) }),
    ],
  ])("says why while %s, and goes on by itself", async (_name, message, options) => {
    let away = true;
    client = fake.asClient(options(() => away));
    const { list, reasons, expectAll } = await renderAll();
    const error: unknown = { message: expect.stringContaining(message) };
    expectAll({ connection: "connecting", error });
    reasons.length = 0;
    await flush(5_000);
    expectAll({ connection: "connecting", error });
    expect(reasons).not.toContain(undefined);
    expect(list.current()).toMatchObject({ loading: true, sessions: [] });
    away = false;
    await flush(10_000);
    expectAll({ connection: "live", retryInMs: null, error: null });
    expect(list.current()).toMatchObject({ loading: false, sessions: [{ id: "ses_1" }] });
  });

  it("gives no reason for a short break, and one from the first attempt that fails, with the data kept", async () => {
    const { list, expectAll } = await renderAll();
    const watches = [fake.watch("ses_1"), fake.agentWatch("agt_1"), fake.sessionsWatch];
    const back = () => watches.slice(0, 2).forEach((w) => w.push(synced));
    expectAll({ connection: "live", error: null });
    for (let breaks = 0; breaks < 2; breaks++) {
      watches.forEach((w) => w.drop());
      await flush();
      expectAll({ connection: "reconnecting", error: null });
      await flush(1_300);
      back();
      await flush();
      expectAll({ connection: "live", retryInMs: null, error: null });
    }

    for (const path of paths) fake.server.script("GET", path, { network: true });
    watches.forEach((w) => w.drop());
    await flush(3_000);
    expectAll({ connection: "reconnecting", error: { message: expect.stringContaining("fetch failed") as string } });
    expect(list.current()).toMatchObject({ loading: false, sessions: [{ id: "ses_1" }] });
    await flush(6_000);
    back();
    await flush();
    expectAll({ connection: "live", retryInMs: null, error: null });
  });

  it("keeps the list and says so when the agent is deleted, also after the store closes", async () => {
    const { list } = await renderAll();
    fake.sessionsWatch.connections[0]!.send("end", { reason: "deleted" });
    await flush();
    await act(async () => renderer!.update(h(PaddockProvider, { client }, null)));
    await flush(5000);
    await act(async () => renderer!.update(h(PaddockProvider, { client }, h(list.Probe))));
    await flush();
    expect(list.current()).toMatchObject({ connection: "deleted", hasMore: false, sessions: [{ id: "ses_1" }] });
    expect(fake.sessionsWatch.connections).toHaveLength(1);
  });

  it("comes back by itself when the network was away for seconds, at the start and later", async () => {
    const l = capture(() => useSessions("agt_1"));
    fake.agentSessions = [session("ses_1")];
    const path = "/agents/{agentId}/sessions/watch";
    fake.server.script("GET", path, { network: true }, { network: true }, { network: true });
    await render(h(l.Probe));
    await flush();
    expect(l.current()).toMatchObject({ loading: true, connection: "connecting" });
    await flush(5_000);
    expect(l.current()).toMatchObject({ loading: false, error: null });
    expect(l.current().sessions.map((s) => s.id)).toEqual(["ses_1"]);

    fake.server.script("GET", path, { network: true });
    fake.sessionsWatch.drop();
    await flush(15_000);
    expect(fake.sessionsWatch.connections[1]?.request.query.since).toBe("p1");
    fake.sessionsWatch.push({ kind: "sessionDeleted", sessionId: "ses_1", agentId: "agt_1", cursor: "p2" });
    await flush();
    expect(l.current()).toMatchObject({ sessions: [], error: null });
  });

  it.each([
    ["loadMore", 100],
    ["reconnect", 50],
  ] as const)("stops when the server refuses more, and reads again with %s()", async (again, shown) => {
    const l = capture(() => useSessions("agt_1"));
    fake.agentSessions = newest(100);
    await render(h(l.Probe));
    await flush();
    fake.server.script("GET", "/agents/{agentId}/sessions/watch", errorReply(403, "forbidden"));
    await act(() => l.current().loadMore());
    expect(l.current()).toMatchObject({ connection: "error", loadingMore: false, hasMore: true });
    expect(l.current().error).toMatchObject({ status: 403 });
    expect(l.current().sessions).toHaveLength(50);
    await act(async () => void l.current()[again]());
    await flush();
    expect(l.current()).toMatchObject({ connection: "live", loading: false, loadingMore: false, error: null });
    expect(l.current().sessions).toHaveLength(shown);
  });

  it("passes the order to the list", async () => {
    const l = capture(() => useSessions("agt_1", { order: "lastActivityAt" }));
    fake.agentSessions = [session("ses_1")];
    await render(h(l.Probe));
    await flush();
    expect(fake.sessionsWatch.connections[0]?.request.query).toEqual({ order: "lastActivityAt", limit: "50" });
    expect(l.current().sessions.map((s) => s.id)).toEqual(["ses_1"]);
  });

  it("gives reconnect() from useAgent and useSessions, each resuming its watch from its cursor", async () => {
    const a = capture(() => useAgent("agt_1"));
    const l = capture(() => useSessions("agt_1"));
    await render(h(Fragment, null, h(a.Probe), h(l.Probe)));
    fake
      .agentWatch("agt_1")
      .push({ kind: "snapshot", agent: { id: "agt_1" } as never, cursor: "a1" }, { kind: "synced", cursor: "a1" });
    await flush();
    act(() => {
      a.current().reconnect();
      l.current().reconnect();
    });
    await flush();
    const agentWatches = fake.agt("agt_1").watches;
    expect(agentWatches).toHaveLength(2);
    expect(agentWatches[1]?.request.query.since).toBe("a1");
    expect(fake.sessionsWatch.connections).toHaveLength(2);
    expect(fake.sessionsWatch.connections[1]?.request.query.since).toBe("p1");
  });

  it("takes the agent of the scoped session", async () => {
    const a = capture(() => useAgent());
    await render(h(SessionScope, { sessionId: "ses_1" }, h(a.Probe)));
    expect(a.current().connection).toBe("connecting");
    fake.watch("ses_1").push(snapshot("ses_1"), synced);
    await flush();
    expect(fake.agt("agt_1").watches).toHaveLength(1);
  });

  it("releases the old agent's session follow and opens the new one when the agent changes", async () => {
    let agent = "agt_1";
    const l = capture(() => useSessions(agent));
    fake.agentSessions = [session("ses_1")];
    await render(h(l.Probe));
    await flush();
    expect(fake.sessionsWatch.connections[0]?.request.path).toBe("/agents/agt_1/sessions/watch");
    agent = "agt_2";
    fake.agentSessions = [session("ses_2", { agentId: "agt_2" })];
    await act(async () => renderer!.update(h(PaddockProvider, { client }, h(l.Probe))));
    await flush();
    expect(fake.sessionsWatch.connections[1]?.request.path).toBe("/agents/agt_2/sessions/watch");
    expect(l.current().sessions.map((s) => s.id)).toEqual(["ses_2"]);
    await flush(closeDelayMs);
    expect(fake.sessionsWatch.connections[0]?.closed).toBe(true);
    expect(fake.sessionsWatch.connections[1]?.closed).toBe(false);
  });

  it("sets an error and sends nothing for an empty agent id", async () => {
    const l = capture(() => useSessions(""));
    await render(h(l.Probe));
    await flush();
    expect(l.current().error).not.toBeNull();
    expect(l.current().loading).toBe(false);
    expect(fake.sessionsWatch.connections).toHaveLength(0);
  });
});

describe("usage hooks", () => {
  const usageOf = (n: number) => ({
    rows: [{ usage: { inputTokens: 10 * n, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 }, requests: n }],
  });

  it("useSessionUsage reads again when a turn of the session ends, and not while it runs", async () => {
    let ended = 0;
    fake.server.on("GET", "/sessions/{sessionId}/usage", () => ({ body: usageOf(ended) }));
    const u = capture(() => useSessionUsage("ses_1"));
    await render(h(u.Probe));
    const watch = fake.watch("ses_1");
    watch.push(snapshot("ses_1"), synced);
    await flush();
    expect(u.current()).toMatchObject({ loading: false, error: null, usage: { rows: [{ requests: 0 }] } });
    const reads = () => fake.server.requests.filter((r) => r.path.endsWith("/usage")).length;
    expect(reads()).toBe(1);
    watch.push({ kind: "turn", turn: header(turn("t1", "0100", { state: "running", endedAt: null })), cursor: "c1" });
    await flush();
    expect(reads()).toBe(1);
    ended = 1;
    watch.push({ kind: "turn", turn: header(turn("t1", "0100", { state: "completed" })), cursor: "c2" });
    await flush();
    expect(reads()).toBe(2);
    expect(u.current().usage).toMatchObject({ rows: [{ requests: 1 }] });
    watch.push({ kind: "turn", turn: header(turn("t1", "0100", { state: "completed" })), cursor: "c3" });
    await flush();
    expect(reads()).toBe(2);
  });

  it("useSessionUsage reads again when the snapshot holds a turn that ended after its first read", async () => {
    let ended = 0;
    fake.server.on("GET", "/sessions/{sessionId}/usage", () => ({ body: usageOf(ended) }));
    const u = capture(() => useSessionUsage("ses_1"));
    await render(h(u.Probe));
    await flush();
    const reads = () => fake.server.requests.filter((r) => r.path.endsWith("/usage")).length;
    expect(reads()).toBe(1);
    expect(u.current().usage).toMatchObject({ rows: [{ requests: 0 }] });
    ended = 1;
    const watch = fake.watch("ses_1");
    watch.push(snapshot("ses_1", { turns: [turn("t1", "0100", { state: "completed" })] }), synced);
    await flush();
    expect(reads()).toBe(2);
    expect(u.current().usage).toMatchObject({ rows: [{ requests: 1 }] });
  });

  it("reads once for a query written inline, a new object on each render, and again when one of its values changes", async () => {
    fake.server.on("GET", "/agents/{agentId}/usage", () => ({ body: usageOf(2) }));
    let bucket: "day" | "hour" = "day";
    const u = capture(() => useAgentUsage("agt_1", { bucket, group: ["model"] }));
    const reads = () => fake.server.requests.filter((r) => r.path.endsWith("/usage")).map((r) => r.query.bucket);
    const again = () => act(async () => renderer!.update(h(PaddockProvider, { client }, h(u.Probe))));
    await render(h(u.Probe));
    await flush();
    await again();
    await flush();
    expect(reads()).toEqual(["day"]);
    bucket = "hour";
    await again();
    await flush();
    expect(reads()).toEqual(["day", "hour"]);
  });

  it("keeps the last answer and sets error when a read fails; refresh reads again", async () => {
    let fail = false;
    fake.server.on("GET", "/agents/{agentId}/usage", () =>
      fail
        ? { status: 403, body: { error: { code: "forbidden", message: "no usage:read", details: {} } } }
        : { body: usageOf(2) },
    );
    const u = capture(() => useAgentUsage("agt_1", { from: "2026-12-01T00:00:00Z" }));
    await render(h(u.Probe));
    await flush();
    expect(u.current().usage).toMatchObject({ rows: [{ requests: 2 }] });
    expect(fake.server.requests.find((r) => r.path.endsWith("/usage"))?.query).toEqual({
      from: "2026-12-01T00:00:00Z",
    });
    fail = true;
    await act(async () => u.current().refresh());
    await flush();
    expect(u.current().usage).toMatchObject({ rows: [{ requests: 2 }] });
    const err = u.current().error;
    expect(PaddockError.is(err) && err.code).toBe("forbidden");
  });
});
