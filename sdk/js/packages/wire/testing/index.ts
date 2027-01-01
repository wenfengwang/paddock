// SPDX-License-Identifier: Apache-2.0

import projects from "./fixtures/projects.json";

export * from "./resources";

export const fixtures = { projects };

export const FAKE_BASE_URL = "http://paddock.test";

export interface Recorded {
  method: string;
  path: string;
  query: Record<string, string>;
  search: string;
  headers: Record<string, string>;
  body: unknown;
}

export type Reply =
  Response | { status?: number; body?: unknown; headers?: Record<string, string> } | { network: true } | { hang: true };

export type Handler = (req: Recorded, params: Record<string, string>, signal: AbortSignal) => Reply | Promise<Reply>;

interface Route {
  method: string;
  template: string;
  pattern: RegExp;
  names: string[];
  handler: Handler;
  queue: Reply[];
}

const retryableErrors = new Set([
  "conflict(request_in_progress)",
  "rate_limited",
  "internal",
  "unavailable(disconnected)",
  "unavailable(authorization)",
  "unavailable(provider_unreachable)",
]);

export function errorReply(
  status: number,
  code: string,
  fields: {
    reason?: string | null;
    retryable?: boolean;
    details?: Record<string, unknown>;
    retryAfter?: string;
    message?: string;
  } = {},
): Reply {
  return {
    status,
    headers: fields.retryAfter === undefined ? {} : { "Retry-After": fields.retryAfter },
    body: {
      error: {
        code,
        reason: fields.reason ?? null,
        message: fields.message ?? code,
        retryable: fields.retryable ?? retryableErrors.has(fields.reason ? `${code}(${fields.reason})` : code),
        details: fields.details ?? {},
      },
    },
  };
}

function compile(template: string): { pattern: RegExp; names: string[] } {
  const names: string[] = [];
  const source = template.replace(/\{(\w+)\}/g, (_, name: string) => {
    names.push(name);
    return "([^/]+)";
  });
  return { pattern: new RegExp(`^${source}$`), names };
}

function encodeCursor(list: string, offset: number): string {
  return btoa(JSON.stringify({ list, offset }));
}

function decodeCursor(cursor: string): { list: string; offset: number } | null {
  try {
    const v = JSON.parse(atob(cursor)) as { list?: unknown; offset?: unknown };
    return typeof v.list === "string" && typeof v.offset === "number" ? { list: v.list, offset: v.offset } : null;
  } catch {
    return null;
  }
}

export class SseConnection {
  readonly request: Recorded;
  readonly params: Record<string, string>;
  readonly response: Response;
  #controller!: ReadableStreamDefaultController<Uint8Array>;
  #closed = false;
  readonly #encoder = new TextEncoder();

  constructor(request: Recorded, params: Record<string, string>, signal: AbortSignal) {
    this.request = request;
    this.params = params;
    const stream = new ReadableStream<Uint8Array>({
      start: (controller) => {
        this.#controller = controller;
      },
      cancel: () => {
        this.#closed = true;
      },
    });
    signal.addEventListener("abort", () => this.#fail(signal.reason), { once: true });
    this.response = new Response(stream, {
      status: 200,
      headers: { "Content-Type": "text/event-stream", "Request-Id": `req_${crypto.randomUUID()}` },
    });
  }

  get closed(): boolean {
    return this.#closed;
  }

  write(text: string): void {
    if (!this.#closed) this.#controller.enqueue(this.#encoder.encode(text));
  }

  send(event: string, data: unknown, id?: string): void {
    this.write(`event: ${event}\n${id === undefined ? "" : `id: ${id}\n`}data: ${JSON.stringify(data)}\n\n`);
  }

  frame(frame: { kind: string; cursor?: string | null }): void {
    const { kind, ...data } = frame;
    this.send(kind, data, typeof frame.cursor === "string" ? frame.cursor : undefined);
  }

  comment(): void {
    this.write(": keep-alive\n\n");
  }

  end(): void {
    if (this.#closed) return;
    this.#closed = true;
    this.#controller.close();
  }

  drop(): void {
    this.#fail(new TypeError("terminated"));
  }

  #fail(reason: unknown): void {
    if (this.#closed) return;
    this.#closed = true;
    this.#controller.error(reason);
  }
}

export class FakeServer {
  readonly requests: Recorded[] = [];
  readonly connections: SseConnection[] = [];
  readonly baseUrl: string;
  readonly #routes: Route[] = [];
  #waiters: Array<{ index: number; resolve: (conn: SseConnection) => void }> = [];

  constructor(baseUrl: string = FAKE_BASE_URL) {
    this.baseUrl = baseUrl;
    this.collection("/projects", () => fixtures.projects);
    this.on("GET", "/projects/{projectId}", (_req, p) => {
      const project = fixtures.projects.find((x) => x.id === p.projectId);
      return project ? { body: project } : errorReply(404, "not_found");
    });
  }

  on(method: string, template: string, handler: Handler): this {
    const { pattern, names } = compile(template);
    this.#routes.unshift({ method, template, pattern, names, handler, queue: [] });
    return this;
  }

  collection(template: string, items: (params: Record<string, string>, req: Recorded) => unknown[]): this {
    return this.on("GET", template, (req, params) => {
      const limit = req.query.limit === undefined ? 50 : Number(req.query.limit);
      if (!Number.isInteger(limit) || limit < 1 || limit > 200) {
        return errorReply(400, "invalid_request", { details: { field: "limit" } });
      }
      let offset = 0;
      if (req.query.cursor !== undefined) {
        const cursor = decodeCursor(req.query.cursor);
        if (cursor === null || cursor.list !== req.path) {
          return errorReply(400, "invalid_request", { details: { field: "cursor" } });
        }
        offset = cursor.offset;
      }
      const all = items(params, req);
      const data = all.slice(offset, offset + limit);
      const next = offset + limit < all.length ? encodeCursor(req.path, offset + limit) : null;
      return { body: { data, nextCursor: next } };
    });
  }

  sse(template: string, open?: (conn: SseConnection) => Reply | undefined): this {
    return this.on("GET", template, (req, params, signal) => {
      const conn = new SseConnection(req, params, signal);
      const reply = open?.(conn);
      if (reply !== undefined) return reply;
      const index = this.connections.push(conn) - 1;
      for (const waiter of this.#waiters.filter((w) => w.index === index)) waiter.resolve(conn);
      this.#waiters = this.#waiters.filter((w) => w.index !== index);
      return conn.response;
    });
  }

  connection(index: number): Promise<SseConnection> {
    const conn = this.connections[index];
    if (conn) return Promise.resolve(conn);
    return new Promise((resolve) => this.#waiters.push({ index, resolve }));
  }

  script(method: string, template: string, ...replies: Reply[]): this {
    const route = this.#routes.find((r) => r.method === method && r.template === template);
    if (!route) throw new Error(`no route ${method} ${template}`);
    route.queue.push(...replies);
    return this;
  }

  readonly fetch: typeof fetch = async (input, init) => {
    const request = new Request(input, init);
    const signal = init?.signal ?? request.signal;
    const url = new URL(request.url);
    const base = new URL(this.baseUrl);
    const path = decodeURIComponent(url.pathname.slice(`${base.pathname.replace(/\/+$/, "")}/v1`.length));
    const body = await recordBody(request);
    const recorded: Recorded = {
      method: request.method,
      path,
      query: Object.fromEntries(url.searchParams),
      search: url.search,
      headers: Object.fromEntries(request.headers),
      body,
    };
    this.requests.push(recorded);
    for (const route of this.#routes) {
      const match = route.method === request.method ? route.pattern.exec(path) : null;
      if (!match) continue;
      const scripted = route.queue.shift();
      if (scripted) return respond(scripted, signal);
      const params = Object.fromEntries(route.names.map((name, i) => [name, match[i + 1] ?? ""]));
      return respond(await route.handler(recorded, params, signal), signal);
    }
    return respond(errorReply(404, "not_found"), signal);
  };
}

export interface SentAttachment {
  name: string;
  mediaType: string;
  data: Uint8Array;
}

/** The routes that write a message's files, and what gives the bytes of those that a sent message names. */
export function takeAttachments(server: FakeServer): (message: unknown) => SentAttachment[] {
  const written = new Map<string, SentAttachment>();
  for (const owner of ["/sessions/{ownerId}", "/agents/{ownerId}"]) {
    server.on("PUT", `${owner}/messages/{messageId}/attachments/{name}`, (req, p) => {
      const file = { name: p.name ?? "", mediaType: req.headers["content-type"] ?? "" };
      const data = req.body as Uint8Array;
      written.set(`${p.messageId}/${file.name}`, { ...file, data });
      return { body: { ...file, size: data.byteLength, sha256: `sha256 of ${file.name}` } };
    });
  }
  return (message) => {
    const { messageId, attachments = [] } = message as { messageId: string; attachments?: Array<{ name: string }> };
    return attachments.flatMap((a) => written.get(`${messageId}/${a.name}`) ?? []);
  };
}

export interface RecordedPart {
  name: string;
  filename: string | null;
  mediaType: string;
  data: Uint8Array;
}

export function partText(parts: RecordedPart[], name: string): string | undefined {
  const part = parts.find((p) => p.name === name);
  return part && new TextDecoder().decode(part.data);
}

async function recordBody(request: Request): Promise<unknown> {
  if ((request.headers.get("Content-Type") ?? "").startsWith("multipart/form-data")) {
    const parts: RecordedPart[] = [];
    for (const [name, value] of await request.formData()) {
      if (typeof value === "string") {
        parts.push({ name, filename: null, mediaType: "", data: new TextEncoder().encode(value) });
      } else {
        const file = value as File;
        parts.push({ name, filename: file.name, mediaType: file.type, data: new Uint8Array(await file.arrayBuffer()) });
      }
    }
    return parts;
  }
  if (request.method === "PUT" && request.url.includes("/attachments/")) {
    return new Uint8Array(await request.arrayBuffer());
  }
  const text = await request.text();
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

function respond(reply: Reply, signal: AbortSignal): Promise<Response> {
  if (reply instanceof Response) return Promise.resolve(reply);
  if ("network" in reply) return Promise.reject(new TypeError("fetch failed"));
  if ("hang" in reply) {
    return new Promise((_, reject) => {
      if (signal.aborted) return reject(signal.reason);
      signal.addEventListener("abort", () => reject(signal.reason), { once: true });
    });
  }
  const status = reply.status ?? 200;
  const headers = { "Request-Id": `req_${crypto.randomUUID()}`, ...reply.headers };
  if (reply.body === undefined || status === 204) return Promise.resolve(new Response(null, { status, headers }));
  return Promise.resolve(
    new Response(JSON.stringify(reply.body), { status, headers: { "Content-Type": "application/json", ...headers } }),
  );
}

type Listener = (ev: never) => void;

/** A WebSocket the tests drive: each one made is in FakeWebSocket.made, in order. */
export class FakeWebSocket {
  static made: FakeWebSocket[] = [];
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  readonly OPEN = 1;
  readonly url: string;
  readonly protocols: string[];
  readonly sent: Array<string | Uint8Array> = [];
  readyState = 0;
  binaryType = "blob";
  readonly #listeners = new Map<string, Listener[]>();

  constructor(url: string | URL, protocols?: string | string[]) {
    this.url = String(url);
    this.protocols = protocols === undefined ? [] : Array.isArray(protocols) ? protocols : [protocols];
    FakeWebSocket.made.push(this);
  }

  static reset(): void {
    FakeWebSocket.made = [];
  }

  addEventListener(type: string, listener: Listener): void {
    this.#listeners.set(type, [...(this.#listeners.get(type) ?? []), listener]);
  }

  #emit(type: string, ev: unknown): void {
    for (const listener of this.#listeners.get(type) ?? []) (listener as (ev: unknown) => void)(ev);
  }

  send(data: string | Uint8Array): void {
    this.sent.push(data);
  }

  close(code = 1000, reason = ""): void {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.#emit("close", { code, reason });
  }

  open(): void {
    this.readyState = 1;
    this.#emit("open", {});
  }

  output(data: string | Uint8Array): void {
    const bytes = typeof data === "string" ? new TextEncoder().encode(data) : data;
    this.#emit("message", { data: bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) });
  }

  text(value: unknown): void {
    this.#emit("message", { data: JSON.stringify(value) });
  }

  drop(code = 1006): void {
    this.close(code, "");
  }

  /** What Node.js reports of a refused upgrade: an error, and no close. */
  fail(): void {
    this.#emit("error", {});
  }
}

/** Waits until FakeWebSocket.made has more than n sockets. */
export async function nthSocket(n: number): Promise<FakeWebSocket> {
  for (let i = 0; i < 1000; i++) {
    const ws = FakeWebSocket.made[n];
    if (ws) return ws;
    await new Promise((resolve) => setTimeout(resolve, 1));
  }
  throw new Error(`no WebSocket ${n}`);
}
