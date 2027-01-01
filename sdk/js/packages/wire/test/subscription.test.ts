// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PaddockError } from "../src/errors.js";
import { idleTimeoutMs, maxReconnectMs, minReconnectMs, reconnectDelay } from "../src/loop.js";
import { SseParser } from "../src/sse.js";
import { type ConnectionUpdate, type EndUpdate, type StreamSpec, Subscription } from "../src/subscription.js";
import { Transport, type TransportConfig } from "../src/transport.js";
import { FakeServer, errorReply } from "../testing/index.js";

type Frame = { kind: string; [field: string]: unknown };
type Update = Frame | ConnectionUpdate | EndUpdate;

const path = "/sessions/{sessionId}/watch";

function setup(config: Partial<TransportConfig> = {}) {
  const fake = new FakeServer();
  fake.sse(path);
  const transport = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fake.fetch,
    random: () => 0.5,
    ...config,
  });
  const open = (more: Partial<StreamSpec<Update>> = {}) =>
    new Subscription<Update>(transport, {
      path: "/sessions/ses_1/watch",
      resumeParam: "since",
      decode: (frame) => ({ ...(JSON.parse(frame.data) as object), kind: frame.event }),
      lifecycle: true,
      ...more,
    });
  return { fake, transport, open };
}

function pull<T>(sub: AsyncIterable<T>) {
  const it = sub[Symbol.asyncIterator]();
  return () => it.next();
}

async function value<T>(p: Promise<IteratorResult<T>>): Promise<T> {
  const r = await p;
  if (r.done) throw new Error("the subscription ended");
  return r.value;
}

const told = (state: string, retryInMs: number | null): unknown =>
  expect.objectContaining({ kind: "connection", state, retryInMs });
const connecting = told("connecting", null);
const opened = told("open", null);
const reconnecting = (ms: number) => told("reconnecting", ms);

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

describe("SseParser", () => {
  it("parses events split across chunks and line endings", () => {
    const p = new SseParser();
    expect(p.push('event: item\r\nid: c1\r\ndata: {"a"')).toEqual([]);
    expect(p.push(":1}\r")).toEqual([]);
    expect(p.push("\n\r\n: keep-alive\n\nevent: x\ndata: a\ndata: b\n\ndata: plain\n\n")).toEqual([
      { event: "item", id: "c1", data: '{"a":1}' },
      { event: "x", id: null, data: "a\nb" },
      { event: "message", id: null, data: "plain" },
    ]);
  });

  it("gives the same frames wherever the stream is cut", () => {
    const text = "event: item\r\nid: c1\r\ndata: a\r\n\r\n: keep-alive\n\ndata: b\rdata: c\r\rdata: d\n\n";
    const frames = [
      { event: "item", id: "c1", data: "a" },
      { event: "message", id: null, data: "b\nc" },
      { event: "message", id: null, data: "d" },
    ];
    for (let at = 0; at <= text.length; at++) {
      const p = new SseParser();
      expect([...p.push(text.slice(0, at)), ...p.push(""), ...p.push(text.slice(at))]).toEqual(frames);
    }
    const p = new SseParser();
    expect([...text].flatMap((c) => p.push(c))).toEqual(frames);
  });

  it("reads a message of 8 MB in pieces of 11 KB within a second", { timeout: 1000 }, () => {
    const data = "x".repeat(8 << 20);
    const text = `event: snapshot\ndata: ${data}\n\n`;
    const p = new SseParser();
    const frames = [];
    for (let at = 0; at < text.length; at += 11 << 10) frames.push(...p.push(text.slice(at, at + (11 << 10))));
    expect(frames).toEqual([{ event: "snapshot", id: null, data }]);
  });
});

describe("reconnectDelay", () => {
  it("grows from 0.5 s to 30 s with jitter inside the bounds", () => {
    expect([0, 1, 2, 3, 4, 5, 6, 7, 20].map((n) => reconnectDelay(n, () => 0.5))).toEqual([
      500, 1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000,
    ]);
    for (const r of [0, 0.999]) {
      for (let n = 0; n < 12; n++) {
        const ms = reconnectDelay(n, () => r);
        expect(ms).toBeGreaterThanOrEqual(minReconnectMs);
        expect(ms).toBeLessThanOrEqual(maxReconnectMs);
      }
    }
  });
});

describe("subscription", () => {
  it("resumes a dropped connection from the last cursor and moves the cursor only on frames with one", async () => {
    const { fake, open } = setup();
    const sub = open({ query: { turns: 5 } });
    const next = pull(sub);
    expect(sub.state).toBe("connecting");
    expect(await value(next())).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
    expect(sub.state).toBe("open");
    const c0 = await fake.connection(0);
    expect(c0.request.query).toEqual({ turns: "5" });
    expect(c0.request.headers.accept).toBe("text/event-stream");
    expect(c0.request.headers.authorization).toBe("Bearer pdk_test");
    expect(c0.request.headers["paddock-client"]).toBe("test");
    c0.send("snapshot", { cursor: "c1" }, "c1");
    c0.send("synced", { cursor: "c2" }, "c2");
    c0.send("delta", { append: "x", cursor: null });
    expect(await value(next())).toMatchObject({ kind: "snapshot" });
    expect(await value(next())).toMatchObject({ kind: "synced" });
    expect(await value(next())).toMatchObject({ kind: "delta" });
    expect(sub.cursor).toBe("c2");
    c0.drop();
    expect(await value(next())).toEqual(reconnecting(500));
    expect(sub.state).toBe("reconnecting");
    const reconnected = next();
    await vi.advanceTimersByTimeAsync(500);
    expect(await value(reconnected)).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
    const c1 = await fake.connection(1);
    expect(c1.request.query).toEqual({ turns: "5", since: "c2" });
    c1.send("synced", { cursor: "c3" }, "c3");
    expect(await value(next())).toMatchObject({ kind: "synced", cursor: "c3" });
    expect(sub.cursor).toBe("c3");
    sub.close();
  });

  it("reconnect() drops an open connection and resumes from the last cursor at once, with no duplicate frames", async () => {
    const { fake, open } = setup();
    const sub = open({ query: { turns: 5 } });
    const next = pull(sub);
    await next();
    await next();
    const c0 = await fake.connection(0);
    c0.send("snapshot", { cursor: "c1" }, "c1");
    c0.send("item", { cursor: "c2" }, "c2");
    expect(await value(next())).toMatchObject({ kind: "snapshot" });
    expect(await value(next())).toMatchObject({ kind: "item", cursor: "c2" });
    sub.reconnect();
    expect(await value(next())).toEqual(reconnecting(0));
    expect(await value(next())).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
    expect(c0.closed).toBe(true);
    const c1 = await fake.connection(1);
    expect(c1.request.query).toEqual({ turns: "5", since: "c2" });
    expect(fake.connections).toHaveLength(2);
    c1.send("item", { cursor: "c3" }, "c3");
    expect(await value(next())).toMatchObject({ kind: "item", cursor: "c3" });
    expect(sub.cursor).toBe("c3");
    sub.close();
  });

  it("reconnect() cuts a backoff wait short and does not grow the backoff", async () => {
    const { fake, open } = setup();
    const sub = open();
    const next = pull(sub);
    await next();
    await next();
    const c0 = await fake.connection(0);
    c0.send("synced", { cursor: "c1" }, "c1");
    await next();
    c0.drop();
    expect(await value(next())).toEqual(reconnecting(500));
    const pending = next();
    sub.reconnect();
    expect(await value(pending)).toEqual(reconnecting(0));
    expect(await value(next())).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
    const c1 = await fake.connection(1);
    expect(c1.request.query).toEqual({ since: "c1" });
    c1.drop();
    expect(await value(next())).toEqual(reconnecting(1000));
    sub.close();
  });

  it("ignores reconnect() after close()", async () => {
    const { fake, open } = setup();
    const sub = open();
    const next = pull(sub);
    await next();
    await next();
    sub.close();
    sub.reconnect();
    expect(await value(next())).toEqual({ kind: "end", reason: "closed" });
    expect(fake.connections).toHaveLength(1);
  });

  it("starts from the given cursor and resumes with Last-Event-ID when the stream has no resume parameter", async () => {
    const { fake, transport } = setup();
    const sub = new Subscription<Update>(transport, {
      path: "/sessions/ses_1/watch",
      cursor: "41",
      decode: (frame) => ({ kind: frame.event }),
      lifecycle: true,
    });
    const next = pull(sub);
    await next();
    await next();
    const c0 = await fake.connection(0);
    expect(c0.request.query).toEqual({});
    expect(c0.request.headers["last-event-id"]).toBe("41");
    sub.close();
  });

  it("backs off from 0.5 s to 30 s and reconnects only when the wait is over", async () => {
    const { fake, open } = setup();
    const unavailable = errorReply(503, "unavailable", { retryable: true });
    fake.script("GET", path, ...Array.from({ length: 8 }, () => unavailable));
    const next = pull(open());
    expect(await value(next())).toEqual(connecting);
    for (const ms of [500, 1000, 2000, 4000, 8000, 16000, 30000, 30000]) {
      expect(await value(next())).toEqual(reconnecting(ms));
      const before = fake.requests.length;
      const pending = next();
      await vi.advanceTimersByTimeAsync(ms - 1);
      expect(fake.requests.length).toBe(before);
      await vi.advanceTimersByTimeAsync(1);
      expect(await value(pending)).toEqual(connecting);
    }
    expect(await value(next())).toEqual(opened);
    expect(fake.connections).toHaveLength(1);
  });

  it("resets the backoff only after a connection was stable", async () => {
    const { fake, open } = setup();
    const unavailable = errorReply(503, "unavailable", { retryable: true });
    fake.script("GET", path, unavailable, unavailable);
    const next = pull(open());
    await next();
    for (const ms of [500, 1000]) {
      expect(await value(next())).toEqual(reconnecting(ms));
      const pending = next();
      await vi.advanceTimersByTimeAsync(ms);
      await pending;
    }
    expect(await value(next())).toEqual(opened);
    (await fake.connection(0)).drop();
    expect(await value(next())).toEqual(reconnecting(2000));
    let pending = next();
    await vi.advanceTimersByTimeAsync(2000);
    await pending;
    expect(await value(next())).toEqual(opened);
    const c1 = await fake.connection(1);
    for (let t = 0; t < 2; t++) {
      await vi.advanceTimersByTimeAsync(15_000);
      c1.comment();
    }
    await vi.advanceTimersByTimeAsync(1_000);
    c1.drop();
    expect(await value(next())).toEqual(reconnecting(500));
    pending = next();
    await vi.advanceTimersByTimeAsync(500);
    await pending;
  });

  it("reconnects after 45 s with no data, and keep-alive comments hold the connection", async () => {
    const { fake, open } = setup();
    const next = pull(open());
    await next();
    await next();
    const c0 = await fake.connection(0);
    const pending = next();
    await vi.advanceTimersByTimeAsync(idleTimeoutMs - 5_000);
    c0.comment();
    await vi.advanceTimersByTimeAsync(idleTimeoutMs - 5_000);
    expect(c0.closed).toBe(false);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(await value(pending)).toEqual(reconnecting(500));
    expect(c0.closed).toBe(true);
    const again = next();
    await vi.advanceTimersByTimeAsync(500);
    expect(await value(again)).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
    expect(fake.connections).toHaveLength(2);
  });

  it("throws a 403 from the iterator without retrying", async () => {
    const { fake, open } = setup();
    fake.script("GET", path, errorReply(403, "forbidden"));
    const sub = open();
    const next = pull(sub);
    await next();
    const err = await next().catch((e: unknown) => e);
    expect(PaddockError.is(err)).toBe(true);
    expect(err).toMatchObject({ status: 403, code: "forbidden" });
    expect(sub.state).toBe("ended");
    expect(fake.requests).toHaveLength(1);
    expect(await next()).toEqual({ done: true, value: undefined });
  });

  it("throws a 404 and a 400 from the iterator", async () => {
    for (const reply of [
      errorReply(404, "not_found"),
      errorReply(400, "invalid_request", { details: { field: "since" } }),
    ]) {
      const { fake, open } = setup();
      fake.script("GET", path, reply);
      const next = pull(open({ cursor: "bad" }));
      await next();
      await expect(next()).rejects.toSatisfy(PaddockError.is);
    }
  });

  it("gets a fresh credential on a 401 and throws a second 401", async () => {
    const renew = vi.fn();
    const { fake, open } = setup({ renew });
    const unauthorized = errorReply(401, "unauthenticated", { reason: "expired" });
    fake.script("GET", path, unauthorized, unauthorized);
    const next = pull(open());
    await next();
    await expect(next()).rejects.toMatchObject({ status: 401 });
    expect(renew).toHaveBeenCalledTimes(1);
    expect(renew).toHaveBeenCalledWith("pdk_test");
    expect(fake.requests).toHaveLength(2);
  });

  it("reconnects at once with a fresh credential on end token_expired, with no connection frames", async () => {
    let token = "tok_1";
    const renew = vi.fn(() => {
      token = "tok_2";
    });
    const fake = new FakeServer();
    fake.sse(path);
    const transport = new Transport({
      client: "test",
      baseUrl: fake.baseUrl,
      credential: () => token,
      renew,
      fetch: fake.fetch,
    });
    const sub = new Subscription<Update>(transport, {
      path: "/sessions/ses_1/watch",
      resumeParam: "since",
      decode: (frame) => ({ ...(JSON.parse(frame.data) as object), kind: frame.event }),
      lifecycle: true,
    });
    const next = pull(sub);
    await next();
    await next();
    const c0 = await fake.connection(0);
    c0.send("synced", { cursor: "c1" }, "c1");
    c0.send("end", { reason: "token_expired" });
    expect(await value(next())).toMatchObject({ kind: "synced" });
    const pending = next();
    const c1 = await fake.connection(1);
    expect(renew).toHaveBeenCalledTimes(1);
    expect(renew).toHaveBeenCalledWith("tok_1");
    expect(c1.request.headers.authorization).toBe("Bearer tok_2");
    expect(c1.request.query).toEqual({ since: "c1" });
    c1.send("synced", { cursor: "c2" }, "c2");
    expect(await value(pending)).toMatchObject({ kind: "synced", cursor: "c2" });
    expect(sub.state).toBe("open");
    sub.close();
  });

  it("throws a non-retryable renewal failure without reconnecting", async () => {
    const refusal = new PaddockError({
      status: 401,
      code: "unauthenticated",
      message: "Access revoked",
      retryable: false,
    });
    const renew = vi.fn().mockRejectedValue(refusal);
    const { fake, open } = setup({ renew });
    const sub = open();
    const next = pull(sub);
    await next();
    await next();
    (await fake.connection(0)).send("end", { reason: "token_expired" });
    await expect(next()).rejects.toBe(refusal);
    expect(sub.state).toBe("ended");
    expect(renew).toHaveBeenCalledTimes(1);
    expect(fake.requests).toHaveLength(1);
  });

  it.each([
    new Error("token endpoint down"),
    Object.assign(new Error("app error"), { status: 403, retryable: false }),
    new PaddockError({ status: 401, code: "unauthenticated", message: "Try again", retryable: true }),
  ])("retries a transient credential failure with backoff: %s", async (error) => {
    const credential = vi.fn(async () => "tok").mockRejectedValueOnce(error);
    const renew = vi.fn();
    const { fake, open } = setup({ credential, renew });
    const sub = open();
    const next = pull(sub);
    await next();
    expect(((await value(next())) as ConnectionUpdate).error).toBe(error);
    expect(fake.requests).toHaveLength(0);
    const pending = next();
    await vi.advanceTimersByTimeAsync(500);
    expect(await value(pending)).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
    expect(credential).toHaveBeenCalledTimes(2);
    expect(renew).not.toHaveBeenCalled();
    sub.close();
  });

  it("says why the last attempt failed until a connection is back, and gives no reason when an open one ends", async () => {
    const credential = vi.fn(async () => "tok").mockRejectedValueOnce(new Error("token: 500"));
    const { fake, open } = setup({ credential });
    fake.script("GET", path, { network: true }, { body: "a page of another server" });
    const sub = open();
    const seen: string[] = [];
    const reading = (async () => {
      for await (const u of sub) {
        seen.push(u.kind === "connection" ? `${String(u.state)}: ${(u as ConnectionUpdate).error?.message}` : u.kind);
      }
    })();
    await vi.advanceTimersByTimeAsync(500 + 1000 + 2000);
    const conn = await fake.connection(0);
    conn.send("synced", { cursor: "c1" }, "c1");
    await vi.advanceTimersByTimeAsync(0);
    fake.script("GET", path, { network: true });
    conn.drop();
    await vi.advanceTimersByTimeAsync(4000 + 8000);
    sub.close();
    await reading;
    const away = `GET /sessions/ses_1/watch: fetch failed`;
    const ended = `GET /sessions/ses_1/watch: the stream ended`;
    expect(seen).toEqual([
      "connecting: undefined",
      ...["reconnecting: token: 500", "connecting: token: 500"],
      ...[`reconnecting: ${away}`, `connecting: ${away}`, "open: undefined"],
      ...[`reconnecting: ${ended}`, `connecting: ${ended}`, "open: undefined", "synced"],
      ...["reconnecting: undefined", "connecting: undefined"],
      ...[`reconnecting: ${away}`, `connecting: ${away}`, "open: undefined", "end"],
    ]);
  });

  it("ends with deleted on the server's end frame", async () => {
    const { fake, open } = setup();
    const sub = open();
    const next = pull(sub);
    await next();
    await next();
    (await fake.connection(0)).send("end", { reason: "deleted" });
    expect(await value(next())).toEqual({ kind: "end", reason: "deleted" });
    expect(await next()).toEqual({ done: true, value: undefined });
    expect(sub.state).toBe("ended");
  });

  it("yields end closed on close() while a next() waits, then is done", async () => {
    const { fake, open } = setup();
    const sub = open();
    const next = pull(sub);
    await next();
    await next();
    const c0 = await fake.connection(0);
    const pending = next();
    sub.close();
    expect(await value(pending)).toEqual({ kind: "end", reason: "closed" });
    expect(await next()).toEqual({ done: true, value: undefined });
    expect(sub.state).toBe("ended");
    expect(c0.closed).toBe(true);
  });

  it("opens no connection once closed, also while the app still works on an update", async () => {
    const { fake, open } = setup();
    const sub = open();
    const next = pull(sub);
    expect(await value(next())).toEqual(connecting);
    sub.close();
    expect(await value(next())).toEqual({ kind: "end", reason: "closed" });
    expect(await next()).toMatchObject({ done: true });
    expect(fake.requests).toHaveLength(0);
  });

  it("yields end closed when its signal aborts, also during a backoff wait", async () => {
    const { fake, open } = setup();
    fake.script("GET", path, errorReply(503, "unavailable", { retryable: true }));
    const ctrl = new AbortController();
    const sub = open({ signal: ctrl.signal });
    const next = pull(sub);
    await next();
    expect(await value(next())).toEqual(reconnecting(500));
    const pending = next();
    ctrl.abort();
    expect(await value(pending)).toEqual({ kind: "end", reason: "closed" });
    expect(await next()).toMatchObject({ done: true });
    expect(fake.requests).toHaveLength(1);
  });

  it("closes the connection when the consumer breaks out of for await", async () => {
    const { fake, open } = setup();
    const sub = open();
    const seen: string[] = [];
    const done = (async () => {
      for await (const u of sub) {
        seen.push(u.kind);
        if (u.kind === "synced") break;
      }
    })();
    const c0 = await fake.connection(0);
    c0.send("synced", { cursor: "c1" }, "c1");
    await done;
    expect(seen).toEqual(["connection", "connection", "synced"]);
    expect(sub.state).toBe("ended");
    expect(c0.closed).toBe(true);
  });

  it("makes each subscribe call an independent stream", async () => {
    const { fake, open } = setup();
    const a = open();
    const b = open();
    const nextA = pull(a);
    const nextB = pull(b);
    await nextA();
    await nextA();
    await nextB();
    await nextB();
    expect(fake.connections).toHaveLength(2);
    const [ca, cb] = fake.connections;
    ca!.send("synced", { cursor: "a1" }, "a1");
    cb!.send("synced", { cursor: "b1" }, "b1");
    expect(await value(nextA())).toMatchObject({ cursor: "a1" });
    expect(await value(nextB())).toMatchObject({ cursor: "b1" });
    a.close();
    expect(await value(nextA())).toEqual({ kind: "end", reason: "closed" });
    expect(b.state).toBe("open");
    cb!.send("synced", { cursor: "b2" }, "b2");
    expect(await value(nextB())).toMatchObject({ cursor: "b2" });
    expect([a.cursor, b.cursor]).toEqual(["a1", "b2"]);
    b.close();
  });

  it("yields no connection or end frames for a stream that maps none", async () => {
    const { fake, transport } = setup();
    const sub = new Subscription<Frame>(transport, {
      path: "/sessions/ses_1/watch",
      decode: (frame) => ({ kind: frame.event }),
    });
    const next = pull(sub);
    const first = next();
    (await fake.connection(0)).send("resync", {});
    expect(await value(first)).toEqual({ kind: "resync" });
    sub.close();
    expect(await next()).toMatchObject({ done: true });
  });

  it("resets the backoff after a stable connection that ends with token_expired", async () => {
    const renew = vi.fn();
    const { fake, open } = setup({ renew });
    const unavailable = errorReply(503, "unavailable", { retryable: true });
    fake.script("GET", path, unavailable, unavailable);
    const next = pull(open());
    await next();
    for (const ms of [500, 1000]) {
      expect(await value(next())).toEqual(reconnecting(ms));
      const pending = next();
      await vi.advanceTimersByTimeAsync(ms);
      await pending;
    }
    expect(await value(next())).toEqual(opened);
    const c0 = await fake.connection(0);
    for (let t = 0; t < 2; t++) {
      await vi.advanceTimersByTimeAsync(15_000);
      c0.comment();
    }
    await vi.advanceTimersByTimeAsync(1_000);
    c0.send("end", { reason: "token_expired" });
    const pending = next();
    const c1 = await fake.connection(1);
    expect(renew).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(2_000);
    c1.drop();
    expect(await value(pending)).toEqual(reconnecting(500));
  });

  it("reconnects on an error the server marks retryable", async () => {
    const { fake, open } = setup();
    fake.script("GET", path, errorReply(429, "rate_limited"));
    const next = pull(open());
    await next();
    expect(await value(next())).toEqual(reconnecting(500));
    const pending = next();
    await vi.advanceTimersByTimeAsync(500);
    expect(await value(pending)).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
  });

  it("throws an error the server marks not retryable, a 5xx included", async () => {
    for (const reply of [
      errorReply(503, "unavailable", { reason: "sleeping", retryable: false }),
      errorReply(500, "internal", { retryable: false }),
    ]) {
      const { fake, open } = setup();
      fake.script("GET", path, reply);
      const next = pull(open());
      await next();
      await expect(next()).rejects.toSatisfy((e) => PaddockError.is(e) && !e.retryable);
      expect(fake.requests).toHaveLength(1);
    }
  });

  it("waits for Retry-After when it is longer than the backoff, capped at 30 s", async () => {
    const { fake, open } = setup();
    fake.script(
      "GET",
      path,
      errorReply(503, "unavailable", { retryable: true, retryAfter: "3" }),
      errorReply(429, "rate_limited", { retryAfter: "120" }),
    );
    const next = pull(open());
    await next();
    expect(await value(next())).toEqual(reconnecting(3000));
    let pending = next();
    await vi.advanceTimersByTimeAsync(2999);
    expect(fake.requests).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(await value(pending)).toEqual(connecting);
    expect(await value(next())).toEqual(reconnecting(maxReconnectMs));
    pending = next();
    await vi.advanceTimersByTimeAsync(maxReconnectMs - 1);
    expect(fake.requests).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(1);
    expect(await value(pending)).toEqual(connecting);
    expect(await value(next())).toEqual(opened);
  });

  it("reads state ended right after close(), also when never iterated", async () => {
    const { open } = setup();
    const idle = open();
    expect(idle.state).toBe("connecting");
    idle.close();
    expect(idle.state).toBe("ended");
    const sub = open();
    const next = pull(sub);
    await next();
    await next();
    expect(sub.state).toBe("open");
    sub.close();
    expect(sub.state).toBe("ended");
  });

  it("removes its listener from the caller's signal when it ends", async () => {
    const ctrl = new AbortController();
    const add = vi.spyOn(ctrl.signal, "addEventListener");
    const remove = vi.spyOn(ctrl.signal, "removeEventListener");
    const { fake, open } = setup();
    fake.script("GET", path, errorReply(403, "forbidden"));
    const next = pull(open({ signal: ctrl.signal }));
    await next();
    await expect(next()).rejects.toMatchObject({ status: 403 });
    open({ signal: ctrl.signal }).close();
    expect(add).toHaveBeenCalledTimes(2);
    expect(remove.mock.calls).toEqual(add.mock.calls.map((c) => [c[0], c[1]]));
  });
});
