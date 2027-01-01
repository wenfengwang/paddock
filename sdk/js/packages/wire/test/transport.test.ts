// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, onTestFinished, vi } from "vitest";
import { PaddockConnectionError, PaddockError, PaddockTimeoutError } from "../src/errors.js";
import { SessionHandle } from "../src/handles.js";
import type { Attachments } from "../src/attachments.js";
import { Transport, backoff, maxBackoffMs, minBackoffMs, segment, type TransportConfig } from "../src/transport.js";
import { FakeServer, errorReply } from "../testing/index.js";

function setup(config: Partial<TransportConfig> = {}) {
  const fake = new FakeServer();
  const sleeps: number[] = [];
  const credential = vi.fn(() => "pdk_test");
  const t = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential,
    fetch: fake.fetch,
    sleep: async (ms) => {
      sleeps.push(ms);
    },
    ...config,
  });
  fake.on("POST", "/projects", () => ({ body: { id: "prj_1" } }));
  fake.on("DELETE", "/projects/{projectId}", () => ({ status: 204 }));
  return { fake, t, sleeps, credential };
}

describe("retries", () => {
  it("retries a 500 twice with the same Idempotency-Key", async () => {
    const { fake, t, sleeps } = setup();
    fake.script(
      "POST",
      "/projects",
      errorReply(500, "internal", { retryable: true }),
      errorReply(500, "internal", { retryable: true }),
    );
    await expect(t.request({ method: "POST", path: "/projects", json: { name: "a" } })).resolves.toEqual({
      id: "prj_1",
    });
    expect(fake.requests).toHaveLength(3);
    const keys = fake.requests.map((r) => r.headers["idempotency-key"]);
    expect(keys[0]).toMatch(/^[0-9a-f-]{36}$/);
    expect(new Set(keys).size).toBe(1);
    expect(sleeps).toHaveLength(2);
  });

  it("gives up after maxRetries and throws the last error", async () => {
    const { fake, t } = setup();
    const fail = errorReply(500, "internal", { retryable: true });
    fake.script("POST", "/projects", fail, fail, fail);
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(PaddockError.is(err)).toBe(true);
    expect((err as PaddockError).status).toBe(500);
    expect(fake.requests).toHaveLength(3);
  });

  it("uses the caller's idempotencyKey", async () => {
    const { fake, t } = setup();
    await t.request({ method: "POST", path: "/projects", json: {}, options: { idempotencyKey: "k-1" } });
    expect(fake.requests[0]!.headers["idempotency-key"]).toBe("k-1");
  });

  it("sends no Idempotency-Key on a read", async () => {
    const { fake, t } = setup();
    await t.request({ method: "GET", path: "/projects" });
    expect(fake.requests[0]!.headers["idempotency-key"]).toBeUndefined();
  });

  it("does not retry 503 sleeping", async () => {
    const { fake, t, sleeps } = setup();
    fake.script("POST", "/projects", errorReply(503, "unavailable", { reason: "sleeping", retryable: false }));
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(err).toMatchObject({ status: 503, code: "unavailable", reason: "sleeping", retryable: false });
    expect(fake.requests).toHaveLength(1);
    expect(sleeps).toEqual([]);
  });

  it("does not retry sandbox_provider_in_use, which is not retryable", async () => {
    const { fake, t } = setup();
    fake.script(
      "DELETE",
      "/projects/{projectId}",
      errorReply(409, "conflict", { reason: "sandbox_provider_in_use", details: { agentId: "agt_1" } }),
    );
    const err = await t.request({ method: "DELETE", path: "/projects/prj_1" }).catch((e: unknown) => e);
    expect(err).toMatchObject({
      status: 409,
      code: "conflict",
      reason: "sandbox_provider_in_use",
      retryable: false,
      details: { agentId: "agt_1" },
    });
    expect(fake.requests).toHaveLength(1);
  });

  it("retries every error whose retryable is true, whatever its code", async () => {
    for (const [status, code, reason] of [
      [409, "conflict", "request_in_progress"],
      [409, "conflict", "some_future_reason"],
      [429, "rate_limited", null],
      [500, "internal", null],
      [503, "unavailable", "disconnected"],
      [418, "some_future_code", null],
    ] as const) {
      const { fake, t } = setup();
      fake.script("POST", "/projects", errorReply(status, code, { reason, retryable: true }));
      await t.request({ method: "POST", path: "/projects", json: {} });
      expect(fake.requests).toHaveLength(2);
    }
  });

  it("honours Retry-After", async () => {
    const { fake, t, sleeps } = setup();
    fake.script("POST", "/projects", errorReply(429, "rate_limited", { retryable: true, retryAfter: "3" }));
    await t.request({ method: "POST", path: "/projects", json: {} });
    expect(sleeps).toEqual([3000]);
  });

  it("backs off between 0.5 and 8 seconds otherwise", () => {
    for (let attempt = 0; attempt < 10; attempt++) {
      expect(backoff(attempt, () => 0)).toBe(minBackoffMs);
      expect(backoff(attempt, () => 0.999999)).toBeLessThanOrEqual(maxBackoffMs);
    }
    expect(backoff(10, () => 1)).toBe(maxBackoffMs);
  });

  it("retries connection errors and timed-out attempts", async () => {
    const { fake, t } = setup({ timeoutMs: 20 });
    fake.script("POST", "/projects", { network: true }, { hang: true });
    await expect(t.request({ method: "POST", path: "/projects", json: {} })).resolves.toEqual({ id: "prj_1" });
    expect(fake.requests).toHaveLength(3);
  });

  it("throws PaddockTimeoutError when every attempt times out", async () => {
    const { fake, t } = setup({ maxRetries: 1 });
    fake.script("POST", "/projects", { hang: true }, { hang: true });
    const err = await t
      .request({ method: "POST", path: "/projects", json: {}, options: { timeoutMs: 10 } })
      .catch((e: unknown) => e);
    expect(PaddockTimeoutError.is(err)).toBe(true);
    expect(PaddockConnectionError.is(err)).toBe(true);
    expect(fake.requests).toHaveLength(2);
  });

  it("sends a never-retried call once, with no Idempotency-Key", async () => {
    const { fake, t } = setup();
    fake.script("POST", "/projects", { network: true });
    const err = await t
      .request({ method: "POST", path: "/projects", json: {}, retry: "never" })
      .catch((e: unknown) => e);
    expect(PaddockConnectionError.is(err)).toBe(true);
    expect(fake.requests).toHaveLength(1);
    expect(fake.requests[0]!.headers["idempotency-key"]).toBeUndefined();
  });

  it("counts a delete's 404 after an unanswered attempt as success", async () => {
    const { fake, t } = setup();
    fake.script("DELETE", "/projects/{projectId}", { network: true }, errorReply(404, "not_found"));
    await expect(t.request({ method: "DELETE", path: "/projects/prj_1", retry: "delete" })).resolves.toBeUndefined();
  });

  it("counts a delete's 404 after a retried 5xx as success", async () => {
    const { fake, t } = setup();
    fake.script("DELETE", "/projects/{projectId}", { status: 504 }, errorReply(404, "not_found"));
    await expect(t.request({ method: "DELETE", path: "/projects/prj_1", retry: "delete" })).resolves.toBeUndefined();
  });

  it("throws a delete's 404 after a retried 429", async () => {
    const { fake, t } = setup();
    fake.script("DELETE", "/projects/{projectId}", errorReply(429, "rate_limited"), errorReply(404, "not_found"));
    await expect(t.request({ method: "DELETE", path: "/projects/prj_1", retry: "delete" })).rejects.toMatchObject({
      status: 404,
    });
  });

  it("throws a delete's 404 on the first attempt", async () => {
    const { fake, t } = setup();
    fake.script("DELETE", "/projects/{projectId}", errorReply(404, "not_found"));
    await expect(t.request({ method: "DELETE", path: "/projects/prj_1", retry: "delete" })).rejects.toMatchObject({
      status: 404,
    });
  });

  it("stops retrying when the signal aborts", async () => {
    const ctrl = new AbortController();
    const { fake, t } = setup({
      sleep: async () => {
        ctrl.abort(new Error("stop"));
        throw ctrl.signal.reason;
      },
    });
    fake.script("POST", "/projects", errorReply(500, "internal", { retryable: true }));
    await expect(
      t.request({ method: "POST", path: "/projects", json: {}, options: { signal: ctrl.signal } }),
    ).rejects.toThrow("stop");
    expect(fake.requests).toHaveLength(1);
  });

  it("gives up on a read's 503 after maxRetries", async () => {
    const { fake, t } = setup();
    const fail = errorReply(503, "unavailable", { reason: "disconnected", retryable: true });
    fake.script("GET", "/projects", fail, fail, fail, fail);
    const err = await t.request({ method: "GET", path: "/projects" }).catch((e: unknown) => e);
    expect(err).toMatchObject({ status: 503, reason: "disconnected" });
    expect(fake.requests).toHaveLength(3);
  });
});

describe("a message write with retryForMs", () => {
  const path = "/sessions/{sessionId}/messages";
  const down = errorReply(503, "unavailable", { reason: "disconnected", retryable: true });

  function send(config: Partial<TransportConfig> = {}, attachments: Attachments = []) {
    vi.useFakeTimers();
    onTestFinished(() => void vi.useRealTimers());
    const { fake, t } = setup({ maxRetries: 0, sleep: undefined, random: () => 1, ...config });
    const outcome = vi.fn();
    void new SessionHandle("ses_1", t)
      .send({ messageId: "msg_1", text: "hi", attachments }, { retryForMs: 30_000 })
      .then(outcome, outcome);
    return { fake, outcome };
  }

  it("is tried again until then, whatever maxRetries says, and fails with the last attempt's error", async () => {
    const { fake, outcome } = send();
    fake.on("POST", path, () => down);
    await vi.advanceTimersByTimeAsync(29_999);
    expect(fake.requests).toHaveLength(6);
    expect(new Set(fake.requests.map((r) => JSON.stringify(r.body))).size).toBe(1);
    expect(outcome).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(outcome).toHaveBeenCalledWith(expect.objectContaining({ status: 503, reason: "disconnected" }));
    await vi.advanceTimersByTimeAsync(60_000);
    expect(fake.requests).toHaveLength(6);
  });

  it("gives the receipt of a later attempt, and ends at once with an error that no retry fixes", async () => {
    const { fake, outcome } = send();
    fake.on("POST", path, () => ({ status: 202, body: { messageId: "msg_1", sessionId: "ses_1" } }));
    fake.script("POST", path, down, { network: true });
    await vi.advanceTimersByTimeAsync(3_000);
    expect(outcome).toHaveBeenCalledWith({ messageId: "msg_1", sessionId: "ses_1" });
    expect(vi.getTimerCount()).toBe(0);
    const refused = send();
    refused.fake.on("POST", path, () => errorReply(403, "forbidden"));
    await vi.advanceTimersByTimeAsync(0);
    expect(refused.outcome).toHaveBeenCalledWith(expect.objectContaining({ status: 403 }));
  });

  it("covers the credential, and fails with a PaddockTimeoutError when no attempt has ended", async () => {
    const { fake, outcome } = send({ credential: () => new Promise<string>(() => {}) });
    await vi.advanceTimersByTimeAsync(30_000);
    expect(PaddockTimeoutError.is(outcome.mock.lastCall?.[0])).toBe(true);
    expect(fake.requests).toEqual([]);
  });

  it("covers the writes of the message's files", async () => {
    const { fake, outcome } = send({}, [{ name: "a", data: new Uint8Array([1]) }]);
    fake.on("PUT", `${path}/{messageId}/attachments/{name}`, () => down);
    await vi.advanceTimersByTimeAsync(30_000);
    expect(outcome).toHaveBeenCalledWith(expect.objectContaining({ status: 503, reason: "disconnected" }));
    expect(new Set(fake.requests.map((r) => r.method))).toEqual(new Set(["PUT"]));
  });

  it("starts no attempt after it by the wall clock, when the timers of a suspended app run late", async () => {
    const { fake, outcome } = send();
    fake.on("POST", path, () => down);
    await vi.advanceTimersByTimeAsync(0);
    vi.setSystemTime(Date.now() + 31_000);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(fake.requests).toHaveLength(1);
    expect(outcome).toHaveBeenCalledWith(expect.objectContaining({ status: 503 }));
  });
});

describe("credentials and bodies", () => {
  it("does not send when the signal aborts while the credential is read", async () => {
    const ctrl = new AbortController();
    const { fake, t } = setup({
      credential: async () => {
        ctrl.abort(new Error("cancelled"));
        await new Promise((r) => setTimeout(r, 5));
        return "pdk_test";
      },
    });
    await expect(
      t.request({ method: "POST", path: "/projects", json: {}, options: { signal: ctrl.signal } }),
    ).rejects.toThrow("cancelled");
    expect(fake.requests).toHaveLength(0);
  });

  it("times out an attempt whose credential read hangs", async () => {
    const { fake, t } = setup({ maxRetries: 1, credential: () => new Promise<string>(() => {}) });
    const err = await t
      .request({ method: "GET", path: "/projects", options: { timeoutMs: 10 } })
      .catch((e: unknown) => e);
    expect(PaddockTimeoutError.is(err)).toBe(true);
    expect(fake.requests).toHaveLength(0);
  });

  it("throws a credential function's error without retrying", async () => {
    const credential = vi.fn(async () => {
      throw new Error("no token");
    });
    const { fake, t } = setup({ credential });
    await expect(t.request({ method: "GET", path: "/projects" })).rejects.toThrow("no token");
    expect(credential).toHaveBeenCalledTimes(1);
    expect(fake.requests).toHaveLength(0);
  });

  it("throws a 2xx body that is not JSON without retrying", async () => {
    const { fake, t } = setup();
    fake.script("POST", "/projects", new Response("<html>", { status: 200, headers: { "Request-Id": "req_1" } }));
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(PaddockError.is(err)).toBe(true);
    expect(err).toMatchObject({ status: 200, code: "internal", requestId: "req_1", retryable: false });
    expect((err as Error).message).toContain("not valid JSON");
    expect(fake.requests).toHaveLength(1);
  });

  it.each([
    [502, 3],
    [503, 3],
    [429, 1],
    [408, 1],
  ])("retries a %i with no error body only when it is a 5xx", async (status, calls) => {
    const { fake, t } = setup();
    const plain = () => new Response("upstream", { status });
    fake.script("POST", "/projects", plain(), plain(), plain());
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(err).toMatchObject({ status, retryable: calls > 1 });
    expect(fake.requests).toHaveLength(calls);
  });

  it("retries a response whose body drops mid-read as a connection error", async () => {
    const { fake, t } = setup();
    const dropped = () =>
      new Response(
        new ReadableStream<Uint8Array>({
          start(c) {
            c.enqueue(new TextEncoder().encode('{"id":'));
            c.error(new TypeError("terminated"));
          },
        }),
        { status: 200 },
      );
    fake.script("POST", "/projects", dropped(), dropped(), dropped());
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(PaddockConnectionError.is(err)).toBe(true);
    expect(PaddockTimeoutError.is(err)).toBe(false);
    expect(fake.requests).toHaveLength(3);
  });

  it("counts a delete's 404 after a body dropped mid-read as success", async () => {
    const { fake, t } = setup();
    const dropped = new Response(
      new ReadableStream<Uint8Array>({
        start(c) {
          c.error(new TypeError("terminated"));
        },
      }),
      { status: 200 },
    );
    fake.script("DELETE", "/projects/{projectId}", dropped, errorReply(404, "not_found"));
    await expect(t.request({ method: "DELETE", path: "/projects/prj_1", retry: "delete" })).resolves.toBeUndefined();
  });

  it("sends a stream body once, without retrying", async () => {
    const { fake, t } = setup();
    fake.script("POST", "/projects", errorReply(500, "internal", { retryable: true }));
    const body = new ReadableStream<Uint8Array>({
      start(c) {
        c.enqueue(new TextEncoder().encode("hello"));
        c.close();
      },
    });
    const err = await t
      .request({ method: "POST", path: "/projects", body, contentType: "application/octet-stream" })
      .catch((e: unknown) => e);
    expect((err as PaddockError).status).toBe(500);
    expect(fake.requests).toHaveLength(1);
    expect(fake.requests[0]!.body).toBe("hello");
  });

  it("reads the credential once per attempt", async () => {
    const { fake, t, credential } = setup();
    const fail = errorReply(500, "internal", { retryable: true });
    fake.script("POST", "/projects", fail, fail);
    await t.request({ method: "POST", path: "/projects", json: {} });
    expect(credential).toHaveBeenCalledTimes(3);
    expect(fake.requests.every((r) => r.headers.authorization === "Bearer pdk_test")).toBe(true);
  });

  it("throws a 401 without a renew", async () => {
    const { fake, t } = setup();
    fake.script("POST", "/projects", errorReply(401, "unauthenticated", { reason: "revoked" }));
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(PaddockError.is(err) && err.status).toBe(401);
    expect(fake.requests).toHaveLength(1);
  });

  it("renews the credential it sent on a 401 and retries once, outside maxRetries", async () => {
    const renew = vi.fn();
    const { fake, t } = setup({ renew, maxRetries: 0 });
    const expired = errorReply(401, "unauthenticated", { reason: "expired" });
    fake.script("POST", "/projects", expired, expired);
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(PaddockError.is(err) && err.status).toBe(401);
    expect(renew.mock.calls).toEqual([["pdk_test"]]);
    expect(fake.requests).toHaveLength(2);
  });

  it("renews on a stream body's 401 without sending it again", async () => {
    const renew = vi.fn();
    const { fake, t } = setup({ renew });
    fake.script("POST", "/projects", errorReply(401, "unauthenticated", { reason: "expired" }));
    const body = new ReadableStream<Uint8Array>({
      start(c) {
        c.enqueue(new TextEncoder().encode("x"));
        c.close();
      },
    });
    const err = await t
      .request({ method: "POST", path: "/projects", body, contentType: "application/octet-stream" })
      .catch((e: unknown) => e);
    expect(PaddockError.is(err) && err.status).toBe(401);
    expect(renew).toHaveBeenCalledTimes(1);
    expect(fake.requests).toHaveLength(1);
  });

  it("sends the author in the Paddock-Author header of every write, escaping what is not printable ASCII", async () => {
    const { fake, t } = setup();
    await t.request({
      method: "POST",
      path: "/projects",
      json: { name: "a" },
      options: { author: { id: "u1", name: "Zoë 😀" } },
    });
    await t.request({ method: "DELETE", path: "/projects/prj_1", options: { author: { id: "u1" } } });
    expect(fake.requests.map((r) => r.body)).toEqual([{ name: "a" }, undefined]);
    expect(fake.requests.map((r) => r.headers["paddock-author"])).toEqual([
      '{"id":"u1","name":"Zo\\u00eb \\ud83d\\ude00"}',
      '{"id":"u1","name":null}',
    ]);
  });
});

describe("errors", () => {
  it("throws PaddockError for a 400, with the body's fields", async () => {
    const { fake, t } = setup();
    fake.script(
      "POST",
      "/projects",
      errorReply(400, "invalid_request", { details: { field: "name" }, message: "bad name" }),
    );
    const err = await t.request({ method: "POST", path: "/projects", json: {} }).catch((e: unknown) => e);
    expect(PaddockError.is(err)).toBe(true);
    expect(err).toMatchObject({
      status: 400,
      code: "invalid_request",
      reason: null,
      message: "bad name",
      details: { field: "name" },
      retryable: false,
    });
    expect((err as PaddockError).requestId).toMatch(/^req_/);
  });

  it("throws PaddockError for an input error, before sending", () => {
    let err: unknown;
    try {
      segment("agentId", "");
    } catch (e) {
      err = e;
    }
    expect(PaddockError.is(err)).toBe(true);
    expect(err).toMatchObject({ status: 400, code: "invalid_request", details: { field: "agentId" }, requestId: null });
  });

  it("derives the code and retryable from the status without an error body", async () => {
    const { fake, t } = setup({ maxRetries: 0 });
    fake.script("POST", "/projects", new Response("<html>bad gateway</html>", { status: 502 }));
    await expect(t.request({ method: "POST", path: "/projects", json: {} })).rejects.toMatchObject({
      status: 502,
      code: "internal",
      retryable: true,
    });
  });

  it("recognizes errors across two copies of the package", async () => {
    const path = "../src/errors.ts?copy";
    const copy = (await import(path)) as typeof import("../src/errors.js");
    expect(copy.PaddockError).not.toBe(PaddockError);
    const theirs = new copy.PaddockError({ status: 404, code: "not_found", message: "m" });
    expect(theirs instanceof PaddockError).toBe(false);
    expect(PaddockError.is(theirs)).toBe(true);
    expect(copy.PaddockError.is(new PaddockError({ status: 404, code: "not_found", message: "m" }))).toBe(true);
    const timeout = new copy.PaddockTimeoutError("t");
    expect(PaddockTimeoutError.is(timeout)).toBe(true);
    expect(PaddockConnectionError.is(timeout)).toBe(true);
    expect(PaddockError.is(timeout)).toBe(false);
    expect(PaddockTimeoutError.is(new copy.PaddockConnectionError("c"))).toBe(false);
    expect(PaddockError.is(new Error("x"))).toBe(false);
  });
});

describe("Paddock-Client", () => {
  it("sends the transport's client on every request", async () => {
    const { fake, t } = setup({ client: "js-test/1.2.3" });
    await t.request({ method: "POST", path: "/projects", json: { name: "a" } });
    await t.request({ method: "DELETE", path: "/projects/prj_1", read: "none" });
    expect(fake.requests.map((r) => r.headers["paddock-client"])).toEqual(["js-test/1.2.3", "js-test/1.2.3"]);
  });
});
