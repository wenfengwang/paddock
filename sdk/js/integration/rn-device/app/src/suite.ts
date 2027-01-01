// SPDX-License-Identifier: Apache-2.0

import { fetch as expoFetch } from "expo/fetch";
import { Platform } from "react-native";
import {
  PaddockClient,
  PaddockConnectionError,
  PaddockError,
  type Grant,
  type Item,
  type SessionHandle,
  type ViewUpdate,
} from "@paddockai/client";
import { Paddock } from "@paddockai/server";
import { concat, pattern, sameBytes, seeded } from "./bytes";
import { host, type Plan } from "./control";

const fetch = expoFetch as unknown as typeof globalThis.fetch;
const author = { id: "usr_rn_device" };

export interface Context {
  plan: Plan;
  paddock: Paddock;
  agentId: string;
  sessionId: string;
}

export interface Case {
  name: string;
  run(ctx: Context): Promise<void>;
}

function check(ok: boolean, message: string): asserts ok {
  if (!ok) throw new Error(message);
}

function equal<T>(what: string, got: T, want: T): void {
  const g = JSON.stringify(got);
  const w = JSON.stringify(want);
  check(g === w, `${what}: got ${g}, want ${w}`);
}

function client(ctx: Context, grants: Grant[], o: { baseUrl?: string; maxRetries?: number } = {}): PaddockClient {
  const tokens = ctx.paddock.project(ctx.plan.projectId).tokens;
  return new PaddockClient({
    baseUrl: o.baseUrl ?? ctx.plan.baseUrl,
    fetch,
    ...(o.maxRetries === undefined ? {} : { maxRetries: o.maxRetries }),
    token: (scope) =>
      "sessionId" in scope
        ? tokens.create({
            author,
            grants: grants.filter((g) => g !== "terminal" && !g.startsWith("files:")),
            session: scope.sessionId,
          })
        : tokens.create({ author, grants, agents: scope.agentIds }),
  });
}

async function fixture(ctx: Context, seed: number, size: number, type: string): Promise<Blob> {
  const res = await expoFetch(`${ctx.plan.fixturesUrl}/${seed}/${size}?type=${encodeURIComponent(type)}`);
  check(res.ok, `fixture ${seed}/${size}: HTTP ${res.status}`);
  const blob = await res.blob();
  equal("the fixture Blob's size", blob.size, size);
  equal("the fixture Blob's type", blob.type, type);
  return blob;
}

async function until<T>(it: AsyncIterable<T>, done: (v: T) => boolean, timeoutMs = 60_000): Promise<T[]> {
  const seen: T[] = [];
  const iter = it[Symbol.asyncIterator]();
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    let timer: ReturnType<typeof setTimeout> | undefined;
    const timeout = new Promise<never>((_, reject) => {
      timer = setTimeout(
        () => reject(new Error(`not seen in ${timeoutMs} ms; seen: ${seen.map((s) => JSON.stringify(s)).join(" | ")}`)),
        Math.max(0, deadline - Date.now()),
      );
    });
    const next = await Promise.race([iter.next(), timeout]).finally(() => clearTimeout(timer));
    if (next.done) throw new Error(`the watch ended; seen: ${seen.map((s) => JSON.stringify(s)).join(" | ")}`);
    seen.push(next.value);
    if (done(next.value)) return seen;
  }
}

function item(u: ViewUpdate): Item | null {
  return u.kind === "item" ? u.item : null;
}

function completeText(u: ViewUpdate): string | null {
  const it = item(u);
  return it?.message?.kind === "assistant.text" && it.state === "complete" ? it.message.text : null;
}

function turnEnded(u: ViewUpdate): boolean {
  const t = u.kind === "turn" ? (u as unknown as { turn: { state: string; threadId: string } }).turn : null;
  return t !== null && t.threadId === "main" && t.state !== "running";
}

function noDuplicateItems(what: string, updates: ViewUpdate[], o: { skipText?: boolean } = {}): void {
  const keys = updates
    .map(item)
    .filter((i) => i !== null && !(o.skipText && i.message?.kind === "assistant.text"))
    .map((i) => `${i?.id}:${JSON.stringify(i)}`);
  const repeated = keys.filter((k, i) => keys.indexOf(k) !== i);
  check(repeated.length === 0, `${what} delivered the same item twice: ${repeated.join(" | ")}`);
}

async function rejection(p: PromiseLike<unknown>): Promise<unknown> {
  try {
    await p;
  } catch (e) {
    return e;
  }
  throw new Error("expected the call to fail");
}

function paddockError(what: string, e: unknown, want: { status: number; code: string; local: boolean }): void {
  check(PaddockError.is(e), `${what}: want a PaddockError, got ${String(e)}`);
  const err = e as PaddockError;
  check(!PaddockConnectionError.is(e), `${what}: a PaddockError is not a connection error`);
  equal(`${what}: status`, err.status, want.status);
  equal(`${what}: code`, err.code, want.code);
  check(
    want.local ? err.requestId === null : typeof err.requestId === "string",
    `${what}: requestId ${String(err.requestId)} for a ${want.local ? "local" : "server"} error`,
  );
}

async function readAll(stream: ReadableStream<Uint8Array>): Promise<Uint8Array> {
  const reader = stream.getReader();
  const chunks: Uint8Array[] = [];
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return concat(chunks);
    chunks.push(value);
  }
}

async function sendAndRead(
  ses: SessionHandle,
  attachment: { name: string; mediaType: string; data: Blob | Uint8Array },
  want: Uint8Array,
): Promise<string> {
  const receipt = await ses.send({ text: `attachment ${attachment.name}`, attachments: [attachment] });
  const read = await ses.readAttachment(receipt.messageId, attachment.name);
  sameBytes(`the uploaded ${attachment.name}`, read.data, want);
  return receipt.messageId;
}

const big = pattern(seeded.big.seed, seeded.big.size);

function own(ctx: Context): { agentId: string; sessionId: string } {
  check(ctx.agentId !== "" && ctx.sessionId !== "", "no agent and session of the app's own: the first case failed");
  return { agentId: ctx.agentId, sessionId: ctx.sessionId };
}

export const cases: Case[] = [
  {
    name: "creates an agent with the server SDK and a session with the client SDK",
    async run(ctx) {
      const agents = ctx.paddock.project(ctx.plan.projectId).agents;
      const agent = await agents.create({ template: ctx.plan.template }, { author });
      equal("the agent read back", (await ctx.paddock.agent(agent.id).get()).id, agent.id);
      ctx.agentId = agent.id;
      const c = client(ctx, ["sessions:manage"]);
      const metadata = { platform: Platform.OS, text: "数据 ✓" };
      const created = await c.agent(agent.id).sessions.create({ metadata });
      equal("created", created.created, true);
      const got = await c.session(created.session.id).get();
      equal("the session read back", [got.id, got.agentId, got.metadata], [created.session.id, agent.id, metadata]);
      ctx.sessionId = created.session.id;
    },
  },
  {
    name: "watches a session as its reply streams, then resumes a new watch from the cursor",
    async run(ctx) {
      const ses = client(ctx, ["sessions:send"]).session(own(ctx).sessionId);
      const text = `hello from ${Platform.OS} ✓ 数据`;
      const watch = ses.watch();
      let cursor: string | null;
      try {
        const first = await until(watch, (u) => u.kind === "synced");
        check(
          first.some((u) => u.kind === "snapshot"),
          "a watch without since starts with a snapshot",
        );
        await ses.send({ text });
        const live = await until(watch, (u) => completeText(u) === `echo: ${text}`);
        check(live.filter((u) => u.kind === "item").length > 1, "the reply arrives as more than one item update");
        await until(watch, turnEnded);
        cursor = watch.cursor;
      } finally {
        watch.close();
      }
      check(cursor !== null, "the watch has a cursor");
      await ses.send({ text: "after the cursor" });
      const resumed = ses.watch({ since: cursor });
      try {
        const later = await until(resumed, (u) => completeText(u) === "echo: after the cursor");
        check(!later.some((u) => u.kind === "snapshot"), "a watch from a cursor has no snapshot");
        const input = (u: ViewUpdate) => {
          const message = item(u)?.message;
          return message?.kind === "user.text" && message.text === "after the cursor";
        };
        check(later.some(input), "a watch from a cursor delivers the message sent after it");
        noDuplicateItems("a watch from a cursor", later);
      } finally {
        resumed.close();
      }
    },
  },
  {
    name: "resumes a watch from its cursor after its connection is cut mid-stream",
    async run(ctx) {
      const ses = client(ctx, ["sessions:send"], { baseUrl: ctx.plan.proxyUrl }).session(own(ctx).sessionId);
      const st: { drop: Promise<{ dropped: number }> | null; reconnectAt: string | null } = {
        drop: null,
        reconnectAt: null,
      };
      const watch = ses.watch();
      let seen: ViewUpdate[];
      try {
        await until(watch, (u) => u.kind === "synced");
        await client(ctx, ["sessions:send"]).session(own(ctx).sessionId).send({ text: "stream" });
        seen = await until(watch, (u) => {
          const it = item(u);
          if (st.drop === null && it?.message?.kind === "assistant.text" && it.state === "streaming")
            st.drop = host.drop();
          if (u.kind === "connection" && u.state === "reconnecting" && st.reconnectAt === null) {
            st.reconnectAt = watch.cursor;
          }
          return completeText(u) === "one two three four five six";
        });
        await until(watch, turnEnded);
      } finally {
        watch.close();
      }
      check(st.drop !== null, "the reply streamed");
      check((await st.drop).dropped > 0, "the proxy cut the watch's connection");
      check(st.reconnectAt !== null, "the watch reported reconnecting");
      check(!seen.some((u) => u.kind === "snapshot"), "the resumed watch has no snapshot");
      noDuplicateItems("the resumed watch", seen, { skipText: true });
      const watches = (await host.proxied()).filter((r) => /\/watch(\?|$)/.test(r.path));
      check(watches.length >= 2, `the watch reconnected: ${JSON.stringify(watches)}`);
      const since = (i: number) => new URL(watches[i]?.path ?? "", "http://proxy").searchParams.get("since");
      equal("the first connection's since", since(0), null);
      equal("the resumed connection's since", since(1), st.reconnectAt);
    },
  },
  {
    name: "reads a file whole and by byte ranges: a start and an end, an open end, and a suffix",
    async run(ctx) {
      const files = client(ctx, ["files:read"]).agent(ctx.plan.seeded.agentId).files;
      const whole = await files.read(seeded.big.path);
      sameBytes("files.read", whole.data, big);
      equal("files.read: size, range", [whole.size, whole.range], [big.length, null]);
      const text = await files.read(seeded.text.path);
      equal("files.read text", new TextDecoder().decode(text.data), seeded.text.content);
      const ranges = [
        { range: { start: 0, end: 0 }, from: 0, to: 0 },
        { range: { start: 65_530, end: 1_100_000 }, from: 65_530, to: 1_100_000 },
        { range: { start: big.length - 5000 }, from: big.length - 5000, to: big.length - 1 },
        { range: { suffix: 777 }, from: big.length - 777, to: big.length - 1 },
      ];
      for (const r of ranges) {
        const got = await files.read(seeded.big.path, { range: r.range });
        sameBytes(`files.read ${JSON.stringify(r.range)}`, got.data, big.subarray(r.from, r.to + 1));
        equal(
          `files.read ${JSON.stringify(r.range)}: size, range`,
          [got.size, got.range],
          [big.length, { start: r.from, end: r.to }],
        );
      }
    },
  },
  {
    name: "reads a file as a stream, whole and ranged",
    async run(ctx) {
      const files = client(ctx, ["files:read"]).agent(ctx.plan.seeded.agentId).files;
      sameBytes("files.readStream", await readAll(await files.readStream(seeded.big.path)), big);
      const ranged = await files.readStream(seeded.big.path, { range: { start: 4096, end: 1_000_000 } });
      sameBytes("files.readStream range", await readAll(ranged), big.subarray(4096, 1_000_001));
    },
  },
  {
    name: "reads an attachment whole and by a byte range",
    async run(ctx) {
      const { name, seed, size } = seeded.attachment;
      const want = pattern(seed, size);
      const ses = client(ctx, ["sessions:send"]).session(ctx.plan.seeded.sessionId);
      const whole = await ses.readAttachment(ctx.plan.seeded.messageId, name);
      sameBytes("readAttachment", whole.data, want);
      equal("readAttachment: size, range", [whole.size, whole.range], [size, null]);
      const ranged = await ses.readAttachment(ctx.plan.seeded.messageId, name, { range: { start: 1000, end: 70_999 } });
      sameBytes("readAttachment range", ranged.data, want.subarray(1000, 71_000));
      equal("readAttachment range: size, range", [ranged.size, ranged.range], [size, { start: 1000, end: 70_999 }]);
    },
  },
  {
    name: "sends an attachment given as bytes",
    async run(ctx) {
      const ses = client(ctx, ["sessions:send"]).session(own(ctx).sessionId);
      const data = pattern(11, 200_000);
      const id = await sendAndRead(ses, { name: "bytes.bin", mediaType: "application/octet-stream", data }, data);
      const files = client(ctx, ["files:read"]).agent(own(ctx).agentId).files;
      sameBytes("the attachment in the sandbox", (await files.read(`.paddock/attachments/${id}/bytes.bin`)).data, data);
    },
  },
  {
    name: "sends attachments given as Blobs from expo/fetch, also with a new session's first message",
    async run(ctx) {
      const c = client(ctx, ["sessions:manage"]);
      const photo = await fixture(ctx, 12, 150_000, "image/png");
      await sendAndRead(
        c.session(own(ctx).sessionId),
        { name: "photo.png", mediaType: "image/png", data: photo },
        pattern(12, 150_000),
      );
      const doc = await fixture(ctx, 13, 90_000, "application/pdf");
      const created = await c.agent(own(ctx).agentId).sessions.create({
        message: { text: "a new session", attachments: [{ name: "doc.pdf", mediaType: "application/pdf", data: doc }] },
      });
      check(created.messageId !== null, "the create sent its message");
      const read = await c.session(created.session.id).readAttachment(created.messageId, "doc.pdf");
      sameBytes("the first message's attachment", read.data, pattern(13, 90_000));
    },
  },
  {
    name: "writes a file as bytes, a string, a Blob and a stream",
    async run(ctx) {
      const files = client(ctx, ["files:read", "files:write"]).agent(own(ctx).agentId).files;
      const written = await files.write("rn/big.bin", big);
      equal("the written entry", [written.size, written.type], [big.length, "file"]);
      sameBytes("files.read rn/big.bin", (await files.read("rn/big.bin")).data, big);
      const text = `line one\n数据 ✓ ${Platform.OS}\n`;
      await files.write("rn/text.txt", text);
      equal("files.read rn/text.txt", new TextDecoder().decode((await files.read("rn/text.txt")).data), text);
      await files.write("rn/blob.bin", await fixture(ctx, 14, 300_000, "application/octet-stream"));
      sameBytes("files.read rn/blob.bin", (await files.read("rn/blob.bin")).data, pattern(14, 300_000));
      const parts = [pattern(15, 70_000), pattern(16, 1), pattern(17, 130_000)];
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          for (const p of parts) controller.enqueue(p);
          controller.close();
        },
      });
      await files.write("rn/stream.bin", stream);
      sameBytes("files.read rn/stream.bin", (await files.read("rn/stream.bin")).data, concat(parts));
    },
  },
  {
    name: "runs a command with exec.run: stdin in, stdout, stderr and the exit code out",
    async run(ctx) {
      const stdin = Array.from({ length: 2000 }, (_, i) => `${i} 数据 ✓ ${"x".repeat(i % 50)}`).join("\n");
      const out = await ctx.paddock.agent(ctx.plan.seeded.agentId).exec.run({
        command: ["sh", "-c", "cat; printf 'to stderr ✓' >&2; exit 3"],
        stdin,
      });
      equal("exec.run: exit code, signal, truncated", [out.exitCode, out.signal, out.truncated], [3, null, false]);
      equal("exec.run: stdout", out.stdout, stdin);
      equal("exec.run: stderr", out.stderr, "to stderr ✓");
    },
  },
  {
    name: "streams a command's output with exec.stream",
    async run(ctx) {
      const script =
        'i=0; while [ $i -lt 600 ]; do printf "line %03d 数据 ✓\\n" "$i"; i=$((i+1)); ' +
        'if [ $((i % 150)) -eq 0 ]; then sleep 0.3; fi; done; printf "warn ✓" >&2; exit 4';
      const want = Array.from({ length: 600 }, (_, i) => `line ${String(i).padStart(3, "0")} 数据 ✓\n`).join("");
      let stdout = "";
      let stderr = "";
      let chunks = 0;
      let exit: { exitCode: number | null; signal: string | null } | null = null;
      for await (const e of ctx.paddock.agent(ctx.plan.seeded.agentId).exec.stream({ command: ["sh", "-c", script] })) {
        if (e.kind === "stdout") {
          stdout += e.data;
          chunks++;
        } else if (e.kind === "stderr") stderr += e.data;
        else if (e.kind === "exit") exit = { exitCode: e.exitCode, signal: e.signal };
      }
      equal("exec.stream: exit", exit, { exitCode: 4, signal: null });
      equal("exec.stream: stdout", stdout, want);
      equal("exec.stream: stderr", stderr, "warn ✓");
      check(chunks > 1, `exec.stream: the output came in ${chunks} chunk`);
    },
  },
  {
    name: "refuses bad input locally as PaddockError, before any request",
    async run(ctx) {
      const c = client(ctx, ["sessions:send", "files:read"]);
      const local = { status: 400, code: "invalid_request", local: true };
      paddockError("files.read ../x", await rejection(c.agent(ctx.plan.seeded.agentId).files.read("a/../x")), local);
      paddockError(
        "readAttachment ..",
        await rejection(c.session(ctx.plan.seeded.sessionId).readAttachment("msg_x", "..")),
        local,
      );
      const many = Array.from({ length: 11 }, (_, i) => ({ name: `f${i}.txt`, data: pattern(i, 10) }));
      paddockError(
        "a send with 11 attachments",
        await rejection(c.session(ctx.plan.seeded.sessionId).send({ text: "x", attachments: many })),
        local,
      );
    },
  },
  {
    name: "reports a refused connection as PaddockConnectionError, in a call and in a watch",
    async run(ctx) {
      const c = client(ctx, ["sessions:send", "files:read"], { baseUrl: ctx.plan.closedUrl, maxRetries: 0 });
      const e = await rejection(c.agent(ctx.plan.seeded.agentId).files.read(seeded.big.path));
      check(PaddockConnectionError.is(e), `files.read: want PaddockConnectionError, got ${String(e)}`);
      check(!PaddockError.is(e), "a connection error is not a PaddockError");
      const watch = c.session(ctx.plan.seeded.sessionId).watch();
      try {
        const seen = await until(watch, (u) => u.kind === "connection" && u.state === "reconnecting", 30_000);
        check(!seen.some((u) => u.kind === "synced"), "the watch never synced");
      } finally {
        watch.close();
      }
    },
  },
  {
    name: "reports server errors as PaddockError with the response's request id",
    async run(ctx) {
      const files = client(ctx, ["files:read"]).agent(ctx.plan.seeded.agentId).files;
      const server = (status: number, code: string) => ({ status, code, local: false });
      paddockError("a missing file", await rejection(files.read("missing.bin")), server(404, "not_found"));
      const past = files.read(seeded.text.path, { range: { start: 1_000_000 } });
      paddockError("a range past the end", await rejection(past), server(416, "range_not_satisfiable"));
      const ungranted = client(ctx, ["sessions:send"]).agent(ctx.plan.seeded.agentId).files;
      paddockError(
        "a read without files:read",
        await rejection(ungranted.read(seeded.text.path)),
        server(403, "forbidden"),
      );
    },
  },
];
