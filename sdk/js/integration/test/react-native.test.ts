// SPDX-License-Identifier: Apache-2.0

import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { runInContext } from "node:vm";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import type * as Client from "@paddockai/client";
import type * as ServerSDK from "@paddockai/server";
import { agent, mint, paddock, server, unique, until } from "./helpers";
import type { ChatResult } from "./react-app";
import {
  hermesBundle,
  reactNativeRuntime,
  reactNativeRuntimeSource,
  type ReactNativeRuntime,
} from "./react-native-runtime";

const require = createRequire(import.meta.url);
let dir: string;
let runtimeSource: string;
let clientSource: string;
let serverSource: string;
let reactSource: string;

beforeAll(async () => {
  dir = mkdtempSync(join(tmpdir(), "paddock-rn-"));
  [runtimeSource, clientSource, serverSource, reactSource] = await Promise.all([
    reactNativeRuntimeSource(),
    hermesBundle(require.resolve("@paddockai/client"), "PaddockClientSDK"),
    hermesBundle(require.resolve("@paddockai/server"), "PaddockServerSDK"),
    hermesBundle(fileURLToPath(new URL("./react-app.ts", import.meta.url)), "ReactApp", {
      define: { "process.env.NODE_ENV": JSON.stringify("development") },
    }),
  ]);
});

afterAll(() => rmSync(dir, { recursive: true, force: true }));

function hermesCompiles(name: string, source: string): void {
  const js = join(dir, `${name}.js`);
  writeFileSync(js, source);
  const hermesc = join(dirname(require.resolve("hermes-compiler/package.json")), "hermesc/linux64-bin/hermesc");
  const res = spawnSync(hermesc, ["-emit-binary", "-out", join(dir, `${name}.hbc`), js], { encoding: "utf8" });
  expect(res.stderr).not.toMatch(/error:/);
  expect(res.status).toBe(0);
}

type ClientModule = typeof Client;

/** The client in a fresh React Native runtime, with the runtime's global fetch, expo/fetch, or one wrapping it. */
function reactNativeClient(
  options: Omit<Client.PaddockClientOptions, "baseUrl" | "fetch">,
  wrap?: (runtime: ReactNativeRuntime) => typeof fetch,
): {
  client: Client.PaddockClient;
  sdk: ClientModule;
  runtime: ReactNativeRuntime;
} {
  const runtime = reactNativeRuntime(runtimeSource);
  const sdk = runtime.load<{ default: ClientModule }>(clientSource, "PaddockClientSDK").default;
  const fetch = wrap?.(runtime);
  return { client: new sdk.PaddockClient({ baseUrl: server().baseUrl, ...options, fetch }), sdk, runtime };
}

function same(a: Uint8Array, b: Uint8Array): boolean {
  return Buffer.compare(Buffer.from(a.buffer, a.byteOffset, a.byteLength), Buffer.from(b)) === 0;
}

async function readAll(stream: ReadableStream<Uint8Array>): Promise<Uint8Array> {
  const chunks: Uint8Array[] = [];
  const reader = stream.getReader();
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(Buffer.from(value.buffer, value.byteOffset, value.byteLength));
  }
  return Buffer.concat(chunks);
}

const markdown = new TextEncoder().encode("# merged\n\n" + "candidate | score | note\n".repeat(2400));

describe("the React Native runtime of these tests", () => {
  it("compiles, with the client, the server SDK and React with the client, to Hermes bytecode", () => {
    hermesCompiles("react-native-runtime", runtimeSource);
    hermesCompiles("client", clientSource);
    hermesCompiles("server", serverSource);
    hermesCompiles("react", reactSource);
  });

  it("is React Native's own: whatwg-fetch's Response turns a stream into text, and crypto has no randomUUID", async () => {
    const runtime = reactNativeRuntime(runtimeSource);
    const run = (code: string) => runInContext(code, runtime.context) as unknown;
    expect(run("'body' in new Response('x')")).toBe(false);
    expect(await run("new Response(new ReadableStream({ start: (c) => c.close() })).text()")).toBe(
      "[object ReadableStream]",
    );
    expect(run("typeof crypto.randomUUID")).toBe("undefined");
    expect(run("new Blob(['a']).arrayBuffer")).toBeUndefined();
  });
});

describe("the client on React Native's own JavaScript, with expo/fetch", () => {
  it("watches a session as its frames stream, and reconnects after a dropped stream", async () => {
    const p = paddock();
    const id = await agent(p);
    const created = await p.agent(id).sessions.create({});
    let dropped = false;
    const dropOnce =
      (runtime: ReactNativeRuntime): typeof fetch =>
      async (input, init) => {
        const res = await runtime.fetch(input, init);
        if (dropped || !/\/watch$/.test(String(input))) return res;
        const reader = res.body!.getReader();
        let seen = "";
        const body = new runtime.ReadableStream<Uint8Array>({
          async pull(controller) {
            if (/event: synced\n[\s\S]*event: (item|delta)\n/.test(seen)) {
              dropped = true;
              await reader.cancel();
              controller.error(new TypeError("Network request failed"));
              return;
            }
            const { done, value } = await reader.read();
            if (done) return controller.close();
            seen += Buffer.from(value).toString("utf8");
            controller.enqueue(value);
          },
        });
        return { ok: res.ok, status: res.status, headers: res.headers, body } as Response;
      };
    const { client } = reactNativeClient(
      { token: () => mint(p, id, { author: { id: "u" }, grants: ["sessions:send"], session: created.session.id }) },
      dropOnce,
    );
    const ses = client.session(created.session.id);
    const watch = ses.watch();
    const first = await until(watch, (u) => u.kind === "synced");
    expect(first.some((u) => u.kind === "snapshot")).toBe(true);
    await ses.send({ text: "from react native" });
    const live = await until(watch, (u: Client.ViewUpdate) => {
      const { message, state } = u.kind === "item" ? u.item : {};
      return message?.kind === "assistant.text" && state === "complete" && message.text === "echo: from react native";
    });
    watch.close();
    expect(dropped).toBe(true);
    expect(live.some((u) => u.kind === "connection" && u.state === "reconnecting")).toBe(true);
    expect(live.filter((u) => u.kind === "item").length).toBeGreaterThan(1);
  });

  it("reads a file whole, by range and as a stream, and an attachment by range: the file's own bytes", async () => {
    const p = paddock();
    const id = await agent(p);
    await p.agent(id).files.write("notes/merged.md", markdown);
    const created = await p.agent(id).sessions.create({});
    const receipt = await p.session(created.session.id).send({
      text: "an image",
      attachments: [{ name: "IMG_1.png", data: markdown, mediaType: "image/png" }],
    });
    const { client } = reactNativeClient({
      token: (scope) =>
        mint(p, id, {
          author: { id: "u" },
          grants: "sessionId" in scope ? [] : ["files:read"],
          session: "sessionId" in scope ? scope.sessionId : null,
        }),
    });
    const files = client.agent(id).files;
    const size = markdown.byteLength;

    const whole = await files.read("notes/merged.md");
    expect([same(whole.data, markdown), whole.size, whole.range]).toEqual([true, size, null]);
    const first = await files.read("notes/merged.md", { range: { start: 0, end: 1024 * 1024 - 1 } });
    expect([same(first.data, markdown), first.size, first.range]).toEqual([true, size, { start: 0, end: size - 1 }]);
    const middle = await files.read("notes/merged.md", { range: { start: 1000, end: 1999 } });
    expect([same(middle.data, markdown.subarray(1000, 2000)), middle.range]).toEqual([
      true,
      { start: 1000, end: 1999 },
    ]);

    const streamed = await readAll(
      await files.readStream("notes/merged.md", { range: { start: 0, end: 1024 * 1024 } }),
    );
    expect(same(streamed, markdown)).toBe(true);
    const tail = await readAll(await files.readStream("notes/merged.md", { range: { suffix: 10 } }));
    expect(same(tail, markdown.subarray(size - 10))).toBe(true);

    const ses = client.session(created.session.id);
    const att = await ses.readAttachment(receipt.messageId, "IMG_1.png", {
      range: { start: 0, end: 4 * 1024 * 1024 - 1 },
    });
    expect([same(att.data, markdown), att.size, att.range]).toEqual([true, size, { start: 0, end: size - 1 }]);
    const part = await ses.readAttachment(receipt.messageId, "IMG_1.png", { range: { start: 10, end: 19 } });
    expect(same(part.data, markdown.subarray(10, 20))).toBe(true);
  });

  it("sends attachments given as bytes and as React Native's Blob from expo/fetch, under the names given", async () => {
    const notes = "notes taken on a phone";
    const files: Server = createServer((_, res) => res.writeHead(200, { "Content-Type": "text/plain" }).end(notes));
    await new Promise<void>((resolve) => files.listen(0, "127.0.0.1", resolve));
    try {
      const p = paddock();
      const id = await agent(p);
      const created = await p.agent(id).sessions.create({});
      const { client, runtime } = reactNativeClient({
        token: () => mint(p, id, { author: { id: "u" }, grants: ["sessions:send"], session: created.session.id }),
      });
      const address = files.address() as { port: number };
      const blob = await (await runtime.fetch(`http://127.0.0.1:${address.port}/notes.txt`)).blob();
      expect(blob).toBeInstanceOf(runtime.Blob);
      const named = ['notes "v2".txt', "ü-photo.png", "back\\slash.bin"];
      const receipt = await client.session(created.session.id).send({
        text: "see the files",
        attachments: [
          { name: named[0]!, mediaType: "text/plain", data: blob },
          { name: named[1]!, mediaType: "image/png", data: markdown },
          { name: named[2]!, data: new Uint8Array([0, 1, 2, 255]) },
        ],
      });
      const back = p.session(created.session.id);
      const texts = await Promise.all(named.map((n) => back.readAttachment(receipt.messageId, n)));
      expect(new TextDecoder().decode(texts[0]!.data)).toBe(notes);
      expect(same(texts[1]!.data, markdown)).toBe(true);
      expect([...texts[2]!.data]).toEqual([0, 1, 2, 255]);
      expect(runtime.bodies.map((b) => Buffer.from(b).toString("latin1"))).toContain(notes);
    } finally {
      await new Promise((resolve) => files.close(resolve));
    }
  });

  it("refuses an attachment it cannot read before any request, naming it, and not as a connection error", async () => {
    const p = paddock();
    const id = await agent(p);
    const created = await p.agent(id).sessions.create({});
    let fetched = 0;
    const { client, sdk } = reactNativeClient(
      { token: () => mint(p, id, { author: { id: "u" }, grants: ["sessions:send"], session: created.session.id }) },
      (runtime) => async (input, init) => {
        fetched++;
        return await runtime.fetch(input, init);
      },
    );
    const unreadable = [
      { uri: "file:///var/mobile/photo.jpg", name: "photo.jpg", type: "image/jpeg" },
      { size: 3, type: "image/png" },
    ];
    for (const data of unreadable) {
      const e = await client
        .session(created.session.id)
        .send({ text: "x", attachments: [{ name: "photo.jpg", data: data as unknown as Blob }] })
        .catch((x: unknown) => x);
      expect(sdk.PaddockConnectionError.is(e)).toBe(false);
      expect(sdk.PaddockError.is(e) && [e.status, e.code, e.details.field, e.requestId]).toEqual([
        400,
        "invalid_request",
        "attachments",
        null,
      ]);
      expect((e as Error).message).toContain('"photo.jpg"');
    }
    expect(fetched).toBe(0);
  });

  it("attaches to a terminal over React Native's WebSocket", async () => {
    const p = paddock();
    const id = await agent(p);
    const term = unique("t");
    await p.agent(id).terminals.open(term, { command: ["sh"] });
    try {
      const { client } = reactNativeClient({
        token: () => mint(p, id, { author: { id: "u" }, grants: ["terminal"] }),
      });
      const conn = client.agent(id).terminals.attach(term);
      conn.write("echo rn-$((40+2))\n");
      let text = "";
      const opened: string[] = [];
      for await (const m of conn) {
        if (m.kind === "output") text += Buffer.from(m.data).toString("utf8");
        else if (m.kind === "connection") opened.push(m.state);
        if (text.includes("rn-42")) break;
      }
      expect(opened[0]).toBe("open");
      expect(text).toContain("rn-42");
    } finally {
      await p.agent(id).terminals.close(term);
    }
  });

  it("streams an exec through expo/fetch, as the server SDK's stream reads its body", async () => {
    const p = paddock();
    const id = await agent(p);
    const runtime = reactNativeRuntime(runtimeSource);
    const sdk = runtime.load<{ default: typeof ServerSDK }>(serverSource, "PaddockServerSDK").default;
    const rn = new sdk.Paddock({ baseUrl: server().baseUrl, credential: server().credential });
    const events: ServerSDK.ExecEvent[] = [];
    for await (const ev of rn.agent(id).exec.stream({ command: ["sh", "-c", "echo out; echo err >&2"] })) {
      events.push(ev);
    }
    expect(
      events
        .filter((e) => e.kind === "stdout")
        .map((e) => (e as { data: string }).data)
        .join(""),
    ).toBe("out\n");
    expect(
      events
        .filter((e) => e.kind === "stderr")
        .map((e) => (e as { data: string }).data)
        .join(""),
    ).toBe("err\n");
    expect(events.at(-1)).toMatchObject({ kind: "exit", exitCode: 0 });
  });
});

describe("@paddockai/react on React Native's own JavaScript, with expo/fetch", () => {
  it("renders useSession, useTimeline and useComposer", async () => {
    const p = paddock();
    const id = await agent(p);
    const runtime = reactNativeRuntime(runtimeSource);
    const app = runtime.load<{ chat(options: Client.PaddockClientOptions, agentId: string): Promise<ChatResult> }>(
      reactSource,
      "ReactApp.default ?? ReactApp",
    );
    const result = await app.chat(
      {
        baseUrl: server().baseUrl,
        token: (scope) =>
          mint(p, id, {
            author: { id: "usr_rn" },
            grants: ["sessions:manage"],
            session: "sessionId" in scope ? scope.sessionId : null,
          }),
      },
      id,
    );
    expect(result.texts).toEqual(expect.arrayContaining(["echo: hello from react", "echo: and again"]));
    expect(result).toMatchObject({ connection: "live", listed: true, pendingLeft: 0 });
  });
});
