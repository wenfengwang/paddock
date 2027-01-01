// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest";
import { PaddockConnectionError, PaddockError, PaddockTimeoutError } from "../src/errors.js";
import { AgentHandle } from "../src/handles.js";
import { Transport } from "../src/transport.js";
import { FakeServer, errorReply } from "../testing/index.js";

function setup(fetch?: typeof globalThis.fetch) {
  const fake = new FakeServer();
  const transport = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fetch ?? fake.fetch,
    sleep: async () => undefined,
  });
  return { fake, files: new AgentHandle("agt_1", transport).files };
}

async function caught(p: Promise<unknown> | (() => unknown)): Promise<PaddockError> {
  try {
    await (typeof p === "function" ? p() : p);
  } catch (e) {
    if (PaddockError.is(e)) return e;
    throw e;
  }
  throw new Error("expected a PaddockError");
}

describe("agt.files paths", () => {
  it.each(["..", "src/../etc", "/tmp/..", "a\ud800"])(
    "throws 400 field=path without a request for %s",
    async (path) => {
      const { fake, files } = setup();
      for (const call of [
        () => files.read(path),
        () => files.write(path, "x"),
        () => files.delete(path),
        () => files.readStream(path),
      ]) {
        const e = await caught(call);
        expect([e.status, e.code, e.details.field, e.requestId]).toEqual([400, "invalid_request", "path", null]);
      }
      expect(fake.requests).toEqual([]);
    },
  );

  it("throws the same error for a path in a query that has no UTF-8", async () => {
    const { fake, files } = setup();
    const path = "a\ud800";
    for (const call of [() => files.list({ path }), () => files.watch({ path })[Symbol.asyncIterator]().next()]) {
      expect((await caught(call)).details.field).toBe("path");
    }
    expect(fake.requests).toEqual([]);
  });

  it("encodes relative and absolute paths by segment", async () => {
    const urls: string[] = [];
    const { files } = setup(async (input) => {
      urls.push(String(input));
      return new Response(null, { status: 204 });
    });
    await files.delete("a b/c.txt", { recursive: true });
    await files.delete("/etc/hosts");
    await files.delete("notes//todo.md");
    expect(urls).toEqual([
      "http://paddock.test/v1/agents/agt_1/files/a%20b/c.txt?recursive=true",
      "http://paddock.test/v1/agents/agt_1/files/%2Fetc/hosts",
      "http://paddock.test/v1/agents/agt_1/files/notes/todo.md",
    ]);
  });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("agt.files reads and writes", () => {
  it("gives a write 10 minutes", async () => {
    vi.useFakeTimers();
    const { fake, files } = setup();
    fake.on("PUT", "/agents/{agentId}/files/{path}", () => ({ hang: true }));
    let failure: unknown;
    const write = files.write("big.bin", new Blob(["x"]).stream()).catch((e: unknown) => (failure = e));
    await vi.advanceTimersByTimeAsync(599_999);
    expect(failure).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    await write;
    expect(PaddockTimeoutError.is(failure)).toBe(true);
  });

  it("gives readStream the fetch's own body, which the caller's signal still aborts after the headers", async () => {
    let body: ReadableStream<Uint8Array> | undefined;
    const { files } = setup(async (_input, init) => {
      const signal = init!.signal!;
      body = new ReadableStream<Uint8Array>({
        start: (c) => {
          c.enqueue(new Uint8Array([1, 2]));
          signal.addEventListener("abort", () => c.error(signal.reason), { once: true });
        },
      });
      return new Response(body, { status: 200 });
    });
    const ctrl = new AbortController();
    const stream = await files.readStream("big.bin", {}, { signal: ctrl.signal });
    const reader = stream.getReader();
    expect((await reader.read()).value).toEqual(new Uint8Array([1, 2]));
    const pending = reader.read();
    ctrl.abort(new Error("stop"));
    await expect(pending).rejects.toThrow("stop");
  });

  it("refuses a readStream whose fetch gives no body stream", async () => {
    const { files } = setup(async () => ({ ok: true, status: 200, headers: new Headers() }) as Response);
    const e = await caught(files.readStream("a.txt"));
    expect([e.status, e.code, e.details.field]).toEqual([400, "invalid_request", "fetch"]);
  });

  it("surfaces a body that fails midway as a PaddockConnectionError", async () => {
    const { files } = setup(async () => {
      let sent = false;
      const body = new ReadableStream<Uint8Array>({
        pull: (c) => {
          if (sent) throw new TypeError("terminated");
          sent = true;
          c.enqueue(new Uint8Array([1]));
        },
      });
      return new Response(body, { status: 200 });
    });
    await expect(files.read("f.bin")).rejects.toSatisfy((e) => PaddockConnectionError.is(e));
  });

  it("refuses bytes that disagree with the response's Content-Range or Content-Length, retrying them", async () => {
    const { fake, files } = setup();
    const short = new Response(new Uint8Array([3, 4]), { status: 206, headers: { "Content-Range": "bytes 2-4/10" } });
    fake.on("GET", "/agents/{agentId}/files/{path}", () => short.clone());
    await expect(files.read("f.bin", { range: { start: 2, end: 4 } })).rejects.toSatisfy(
      (e) => PaddockConnectionError.is(e) && /2 bytes arrived of the 3/.test((e as Error).message),
    );
    expect(fake.requests).toHaveLength(3);
    const whole = setup(async () => {
      const r = new Response(new Uint8Array([1, 2]));
      return {
        ok: true,
        status: 200,
        headers: new Headers({ "Content-Length": "5" }),
        arrayBuffer: () => r.arrayBuffer(),
      } as Response;
    });
    await expect(whole.files.read("f.bin")).rejects.toSatisfy((e) => PaddockConnectionError.is(e));
    const noRange = setup();
    noRange.fake.on("GET", "/agents/{agentId}/files/{path}", () => new Response(new Uint8Array([1]), { status: 206 }));
    const e = await caught(noRange.files.read("f.bin", { range: { start: 0, end: 0 } }));
    expect([e.status, e.code]).toEqual([206, "internal"]);
  });

  it("reads a range and surfaces 416 as a PaddockError", async () => {
    const { fake, files } = setup();
    fake.on("GET", "/agents/{agentId}/files/{path}", (req) =>
      req.headers.range === "bytes=2-4"
        ? new Response(new Uint8Array([3, 4, 5]), { status: 206, headers: { "Content-Range": "bytes 2-4/10" } })
        : errorReply(416, "range_not_satisfiable"),
    );
    expect(await files.read("f.bin", { range: { start: 2, end: 4 } })).toEqual({
      data: new Uint8Array([3, 4, 5]),
      size: 10,
      range: { start: 2, end: 4 },
    });
    const e = await caught(files.read("f.bin", { range: { suffix: 99 } }));
    expect([e.status, e.code]).toEqual([416, "range_not_satisfiable"]);
    expect(fake.requests.at(-1)?.headers.range).toBe("bytes=-99");
  });

  it("streams a read", async () => {
    const { fake, files } = setup();
    fake.on("GET", "/agents/{agentId}/files/{path}", () => new Response("hello"));
    const stream = await files.readStream("a.txt");
    expect(await new Response(stream).text()).toBe("hello");
  });

  it("writes a 5 MiB stream with bounded memory", async () => {
    const chunk = 64 * 1024;
    const total = 5 * 1024 * 1024;
    let produced = 0;
    let consumed = 0;
    let most = 0;
    const source = new ReadableStream<Uint8Array>({
      pull(controller) {
        if (produced >= total) return controller.close();
        produced += chunk;
        most = Math.max(most, produced - consumed);
        controller.enqueue(new Uint8Array(chunk));
      },
    });
    const { files } = setup(async (_input, init) => {
      expect((init as { duplex?: string }).duplex).toBe("half");
      const reader = (init?.body as ReadableStream<Uint8Array>).getReader();
      for (;;) {
        const r = await reader.read();
        if (r.done) break;
        consumed += r.value.byteLength;
      }
      return new Response(JSON.stringify({ path: "big.bin", size: consumed }), { status: 200 });
    });
    const entry = await files.write("big.bin", source);
    expect(entry).toEqual({ path: "big.bin", size: total });
    expect(consumed).toBe(total);
    expect(most).toBeLessThanOrEqual(4 * chunk);
  });

  it("counts a delete's 404 after an unanswered attempt as done", async () => {
    const { fake, files } = setup();
    fake.on("DELETE", "/agents/{agentId}/files/{path}", () => errorReply(404, "not_found"));
    fake.script("DELETE", "/agents/{agentId}/files/{path}", errorReply(500, "internal"));
    await expect(files.delete("gone.txt")).resolves.toBeUndefined();
    expect(fake.requests).toHaveLength(2);
    const fresh = setup();
    fresh.fake.on("DELETE", "/agents/{agentId}/files/{path}", () => errorReply(404, "not_found"));
    expect((await caught(fresh.files.delete("gone.txt"))).status).toBe(404);
  });
});

describe("agt.files.watch", () => {
  it("emits resync again after a reconnect", async () => {
    const { fake, files } = setup();
    fake.sse("/agents/{agentId}/file-watch");
    const watch = files.watch({ path: "src" });
    const it = watch[Symbol.asyncIterator]();
    const resync = it.next();
    const first = await fake.connection(0);
    expect(first.request.query).toEqual({ path: "src" });
    first.send("resync", {});
    first.send("change", { path: "src/a.ts", change: "moved", to: "src/b.ts" });
    expect((await resync).value).toEqual({ kind: "resync" });
    expect((await it.next()).value).toEqual({ kind: "change", path: "src/a.ts", change: "moved", to: "src/b.ts" });
    first.drop();
    const next = it.next();
    (await fake.connection(1)).send("resync", {});
    expect((await next).value).toEqual({ kind: "resync" });
    watch.close();
  });
});
