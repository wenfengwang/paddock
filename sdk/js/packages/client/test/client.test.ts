// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, vi } from "vitest";
import type { ClientToken, TokenScope, Transport } from "@paddockai/wire";
import { FakeServer, errorReply } from "@paddockai/wire/testing";
import { AgentHandle, SessionHandle } from "@paddockai/wire";
import { PaddockClient, PaddockError } from "../src/index.js";

describe("PaddockClient", () => {
  it("makes handles without a request and without a token", () => {
    const fake = new FakeServer();
    const token = vi.fn();
    const client = new PaddockClient({ token, baseUrl: fake.baseUrl, fetch: fake.fetch });
    const agt = client.agent("agt_1");
    const ses = client.session("ses_1");
    expect(agt).toBeInstanceOf(AgentHandle);
    expect(ses).toBeInstanceOf(SessionHandle);
    expect([agt.id, ses.id]).toEqual(["agt_1", "ses_1"]);
    expect(fake.requests).toEqual([]);
    expect(token).not.toHaveBeenCalled();
  });

  it("leaves the next wake to the caller even if retryAt falls within the first backoff", async () => {
    vi.useFakeTimers();
    try {
      const fake = new FakeServer();
      const at = Date.now() + 200;
      const details = { retryAt: new Date(at).toISOString() };
      fake.on("GET", "/agents/{agentId}/files", () =>
        Date.now() < at
          ? errorReply(503, "unavailable", { reason: "wake_failed", details })
          : { body: { data: [{ path: "a.txt" }], nextCursor: null } },
      );
      const client = new PaddockClient({
        token: async () => ({ token: "tok_agt" }) as ClientToken,
        baseUrl: fake.baseUrl,
        fetch: fake.fetch,
      });
      const files = client.agent("agt_1").files;
      const first = files.list().then(
        (page) => page,
        (e: unknown) => e,
      );
      await vi.advanceTimersByTimeAsync(1_000);
      expect(await first).toMatchObject({
        status: 503,
        reason: "wake_failed",
        retryable: false,
        retryAfterMs: null,
        details,
      });
      expect(fake.requests).toHaveLength(1);
      await expect(files.list()).resolves.toMatchObject({ data: [{ path: "a.txt" }] });
      expect(fake.requests).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("throws PaddockError for an empty id", () => {
    const client = new PaddockClient({ token: vi.fn(), baseUrl: "http://paddock.test" });
    expect(() => client.session("")).toThrow(PaddockError);
    expect(() => new PaddockClient({ token: vi.fn(), baseUrl: "" })).toThrow(PaddockError);
    expect(() => new PaddockClient({ token: vi.fn(), baseUrl: "http://paddock.test/v1" })).toThrow(PaddockError);
    expect(() => new PaddockClient({ token: vi.fn(), baseUrl: "/paddock" })).toThrow(
      /not an absolute http or https URL/,
    );
  });

  it("asks for the handle's scope on each call and sends the token", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}", () => ({ body: {} }));
    fake.on("GET", "/sessions/{sessionId}", () => ({ body: {} }));
    const token = vi.fn(
      async (scope: TokenScope) => ({ token: "agentIds" in scope ? "tok_agt" : "tok_ses" }) as ClientToken,
    );
    const client = new PaddockClient({ token, baseUrl: fake.baseUrl, fetch: fake.fetch });
    const transport = (handle: AgentHandle | SessionHandle) =>
      (handle as unknown as { transport: Transport }).transport;
    await transport(client.agent("agt_1")).request({ method: "GET", path: "/agents/agt_1" });
    await transport(client.session("ses_1")).request({ method: "GET", path: "/sessions/ses_1" });
    expect(token.mock.calls).toEqual([[{ agentIds: ["agt_1"] }], [{ sessionId: "ses_1" }]]);
    expect(fake.requests.map((r) => r.headers.authorization)).toEqual(["Bearer tok_agt", "Bearer tok_ses"]);
    expect(fake.requests.map((r) => r.headers["paddock-client"])).toEqual([
      expect.stringMatching(/^js-client\/\d+\.\d+\.\d+/),
      expect.stringMatching(/^js-client\/\d+\.\d+\.\d+/),
    ]);
  });
});
