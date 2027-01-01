// SPDX-License-Identifier: Apache-2.0

import { gzipSync } from "node:zlib";
import { inject } from "vitest";
import { PaddockClient, type ClientToken, type PaddockClientOptions } from "@paddockai/client";
import { Paddock, PaddockError, type ClientTokenRequest, type PaddockOptions } from "@paddockai/server";
import type { ServerInfo } from "./setup";

export function server(): ServerInfo {
  return inject("server");
}

export function paddock(options: PaddockOptions = {}): Paddock {
  const { baseUrl, credential } = server();
  return new Paddock({ baseUrl, credential, ...options });
}

export function unique(prefix: string): string {
  return `${prefix}-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
}

function tar(files: Record<string, string>): Uint8Array {
  const blocks: Uint8Array[] = [];
  const enc = new TextEncoder();
  const field = (h: Uint8Array, off: number, len: number, value: string) => h.set(enc.encode(value).slice(0, len), off);
  const octal = (n: number, len: number) => n.toString(8).padStart(len - 1, "0") + "\0";
  for (const [name, body] of Object.entries(files)) {
    const data = enc.encode(body);
    const h = new Uint8Array(512);
    field(h, 0, 100, name);
    field(h, 100, 8, octal(0o644, 8));
    field(h, 108, 8, octal(0, 8));
    field(h, 116, 8, octal(0, 8));
    field(h, 124, 12, octal(data.length, 12));
    field(h, 136, 12, octal(Math.floor(Date.now() / 1000), 12));
    field(h, 148, 8, "        ");
    field(h, 156, 1, "0");
    field(h, 257, 6, "ustar\0");
    field(h, 263, 2, "00");
    field(
      h,
      148,
      8,
      octal(
        h.reduce((a, b) => a + b, 0),
        7,
      ) + " ",
    );
    blocks.push(h, data, new Uint8Array((512 - (data.length % 512)) % 512));
  }
  blocks.push(new Uint8Array(1024));
  const out = new Uint8Array(blocks.reduce((n, b) => n + b.length, 0));
  let off = 0;
  for (const b of blocks) {
    out.set(b, off);
    off += b.length;
  }
  return out;
}

export function bundle(name: string, o: { model?: string; extra?: string } = {}): Uint8Array<ArrayBuffer> {
  const yaml = `name: ${name}\nharness: claude-code\ninstructions: AGENTS.md\nconfig:\n  model: ${o.model ?? "claude-sonnet-5-5"}\n${o.extra ?? ""}`;
  return new Uint8Array(
    gzipSync(
      tar({
        "AGENTS.md": `Answer briefly.\n<!-- ${unique("v")} -->\n`,
        "paddock.yaml": yaml,
      }),
    ),
  );
}

export async function template(
  p: Paddock,
  projectId: string,
  name: string,
  o: { model?: string; extra?: string } = {},
): Promise<string> {
  const res = await p.project(projectId).templates.createVersion(name, { bundle: bundle(name, o) });
  return `${name}@${res.version.version}`;
}

export async function agent(p: Paddock, o: { idleSleepSeconds?: number | null } = {}): Promise<string> {
  const { project } = server();
  const ref = await template(p, project, unique("tpl"));
  return (await p.project(project).agents.create({ template: ref, ...o })).id;
}

export type Grant = ClientToken["grants"][number];

export function mint(
  p: Paddock,
  agentId: string,
  req: Omit<ClientTokenRequest, "agents" | "session"> & { session?: string | null },
): Promise<ClientToken> {
  const { session, ...rest } = req;
  return p.project(server().project).tokens.create(session ? { ...rest, session } : { ...rest, agents: [agentId] });
}

export function client(
  p: Paddock,
  agentId: string,
  grants: Grant[],
  o: Partial<PaddockClientOptions> & { minted?: ClientToken[]; ttlSeconds?: number } = {},
): PaddockClient {
  const { minted, ttlSeconds, ...options } = o;
  return new PaddockClient({
    baseUrl: server().baseUrl,
    token: async (scope) => {
      const sessionId = "sessionId" in scope ? scope.sessionId : null;
      const narrowed = sessionId ? grants.filter((g) => g !== "terminal" && !g.startsWith("files:")) : grants;
      const token = await mint(p, agentId, {
        author: { id: "usr_integration" },
        grants: narrowed,
        session: sessionId,
        ttlSeconds,
      });
      minted?.push(token);
      return token;
    },
    ...options,
  });
}

export async function caught(p: PromiseLike<unknown>): Promise<PaddockError> {
  try {
    await p;
  } catch (e) {
    if (PaddockError.is(e)) return e;
    throw e;
  }
  throw new Error("expected a PaddockError");
}

export async function until<T>(
  it: AsyncIterable<T>,
  done: (value: T, seen: T[]) => boolean,
  timeoutMs = 60_000,
): Promise<T[]> {
  const seen: T[] = [];
  const iter = it[Symbol.asyncIterator]();
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    let timer: ReturnType<typeof setTimeout> | undefined;
    const timeout = new Promise<never>((_, reject) => {
      timer = setTimeout(
        () => reject(new Error(`not seen in ${timeoutMs} ms; seen:\n${seen.map((s) => JSON.stringify(s)).join("\n")}`)),
        Math.max(0, deadline - Date.now()),
      );
    });
    const next = await Promise.race([iter.next(), timeout]).finally(() => clearTimeout(timer));
    if (next.done) throw new Error(`the stream ended; seen:\n${seen.map((s) => JSON.stringify(s)).join("\n")}`);
    seen.push(next.value);
    if (done(next.value, seen)) return seen;
  }
}

export async function eventually<T>(read: () => PromiseLike<T>, ok: (v: T) => boolean, timeoutMs = 60_000): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const v = await read();
    if (ok(v)) return v;
    if (Date.now() > deadline) throw new Error(`not reached in ${timeoutMs} ms: ${JSON.stringify(v)}`);
    await new Promise((r) => setTimeout(r, 200));
  }
}

export interface StreamRequest {
  url: string;
  authorization: string | null;
  lastEventId: string | null;
}

export interface Dropper {
  fetch: typeof fetch;
  dropped(): boolean;
  requests: StreamRequest[];
}

export function droppingOnce(path: RegExp, after: RegExp): Dropper {
  let dropped = false;
  const requests: StreamRequest[] = [];
  const wrapped: typeof fetch = async (input, init) => {
    const url = String(input instanceof Request ? input.url : input);
    const watched = path.test(new URL(url).pathname);
    if (watched) {
      const headers = new Headers(init?.headers);
      requests.push({ url, authorization: headers.get("Authorization"), lastEventId: headers.get("Last-Event-ID") });
    }
    const res = await fetch(input, init);
    if (dropped || !watched || !res.body) return res;
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let seen = "";
    let cut = false;
    const body = new ReadableStream<Uint8Array>({
      async pull(controller) {
        if (cut) {
          dropped = true;
          await reader.cancel();
          controller.error(new TypeError("terminated"));
          return;
        }
        const { done, value } = await reader.read();
        if (done) return controller.close();
        controller.enqueue(value);
        seen += decoder.decode(value, { stream: true });
        const at = seen.indexOf("event: synced\n");
        if (at >= 0 && after.test(seen.slice(at + 1))) cut = true;
      },
      cancel: () => reader.cancel(),
    });
    return new Response(body, { status: res.status, headers: res.headers });
  };
  return { fetch: wrapped, dropped: () => dropped, requests };
}
