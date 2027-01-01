// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PaddockTimeoutError } from "../src/errors.js";
import { Exec } from "../src/exec.js";
import { AgentHandle, SessionHandle } from "../src/handles.js";
import { idleTimeoutMs, minReconnectMs } from "../src/loop.js";
import { type WebSocketConstructor } from "../src/options.js";
import { Transport, type TransportConfig } from "../src/transport.js";
import { FakeServer, FakeWebSocket, SseConnection, errorReply } from "../testing/index.js";

const events: Array<[string, string, (transport: Transport) => AsyncIterable<unknown>]> = [
  ["a session's watch", "/sessions/{sessionId}/watch", (t) => new SessionHandle("ses_1", t).watch()],
  ["an agent's watch", "/agents/{agentId}/watch", (t) => new AgentHandle("agt_1", t).watch()],
  ["a watch of the sessions", "/agents/{agentId}/sessions/watch", (t) => new AgentHandle("agt_1", t).sessions.watch()],
  ["a followed list", "/agents/{agentId}/sessions/watch", (t) => new AgentHandle("agt_1", t).sessions.follow()],
  ["a file watch", "/agents/{agentId}/file-watch", (t) => new AgentHandle("agt_1", t).files.watch()],
];

function setup(config: Partial<TransportConfig> = {}) {
  const fake = new FakeServer();
  for (const [, path] of events) fake.sse(path);
  const transport = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "tok_1",
    fetch: fake.fetch,
    WebSocket: FakeWebSocket as unknown as WebSocketConstructor,
    random: () => 0.5,
    ...config,
  });
  return { fake, transport };
}

/** Reads the stream to its end, and notes the error that ended it. */
function read(stream: AsyncIterable<unknown>): { error: unknown } {
  const reader = { error: null as unknown };
  void (async () => {
    for await (const update of stream) void update;
  })().catch((e: unknown) => (reader.error = e));
  return reader;
}

const pass = (ms: number) => vi.advanceTimersByTimeAsync(ms);

beforeEach(() => {
  vi.useFakeTimers();
  FakeWebSocket.reset();
});

afterEach(() => {
  vi.useRealTimers();
});

describe.each(events)("%s", (_name, path, open) => {
  it("goes on after a credential that could not be read once", async () => {
    const credential = vi.fn(() => "tok_1").mockImplementationOnce(() => Promise.reject(new Error("offline")) as never);
    const { fake, transport } = setup({ credential });
    const reader = read(open(transport));
    await pass(minReconnectMs);
    expect(fake.connections).toHaveLength(1);
    expect(reader.error).toBeNull();
  });

  it("gets a new credential on one 401, at once, and ends with a second", async () => {
    let n = 1;
    const { fake, transport } = setup({ credential: () => `tok_${n}`, renew: () => void n++ });
    fake.script("GET", path, errorReply(401, "unauthenticated"));
    const reader = read(open(transport));
    await pass(0);
    expect(fake.requests.map((r) => r.headers.authorization)).toEqual(["Bearer tok_1", "Bearer tok_2"]);
    expect(fake.connections).toHaveLength(1);
    fake.script("GET", path, errorReply(401, "unauthenticated"), errorReply(401, "unauthenticated"));
    fake.connections[0]?.drop();
    await pass(minReconnectMs);
    expect(reader.error).toMatchObject({ status: 401 });
  });

  it("gives up an opening without an answer, and a connection without a byte", async () => {
    const { fake, transport } = setup();
    fake.script("GET", path, { hang: true });
    const reader = read(open(transport));
    await pass(idleTimeoutMs + minReconnectMs);
    expect(fake.connections).toHaveLength(1);
    for (let i = 0; i < 4; i++) {
      await pass(15_000);
      fake.connections[0]?.comment();
    }
    expect(fake.connections).toHaveLength(1);
    await pass(idleTimeoutMs + 2 * minReconnectMs);
    expect(fake.connections[0]?.closed).toBe(true);
    expect(fake.connections).toHaveLength(2);
    expect(reader.error).toBeNull();
  });

  it("waits as long as Retry-After asks", async () => {
    const { fake, transport } = setup();
    fake.script("GET", path, errorReply(503, "unavailable", { retryable: true, retryAfter: "7" }));
    read(open(transport));
    await pass(6_999);
    expect(fake.requests).toHaveLength(1);
    await pass(1);
    expect(fake.connections).toHaveLength(1);
  });
});

describe("a streamed exec", () => {
  it("lives while the server beats, and ends with an error, without another request, once it is silent", async () => {
    const { fake, transport } = setup();
    let conn!: SseConnection;
    fake.on("POST", "/agents/{agentId}/exec", (...request) => (conn = new SseConnection(...request)).response);
    const reader = read(new Exec(transport, "/agents/agt_1/exec").stream({ command: ["make"] }));
    await pass(0);
    for (let i = 0; i < 6; i++) {
      await pass(15_000);
      conn.comment();
    }
    await pass(idleTimeoutMs - 1);
    expect(conn.closed).toBe(false);
    expect(reader.error).toBeNull();
    await pass(1);
    expect(PaddockTimeoutError.is(reader.error)).toBe(true);
    expect(reader.error).toMatchObject({ message: "POST /agents/agt_1/exec: no data for 45 seconds" });
    expect(conn.closed).toBe(true);
    await pass(600_000);
    expect(fake.requests).toHaveLength(1);
  });
});

describe("a terminal", () => {
  const attach = (t: Transport) => new AgentHandle("agt_1", t).terminals.attach("t1");

  it("goes on after a credential that could not be read once, and still sends the first input", async () => {
    const credential = vi.fn(() => "tok_1").mockImplementationOnce(() => Promise.reject(new Error("offline")) as never);
    const { transport } = setup({ credential });
    const terminal = attach(transport);
    const reader = read(terminal);
    terminal.write("ls\n");
    await pass(minReconnectMs);
    FakeWebSocket.made[0]?.open();
    expect(FakeWebSocket.made[0]?.sent).toEqual([new TextEncoder().encode("ls\n")]);
    FakeWebSocket.made[0]?.drop();
    credential.mockImplementationOnce(() => Promise.reject(new Error("offline")) as never);
    await pass(30_000);
    expect(FakeWebSocket.made).toHaveLength(2);
    expect(reader.error).toBeNull();
  });

  it("gives up an opening without an answer, and holds an open connection however silent", async () => {
    const { transport } = setup();
    const reader = read(attach(transport));
    await pass(idleTimeoutMs);
    expect(FakeWebSocket.made[0]?.readyState).toBe(FakeWebSocket.CLOSED);
    await pass(minReconnectMs);
    FakeWebSocket.made[1]?.open();
    await pass(3_600_000);
    expect(FakeWebSocket.made).toHaveLength(2);
    expect(reader.error).toBeNull();
  });
});
