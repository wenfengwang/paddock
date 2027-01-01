// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from "vitest";
import { PaddockError, PaddockTimeoutError } from "../src/errors.js";
import { Exec } from "../src/exec.js";
import { AgentHandle } from "../src/handles.js";
import { type WebSocketConstructor } from "../src/options.js";
import { type ExecResult } from "../src/public.js";
import { type TerminalMessage } from "../src/terminals.js";
import { Transport } from "../src/transport.js";
import { FakeServer, FakeWebSocket, errorReply, nthSocket } from "../testing/index.js";

function transport(fake: FakeServer, more: Partial<ConstructorParameters<typeof Transport>[0]> = {}) {
  return new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fake.fetch,
    sleep: async () => undefined,
    WebSocket: FakeWebSocket as unknown as WebSocketConstructor,
    ...more,
  });
}

const streamOf = (frames: [string, object][]) =>
  new Response(frames.map(([event, data]) => `event: ${event}\ndata: ${JSON.stringify(data)}\n\n`).join(""), {
    headers: { "Content-Type": "text/event-stream" },
  });

describe("agt.exec", () => {
  it("sends run once even on a 500", async () => {
    const fake = new FakeServer();
    fake.on("POST", "/agents/{agentId}/exec", () => errorReply(500, "internal"));
    const exec = new Exec(transport(fake), "/agents/agt_1/exec");
    await expect(exec.run({ command: ["ls"] })).rejects.toSatisfy((e) => PaddockError.is(e) && e.status === 500);
    expect(fake.requests).toHaveLength(1);
    expect(fake.requests[0]?.headers["idempotency-key"]).toBeUndefined();
  });

  it("collects the whole output of run, each cut at 1 MiB and not within a character", async () => {
    const fake = new FakeServer();
    const frames: [string, object][] = [
      ["stdout", { data: "é".repeat(300 << 10) }],
      ["stderr", { data: "warn" }],
      ["stdout", { data: "x" + "é".repeat(300 << 10) }],
      ["stdout", { data: "x".repeat(10) }],
      ["exit", { exitCode: 3, signal: null, durationMs: 12 }],
    ];
    fake.on("POST", "/agents/{agentId}/exec", () => streamOf(frames));
    const exec = new Exec(transport(fake), "/agents/agt_1/exec");
    const { stdout, ...rest } = await exec.run({ command: ["cat"] });
    expect(rest).toEqual({ stderr: "warn", truncated: true, exitCode: 3, signal: null, durationMs: 12 });
    expect(stdout).toBe("é".repeat(300 << 10) + "x" + "é".repeat((1 << 19) - 1 - (300 << 10)));

    frames.splice(0, 4, ["stdout", { data: "a\n" }], ["stdout", { data: "b" }]);
    const whole: ExecResult = await exec.run({ command: ["cat"] });
    expect(whole).toEqual({
      stdout: "a\nb",
      stderr: "",
      truncated: false,
      exitCode: 3,
      signal: null,
      durationMs: 12,
    });
  });

  it("ends run with its time or its caller's signal, and closes the connection", async () => {
    let cancelled = 0;
    const hanging = () =>
      new Response(new ReadableStream({ cancel: () => void cancelled++ }), {
        headers: { "Content-Type": "text/event-stream" },
      });
    const fake = new FakeServer();
    fake.on("POST", "/agents/{agentId}/exec", hanging);
    const exec = new Exec(transport(fake), "/agents/agt_1/exec");
    await expect(exec.run({ command: ["sleep", "9"] }, { timeoutMs: 20 })).rejects.toThrow(PaddockTimeoutError);
    const stop = new AbortController();
    const running = exec.run({ command: ["sleep", "9"] }, { signal: stop.signal });
    setTimeout(() => stop.abort(new Error("enough")), 20);
    await expect(running).rejects.toThrow("enough");
    await vi.waitFor(() => expect(cancelled).toBe(2));
    expect(fake.requests).toHaveLength(2);
  });

  it("streams output and the exit, and is not retried either", async () => {
    const fake = new FakeServer();
    fake.on("POST", "/agents/{agentId}/exec", () =>
      streamOf([
        ["stdout", { data: "a\n" }],
        ["stderr", { data: "b" }],
        ["exit", { exitCode: 0, signal: null, durationMs: 5 }],
      ]),
    );
    const exec = new Exec(transport(fake), "/agents/agt_1/exec");
    const events = [];
    for await (const ev of exec.stream({ command: ["sh", "-c", "echo a"] })) events.push(ev);
    expect(events).toEqual([
      { kind: "stdout", data: "a\n" },
      { kind: "stderr", data: "b" },
      { kind: "exit", exitCode: 0, signal: null, durationMs: 5 },
    ]);
    expect(fake.requests[0]?.headers.accept).toBe("text/event-stream");

    const failing = new FakeServer();
    failing.on("POST", "/agents/{agentId}/exec", () => errorReply(503, "unavailable", { reason: "disconnected" }));
    const stream = new Exec(transport(failing), "/agents/agt_1/exec").stream({ command: ["ls"] });
    await expect(stream[Symbol.asyncIterator]().next()).rejects.toSatisfy(
      (e) => PaddockError.is(e) && e.status === 503,
    );
    expect(failing.requests).toHaveLength(1);
  });

  it("streams from the fetch's own body with no global Response, as on React Native with expo/fetch", async () => {
    const frames =
      'event: stdout\ndata: {"data":"a"}\n\nevent: exit\ndata: {"exitCode":0,"signal":null,"durationMs":1}\n\n';
    const body = new Response(frames).body!;
    vi.stubGlobal("Response", undefined);
    try {
      const exec = new Exec(
        transport(new FakeServer(), {
          fetch: (async () => ({ ok: true, status: 200, headers: new Headers(), body })) as unknown as typeof fetch,
        }),
        "/agents/agt_1/exec",
      );
      const events = [];
      for await (const ev of exec.stream({ command: ["ls"] })) events.push(ev);
      expect(events).toEqual([
        { kind: "stdout", data: "a" },
        { kind: "exit", exitCode: 0, signal: null, durationMs: 1 },
      ]);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("throws the error frame of a stream that cannot reach the exit", async () => {
    const fake = new FakeServer();
    fake.on(
      "POST",
      "/agents/{agentId}/exec",
      () =>
        new Response(
          'event: stdout\ndata: {"data":"a"}\n\nevent: error\ndata: {"status":409,"error":{"code":"conflict","reason":"sandbox_lost","message":"lost","retryable":false,"retryAfterMs":null,"details":{}}}\n\n',
          { headers: { "Content-Type": "text/event-stream" } },
        ),
    );
    const it = new Exec(transport(fake), "/agents/agt_1/exec").stream({ command: ["ls"] })[Symbol.asyncIterator]();
    expect((await it.next()).value).toEqual({ kind: "stdout", data: "a" });
    await expect(it.next()).rejects.toSatisfy(
      (e) =>
        PaddockError.is(e) && e.code === "conflict" && e.reason === "sandbox_lost" && e.status === 409 && !e.retryable,
    );
  });
});

describe("agt.terminals", () => {
  beforeEach(() => FakeWebSocket.reset());

  it("maps open, list, get and close to their routes, and refuses an id that would lead to another one", async () => {
    const fake = new FakeServer();
    fake.on("PUT", "/agents/{agentId}/terminals/{terminalId}", (req) => ({
      body: { id: "t1", ...(req.body as object) },
    }));
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () => ({ body: { id: "t1" } }));
    fake.on("DELETE", "/agents/{agentId}/terminals/{terminalId}", () => ({ status: 204 }));
    fake.on("GET", "/agents/{agentId}/terminals", () => ({ body: { data: [{ id: "t1" }] } }));
    const terminals = new AgentHandle("agt_1", transport(fake)).terminals;
    await terminals.open("t1");
    await terminals.get("t1");
    expect(await terminals.list()).toEqual([{ id: "t1" }]);
    await terminals.close("t1");
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual([
      "PUT /agents/agt_1/terminals/t1",
      "GET /agents/agt_1/terminals/t1",
      "GET /agents/agt_1/terminals",
      "DELETE /agents/agt_1/terminals/t1",
    ]);
    for (const id of ["", ".", ".."]) {
      await expect(terminals.close(id)).rejects.toThrow(PaddockError);
      expect(() => terminals.attach(id)).toThrow(PaddockError);
    }
    expect(fake.requests).toHaveLength(4);
  });

  it("attaches again after a drop and yields the connection's open before the replay", async () => {
    const fake = new FakeServer();
    const terminals = new AgentHandle("agt_1", transport(fake)).terminals;
    const conn = terminals.attach("t1");
    const messages: TerminalMessage[] = [];
    const done = (async () => {
      for await (const m of conn) messages.push(m);
    })();
    const first = await nthSocket(0);
    expect(first.url).toBe("ws://paddock.test/v1/agents/agt_1/terminals/t1/attach");
    expect(first.protocols).toEqual(["paddock.terminal.v1", "bearer.pdk_test"]);
    first.open();
    first.output("hi");
    await vi.waitFor(() => expect(messages).toHaveLength(2));
    conn.write("ls\n");
    conn.resize(120, 40);
    expect(first.sent).toEqual([new TextEncoder().encode("ls\n"), JSON.stringify({ resize: { cols: 120, rows: 40 } })]);
    first.drop();
    const second = await nthSocket(1);
    second.open();
    second.output("scrollback");
    second.text({ exit: { exitCode: 0 } });
    await done;
    expect(messages).toEqual([
      { kind: "connection", state: "open" },
      { kind: "output", data: new TextEncoder().encode("hi") },
      { kind: "connection", state: "reconnecting" },
      { kind: "connection", state: "open" },
      { kind: "output", data: new TextEncoder().encode("scrollback") },
      { kind: "exit", exitCode: 0 },
    ]);
  });

  it("yields the connection's open on the first attach, before any output", async () => {
    const fake = new FakeServer();
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    (await nthSocket(0)).open();
    expect((await next).value).toEqual({ kind: "connection", state: "open" });
    conn.close();
    expect((await it.next()).done).toBe(true);
  });

  it("sends the input and the latest resize given before the first open once it opens", async () => {
    const fake = new FakeServer();
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    conn.write("echo a\n");
    conn.resize(80, 24);
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    const first = await nthSocket(0);
    conn.write(new TextEncoder().encode("echo b\n"));
    conn.resize(120, 40);
    expect(first.sent).toEqual([]);
    first.open();
    expect((await next).value).toEqual({ kind: "connection", state: "open" });
    expect(first.sent).toEqual([
      JSON.stringify({ resize: { cols: 120, rows: 40 } }),
      new TextEncoder().encode("echo a\n"),
      new TextEncoder().encode("echo b\n"),
    ]);
    first.drop();
    expect((await it.next()).value).toEqual({ kind: "connection", state: "reconnecting" });
    conn.write("lost\n");
    const reopened = it.next();
    const second = await nthSocket(1);
    second.open();
    expect((await reopened).value).toEqual({ kind: "connection", state: "open" });
    expect(second.sent).toEqual([]);
    conn.close();
  });

  it("keeps the input given while a refused first attach is attempted again, and sends it at the first open", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () =>
      errorReply(503, "unavailable", { reason: "sleeping", retryable: false }),
    );
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    conn.write("a");
    (await nthSocket(0)).drop();
    expect((await next).value).toEqual({ kind: "connection", state: "reconnecting" });
    conn.write("b");
    const opened = it.next();
    const second = await nthSocket(1);
    second.open();
    expect((await opened).value).toEqual({ kind: "connection", state: "open" });
    expect(second.sent).toEqual([new TextEncoder().encode("a"), new TextEncoder().encode("b")]);
    conn.close();
  });

  it("copies the input it keeps, and refuses more than 1 MiB of it", async () => {
    const fake = new FakeServer();
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const bytes = new TextEncoder().encode("ls\n");
    conn.write(bytes);
    bytes.fill(0);
    conn.write(new Uint8Array((1 << 20) - 3));
    expect(() => conn.write("x")).toThrow(PaddockError);
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    const first = await nthSocket(0);
    first.open();
    await next;
    expect(first.sent[0]).toEqual(new TextEncoder().encode("ls\n"));
    expect(first.sent).toHaveLength(2);
    conn.close();
  });

  it("sends nothing it kept once closed before the first open", async () => {
    const fake = new FakeServer();
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    conn.write("rm -rf build\n");
    conn.resize(80, 24);
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    const first = await nthSocket(0);
    conn.close();
    expect((await next).done).toBe(true);
    conn.write("more");
    expect(first.sent).toEqual([]);
  });

  it("gets a new token when a refused attach is a token expiry", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () => ({ body: { id: "t1" } }));
    fake.script("GET", "/agents/{agentId}/terminals/{terminalId}", errorReply(401, "unauthenticated"));
    let n = 1;
    const renew = vi.fn(() => {
      n++;
    });
    const { terminals } = new AgentHandle("agt_1", transport(fake, { credential: () => `tok_${n}`, renew }));
    const conn = terminals.attach("t1");
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    const first = await nthSocket(0);
    first.open();
    expect((await next).value).toEqual({ kind: "connection", state: "open" });
    first.drop();
    expect((await it.next()).value).toEqual({ kind: "connection", state: "reconnecting" });
    const refusedNext = it.next();
    (await nthSocket(1)).drop();
    expect((await refusedNext).value).toEqual({ kind: "connection", state: "reconnecting" });
    expect(renew).toHaveBeenCalledWith("tok_1");
    const reopened = it.next();
    const third = await nthSocket(2);
    expect(third.protocols).toEqual(["paddock.terminal.v1", "bearer.tok_2"]);
    third.open();
    expect((await reopened).value).toEqual({ kind: "connection", state: "open" });
    conn.close();
    expect((await it.next()).done).toBe(true);
  });

  it("ends with the 404 of a terminal that is gone when the attach is refused", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () => errorReply(404, "not_found"));
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const next = conn[Symbol.asyncIterator]().next();
    (await nthSocket(0)).drop();
    await expect(next).rejects.toSatisfy((e) => PaddockError.is(e) && e.status === 404);
    expect(FakeWebSocket.made).toHaveLength(1);
  });

  it.each(["drop", "fail"] as const)("ends with the 403 of a token without the terminal grant on a %s", async (how) => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () => errorReply(403, "forbidden"));
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const next = conn[Symbol.asyncIterator]().next();
    (await nthSocket(0))[how]();
    await expect(next).rejects.toSatisfy((e) => PaddockError.is(e) && e.status === 403);
  });

  it("attaches again after a refusal the terminal's GET cannot explain", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () => ({ body: { id: "t1" } }));
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    (await nthSocket(0)).drop();
    expect((await next).value).toEqual({ kind: "connection", state: "reconnecting" });
    const following = it.next();
    const second = await nthSocket(1);
    second.open();
    second.text({ exit: { exitCode: 3 } });
    expect((await following).value).toEqual({ kind: "connection", state: "open" });
    expect((await it.next()).value).toEqual({ kind: "exit", exitCode: 3 });
    expect((await it.next()).done).toBe(true);
  });

  it("ends a refused attach when the terminal's GET reports a failed wake", async () => {
    const fake = new FakeServer();
    const details = { retryAt: "2026-12-10T12:00:00.000Z" };
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () =>
      errorReply(503, "unavailable", { reason: "wake_failed", details }),
    );
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const next = conn[Symbol.asyncIterator]().next();
    (await nthSocket(0)).drop();
    await expect(next).rejects.toMatchObject({ status: 503, reason: "wake_failed", retryable: false, details });
    expect(fake.requests).toHaveLength(1);
    expect(FakeWebSocket.made).toHaveLength(1);
  });

  it("attaches again when the terminal's GET says the sandbox sleeps, since an attach wakes it", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/terminals/{terminalId}", () =>
      errorReply(503, "unavailable", { reason: "sleeping", retryable: false }),
    );
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    (await nthSocket(0)).drop();
    expect((await next).value).toEqual({ kind: "connection", state: "reconnecting" });
    const following = it.next();
    (await nthSocket(1)).open();
    expect((await following).value).toEqual({ kind: "connection", state: "open" });
    conn.close();
    expect((await it.next()).done).toBe(true);
  });

  it("yields nothing more when closed while a reconnect waits for its socket to open", async () => {
    const fake = new FakeServer();
    const conn = new AgentHandle("agt_1", transport(fake)).terminals.attach("t1");
    const it = conn[Symbol.asyncIterator]();
    const next = it.next();
    const first = await nthSocket(0);
    first.open();
    expect((await next).value).toEqual({ kind: "connection", state: "open" });
    first.drop();
    expect((await it.next()).value).toEqual({ kind: "connection", state: "reconnecting" });
    const following = it.next();
    const second = await nthSocket(1);
    second.close = () => undefined;
    conn.close();
    expect((await following).done).toBe(true);
  });
});
