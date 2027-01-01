// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ClientToken, TokenScope, Transport } from "@paddockai/wire";
import { FakeServer, errorReply } from "@paddockai/wire/testing";
import { PaddockClient, PaddockError, type AgentHandle, type SessionHandle } from "../src/index.js";

const start = Date.parse("2026-01-01T00:00:00Z");

function transport(handle: AgentHandle | SessionHandle): Transport {
  return (handle as unknown as { transport: Transport }).transport;
}

function setup(ttlMs = 10 * 60_000) {
  const fake = new FakeServer();
  fake.on("GET", "/agents/{agentId}", () => ({ body: {} }));
  fake.on("GET", "/sessions/{sessionId}", () => ({ body: {} }));
  fake.on("POST", "/sessions/{sessionId}/messages", () => ({ status: 202, body: {} }));
  let n = 0;
  const token = vi.fn(async (scope: TokenScope): Promise<ClientToken> => {
    n++;
    return {
      token: `tok_${n}`,
      id: `ctk_${n}`,
      projectId: "prj_1",
      agents: "agentIds" in scope ? scope.agentIds : ["agt_1"],
      session: "sessionId" in scope ? scope.sessionId : null,
      grants: ["sessions:send"],
      author: { kind: "user", id: "u_1" } as ClientToken["author"],
      expiresAt: new Date(Date.now() + ttlMs).toISOString(),
    };
  });
  const client = new PaddockClient({ token, baseUrl: fake.baseUrl, fetch: fake.fetch });
  const getAgent = () => transport(client.agent("agt_1")).request({ method: "GET", path: "/agents/agt_1" });
  const getSession = () => transport(client.session("ses_1")).request({ method: "GET", path: "/sessions/ses_1" });
  const auth = () => fake.requests.map((r) => r.headers.authorization);
  return { fake, token, client, getAgent, getSession, auth };
}

describe("client tokens", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(start);
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("fetches one token for concurrent calls of one scope", async () => {
    const { token, getAgent, auth } = setup();
    await Promise.all([getAgent(), getAgent(), getAgent()]);
    expect(token).toHaveBeenCalledTimes(1);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_1", "Bearer tok_1"]);
  });

  it("keeps a long-lived token until 60 seconds before its expiresAt", async () => {
    const { token, getAgent, auth } = setup();
    await getAgent();
    vi.setSystemTime(start + 10 * 60_000 - 61_000);
    await getAgent();
    expect(token).toHaveBeenCalledTimes(1);
    vi.setSystemTime(start + 10 * 60_000 - 59_000);
    await getAgent();
    expect(token).toHaveBeenCalledTimes(2);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_1", "Bearer tok_2"]);
  });

  it("keeps a short-lived token for three quarters of its lifetime", async () => {
    const { token, getAgent, auth } = setup(60_000);
    await getAgent();
    vi.setSystemTime(start + 44_999);
    await getAgent();
    expect(token).toHaveBeenCalledTimes(1);
    vi.setSystemTime(start + 45_000);
    await getAgent();
    expect(token).toHaveBeenCalledTimes(2);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_1", "Bearer tok_2"]);
  });

  it("measures a token's lifetime from when it arrives", async () => {
    const { token, getAgent, auth } = setup(4 * 60_000);
    await getAgent();
    vi.setSystemTime(start + 3 * 60_000 - 1);
    await getAgent();
    vi.setSystemTime(start + 3 * 60_000);
    await getAgent();
    expect(token).toHaveBeenCalledTimes(2);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_1", "Bearer tok_2"]);
  });

  it("drops the token on 401, fetches a new one and retries once with the same Idempotency-Key", async () => {
    const { fake, token, client, auth } = setup();
    fake.script("POST", "/sessions/{sessionId}/messages", errorReply(401, "unauthenticated", { reason: "expired" }));
    await transport(client.session("ses_1")).request({ method: "POST", path: "/sessions/ses_1/messages", json: {} });
    expect(token).toHaveBeenCalledTimes(2);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_2"]);
    const keys = fake.requests.map((r) => r.headers["idempotency-key"]);
    expect(keys[0]).toBeTruthy();
    expect(keys[1]).toBe(keys[0]);
  });

  it("throws a second 401", async () => {
    const { fake, token, getAgent } = setup();
    const expired = errorReply(401, "unauthenticated", { reason: "expired" });
    fake.script("GET", "/agents/{agentId}", expired, expired, expired);
    const err = await getAgent().catch((e: unknown) => e);
    expect(PaddockError.is(err) && err.status).toBe(401);
    expect(token).toHaveBeenCalledTimes(2);
    expect(fake.requests).toHaveLength(2);
  });

  it("fetches one new token when concurrent calls get 401 with the same token", async () => {
    const { fake, token, getAgent, auth } = setup();
    const expired = errorReply(401, "unauthenticated", { reason: "expired" });
    fake.script("GET", "/agents/{agentId}", expired, expired);
    await Promise.all([getAgent(), getAgent()]);
    expect(token).toHaveBeenCalledTimes(2);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_1", "Bearer tok_2", "Bearer tok_2"]);
  });

  it.each([
    [403, "forbidden"],
    [404, "not_found"],
  ])("throws a %i as it is, with no new token and no retry", async (status, code) => {
    const { fake, token, getAgent, auth } = setup();
    fake.script("GET", "/agents/{agentId}", errorReply(status, code));
    const err = await getAgent().catch((e: unknown) => e);
    expect(PaddockError.is(err) && err.status).toBe(status);
    expect(token).toHaveBeenCalledTimes(1);
    expect(fake.requests).toHaveLength(1);
    await getAgent();
    expect(token).toHaveBeenCalledTimes(1);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_1"]);
  });

  it("throws the token callback's error as it is and asks again on the next call", async () => {
    const { fake, token, getAgent } = setup();
    const boom = new Error("backend down");
    token.mockRejectedValueOnce(boom);
    await expect(getAgent()).rejects.toBe(boom);
    expect(fake.requests).toHaveLength(0);
    await getAgent();
    expect(token).toHaveBeenCalledTimes(2);
  });

  it.each([401, 403])("ends a watch on a token callback's non-retryable %i without a GET", async (status) => {
    const { fake, token, client } = setup();
    const refusal = new PaddockError({ status, code: "scope_denied", message: "Access denied", retryable: false });
    token.mockRejectedValue(refusal);
    const watch = client.agent("agt_1").watch();
    const it = watch[Symbol.asyncIterator]();
    await it.next();
    await expect(it.next()).rejects.toBe(refusal);
    expect(watch.state).toBe("ended");
    expect(await it.next()).toMatchObject({ done: true });
    expect(token.mock.calls).toEqual([[{ agentIds: ["agt_1"] }]]);
    expect(fake.requests).toHaveLength(0);
  });

  it("ends a live watch when the callback refuses the replacement token", async () => {
    const { fake, token, client } = setup();
    fake.sse("/sessions/{sessionId}/watch");
    const watch = client.session("ses_1").watch();
    const it = watch[Symbol.asyncIterator]();
    await it.next();
    await it.next();
    const conn = await fake.connection(0);
    conn.send("synced", { cursor: "c1" }, "c1");
    await it.next();
    const refusal = new PaddockError({
      status: 401,
      code: "unauthenticated",
      message: "Access revoked",
      retryable: false,
    });
    token.mockRejectedValue(refusal);
    conn.send("end", { reason: "token_expired" });
    await expect(it.next()).rejects.toBe(refusal);
    expect(watch.state).toBe("ended");
    expect(watch.cursor).toBe("c1");
    expect(token).toHaveBeenCalledTimes(2);
    expect(fake.requests).toHaveLength(1);
  });

  it("keeps the session and agent scopes apart", async () => {
    const { token, getAgent, getSession, auth } = setup();
    await getAgent();
    await getSession();
    await getAgent();
    await getSession();
    expect(token.mock.calls).toEqual([[{ agentIds: ["agt_1"] }], [{ sessionId: "ses_1" }]]);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_2", "Bearer tok_1", "Bearer tok_2"]);
  });

  it("shares a scope's token across handles of the same id", async () => {
    const { token, client, auth } = setup();
    await transport(client.agent("agt_1")).request({ method: "GET", path: "/agents/agt_1" });
    await transport(client.agent("agt_1")).request({ method: "GET", path: "/agents/agt_1" });
    await transport(client.agent("agt_2")).request({ method: "GET", path: "/agents/agt_2" });
    expect(token).toHaveBeenCalledTimes(2);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_1", "Bearer tok_2"]);
  });

  it("renews a scope's token for a reconnect", async () => {
    const { token, client, getSession, auth } = setup();
    await getSession();
    await transport(client.session("ses_1")).renew("tok_1");
    await getSession();
    expect(token).toHaveBeenCalledTimes(2);
    expect(auth()).toEqual(["Bearer tok_1", "Bearer tok_2"]);
  });
});
