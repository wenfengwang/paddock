// SPDX-License-Identifier: Apache-2.0

import { webcrypto } from "node:crypto";
import { readFileSync } from "node:fs";
import { createContext, runInContext } from "node:vm";
import { describe, expect, it } from "vitest";
import type * as Client from "../src/index.js";

interface Sent {
  url: string;
  method: string;
  headers: Record<string, string>;
  body: Uint8Array | string | undefined;
}

interface Answer {
  status?: number;
  headers?: Record<string, string>;
  body?: Uint8Array | string;
  noStream?: boolean;
}

class FakeFileReader {
  result: ArrayBuffer | null = null;
  error: Error | null = null;
  onload: (() => void) | null = null;
  onerror: (() => void) | null = null;

  readAsArrayBuffer(blob: { bytes?: Uint8Array }): void {
    setTimeout(() => {
      if (!blob.bytes) {
        this.error = new Error("not a Blob");
        this.onerror?.();
        return;
      }
      this.result = blob.bytes.slice().buffer;
      this.onload?.();
    });
  }
}

function headerBag(headers: Record<string, string>): { get(name: string): string | null } {
  const lower = Object.fromEntries(Object.entries(headers).map(([k, v]) => [k.toLowerCase(), v]));
  return { get: (name) => lower[name.toLowerCase()] ?? null };
}

function streamOf(bytes: Uint8Array): ReadableStream<Uint8Array> {
  return new ReadableStream({
    start(c) {
      c.enqueue(bytes);
      c.close();
    },
  });
}

/**
 * The built client in a context with only the globals of the SDK's platform contract (design/spec/264 section 8.6),
 * and a fetch whose response is a plain object with a body stream, as expo/fetch's is.
 */
function contractClient(answer: (sent: Sent) => Answer, options: { fileReader?: boolean } = {}) {
  const context = createContext({
    console,
    setTimeout,
    clearTimeout,
    AbortController,
    TextEncoder,
    TextDecoder,
    crypto: { getRandomValues: <T extends ArrayBufferView>(a: T) => webcrypto.getRandomValues(a as never) as T },
    ...(options.fileReader ? { FileReader: FakeFileReader } : {}),
  });
  const module = { exports: {} as typeof Client };
  const source = readFileSync(new URL("../dist/index.cjs", import.meta.url), "utf8");
  runInContext(`(function (module, exports) {\n${source}\n})`, context)(module, module.exports);
  const sent: Sent[] = [];
  const fetch = async (url: string, init: { method: string; headers: Record<string, string>; body?: unknown }) => {
    const request: Sent = {
      url,
      method: init.method,
      headers: init.headers,
      body: init.body as Uint8Array | string | undefined,
    };
    sent.push(request);
    const a = answer(request);
    const status = a.status ?? 200;
    const bytes = typeof a.body === "string" ? new TextEncoder().encode(a.body) : (a.body ?? new Uint8Array());
    return {
      ok: status >= 200 && status < 300,
      status,
      headers: headerBag(a.headers ?? {}),
      ...(a.noStream ? {} : { body: streamOf(bytes) }),
      arrayBuffer: async () => bytes.slice().buffer,
      text: async () => new TextDecoder().decode(bytes),
    };
  };
  const client = new module.exports.PaddockClient({
    baseUrl: "https://api.paddock.test",
    fetch: fetch as unknown as typeof globalThis.fetch,
    token: async () => ({ token: "pdk_at_test" }) as Client.ClientToken,
    maxRetries: 0,
  });
  return { client, sent, sdk: module.exports };
}

const file = new TextEncoder().encode("0123456789");

function ranged(sent: Sent): Answer {
  const m = /^bytes=(\d+)-(\d+)$/.exec(sent.headers.Range ?? "");
  if (!m) return { body: file, headers: { "Content-Length": String(file.byteLength) } };
  const start = Number(m[1]);
  const end = Math.min(Number(m[2]), file.byteLength - 1);
  return {
    status: 206,
    body: file.subarray(start, end + 1),
    headers: { "Content-Range": `bytes ${start}-${end}/${file.byteLength}` },
  };
}

describe("the client with only the globals of its platform contract", () => {
  it("reads a file, a range of it, a stream of it and an attachment from the fetch's own response", async () => {
    const { client } = contractClient(ranged);
    const files = client.agent("agt_1").files;
    const whole = await files.read("a.txt");
    expect([new TextDecoder().decode(whole.data), whole.size, whole.range]).toEqual(["0123456789", 10, null]);
    const part = await files.read("a.txt", { range: { start: 2, end: 4 } });
    expect([new TextDecoder().decode(part.data), part.size, part.range]).toEqual(["234", 10, { start: 2, end: 4 }]);
    const stream = await files.readStream("a.txt", { range: { start: 6, end: 9 } });
    expect(await new Response(stream).text()).toBe("6789");
    const att = await client.session("ses_1").readAttachment("msg_1", "a.txt", { range: { start: 0, end: 1 } });
    expect(new TextDecoder().decode(att.data)).toBe("01");
  });

  it("refuses bytes that disagree with what the response declared", async () => {
    const { client, sdk } = contractClient(() => ({
      status: 206,
      body: "[object ReadableStream]",
      headers: { "Content-Range": "bytes 0-60009/60010" },
    }));
    const e = await client
      .agent("agt_1")
      .files.read("a.txt", { range: { start: 0, end: 1048575 } })
      .catch((x: unknown) => x);
    expect(sdk.PaddockConnectionError.is(e)).toBe(true);
    expect((e as Error).message).toMatch(/23 bytes arrived of the 60010/);
  });

  it("refuses a stream read from a fetch that gives no body stream", async () => {
    const { client, sdk } = contractClient(() => ({ body: "x", noStream: true }));
    const e = await client
      .agent("agt_1")
      .files.readStream("a.txt")
      .catch((x: unknown) => x);
    expect(sdk.PaddockError.is(e) && [e.status, e.details.field]).toEqual([400, "fetch"]);
  });

  it("writes attachments given as bytes, as a Blob and as a Blob without arrayBuffer(), then the message", async () => {
    const { client, sent } = contractClient(
      ({ method, url }) => ({ body: method === "PUT" ? JSON.stringify({ name: url.split("/").at(-1) }) : "{}" }),
      { fileReader: true },
    );
    const blob = { size: 4, type: "text/plain", arrayBuffer: async () => new TextEncoder().encode("blob").buffer };
    const nativeBlob = { size: 6, type: "image/png", bytes: new TextEncoder().encode("native") };
    await client.session("ses_1").send({
      messageId: "msg_1",
      text: "files",
      attachments: [
        { name: "bytes.bin", data: new TextEncoder().encode("bytes") },
        { name: "ü blob.txt", data: blob as unknown as Blob },
        { name: "native.png", data: nativeBlob as unknown as Blob },
      ],
    });
    const at = "https://api.paddock.test/v1/sessions/ses_1/messages";
    const text = (body: Sent["body"]) => (typeof body === "string" ? body : new TextDecoder().decode(body));
    const message = {
      messageId: "msg_1",
      text: "files",
      attachments: [{ name: "bytes.bin" }, { name: "%C3%BC%20blob.txt" }, { name: "native.png" }],
    };
    expect(sent.map((s) => [s.method, s.url, s.headers["Content-Type"], text(s.body)])).toEqual([
      ["PUT", `${at}/msg_1/attachments/bytes.bin`, "application/octet-stream", "bytes"],
      ["PUT", `${at}/msg_1/attachments/%C3%BC%20blob.txt`, "text/plain", "blob"],
      ["PUT", `${at}/msg_1/attachments/native.png`, "image/png", "native"],
      ["POST", at, "application/json", JSON.stringify({ message })],
    ]);
  });

  it("refuses an attachment it cannot read before sending, naming it, with an input error", async () => {
    const { client, sent, sdk } = contractClient(() => ({ body: "{}" }));
    for (const data of [{ uri: "file:///a.png" }, { size: 3, type: "image/png" }]) {
      const e = await client
        .session("ses_1")
        .send({ text: "x", attachments: [{ name: "a.png", data: data as unknown as Blob }] })
        .catch((x: unknown) => x);
      expect(sdk.PaddockConnectionError.is(e)).toBe(false);
      expect(sdk.PaddockError.is(e) && [e.status, e.code, e.details.field, e.requestId]).toEqual([
        400,
        "invalid_request",
        "attachments",
        null,
      ]);
      expect((e as Error).message).toContain('"a.png"');
    }
    expect(sent).toEqual([]);
  });

  it("makes its own Idempotency-Key and query string", async () => {
    const { client, sent } = contractClient(() => ({ body: '{"data":[],"nextCursor":null}' }));
    await client.session("ses_1").update({ metadata: { a: 1 } });
    await client.agent("agt_1").files.list({ path: "a b/c+d!", recursive: true });
    expect(sent[0]!.headers["Idempotency-Key"]).toMatch(
      /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
    );
    expect(sent[1]!.url).toBe("https://api.paddock.test/v1/agents/agt_1/files?path=a%20b%2Fc%2Bd!&recursive=true");
  });

  it("checks its baseUrl without URL", () => {
    const { sdk } = contractClient(() => ({}));
    const make = (baseUrl: string) => () => new sdk.PaddockClient({ baseUrl, token: async () => ({}) as never });
    for (const ok of [
      "https://api.paddockai.dev",
      "http://127.0.0.1:8080/",
      "https://[::1]:443/paddock",
      "https://bücher.example",
    ]) {
      expect(make(ok)).not.toThrow();
    }
    for (const bad of ["/paddock", "ftp://h", "https://", "https://u@h", "https://h?x", "https://h/a b"]) {
      expect(make(bad)).toThrow(/not an absolute http or https URL/);
    }
  });
});
