// SPDX-License-Identifier: Apache-2.0

import { PaddockConnectionError, PaddockError, PaddockTimeoutError, errorFromResponse, inputError } from "./errors";
import { randomUuid } from "./ids";
import { Scope } from "./scope";
import type { AuthorOption, MessageOptions, WebSocketConstructor, WriteOptions } from "./options";
import type { Author } from "./types";

export const defaultTimeoutMs = 60_000;
export const defaultMaxRetries = 2;

export type Credential = () => string | Promise<string>;
export type Renew = (stale: string) => void | Promise<void>;
export type Method = "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
export type QueryValue = string | number | boolean | string[] | null | undefined;

export interface TransportConfig {
  baseUrl: string;
  client: string;
  credential: Credential;
  renew?: Renew | undefined;
  maxRetries?: number | undefined;
  timeoutMs?: number | undefined;
  fetch?: typeof fetch | undefined;
  WebSocket?: WebSocketConstructor | undefined;
  sleep?: ((ms: number, signal?: AbortSignal) => Promise<void>) | undefined;
  random?: (() => number) | undefined;
}

export type RetryMode = "replay" | "message" | "delete" | "never";
export type Read = "json" | "bytes" | "none" | "stream";

/** A "bytes" read: the fetch's response, its whole body, and the range a 206 served. */
export interface BodyBytes {
  status: number;
  headers: Headers;
  data: Uint8Array;
  range: { start: number; end: number; size: number } | null;
}

/** A "stream" read: the fetch's response and its own body stream, which the caller's signal still cancels. */
export interface BodyStream {
  status: number;
  headers: Headers;
  body: ReadableStream<Uint8Array>;
}

/** The time that retryForMs gives a call. */
interface Limit {
  /** What ended the last attempt: the call's error when the time is over. */
  failure: Error;
  /** Ends the call when the time is over by the wall clock, since the timers of a suspended app run late. */
  check(): void;
}

interface CallOptions extends WriteOptions, MessageOptions, AuthorOption {
  limit?: Limit;
}

export function checkRequest(options: CallOptions, signal = options.signal): void {
  options.limit?.check();
  signal?.throwIfAborted();
}

export interface Call {
  method: Method;
  path: string;
  query?: Record<string, QueryValue> | undefined;
  json?: unknown;
  body?: BodyInit | undefined;
  contentType?: string | undefined;
  headers?: Record<string, string> | undefined;
  read?: Read | undefined;
  retry?: RetryMode | undefined;
  timeoutMs?: number | undefined;
  options?: CallOptions | undefined;
}

export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason);
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal?.reason);
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

export const minBackoffMs = 500;
export const maxBackoffMs = 8_000;

export function backoff(attempt: number, random: () => number = Math.random): number {
  const ceiling = Math.min(maxBackoffMs, minBackoffMs * 2 ** (attempt + 1));
  return minBackoffMs + random() * (ceiling - minBackoffMs);
}

/** A text as a part of a URL. One with a lone surrogate has no UTF-8 and is refused here. */
export function encode(field: string, text: string): string {
  try {
    return encodeURIComponent(text);
  } catch {
    throw inputError(field, `${field} must be valid UTF-8`);
  }
}

/** One segment of a route's path. An empty one, "." and ".." would lead to another route, so they are refused here. */
export function segment(field: string, value: string): string {
  if (typeof value !== "string" || /^\.{0,2}$/.test(value)) {
    throw inputError(field, `${field} must be a non-empty string, not "." or ".."`);
  }
  return encode(field, value);
}

function authorHeader(author: Author): string {
  return JSON.stringify({ id: author.id, name: author.name ?? null }).replace(
    /[^\x20-\x7e]/g,
    (c) => `\\u${c.charCodeAt(0).toString(16).padStart(4, "0")}`,
  );
}

function isWrite(method: Method): boolean {
  return method !== "GET";
}

export function apiBase(baseUrl: string): string {
  if (!/^https?:\/\/[^/?#@\\\s]+(\/[^?#\\\s]*)?$/i.test(baseUrl)) {
    throw inputError(
      "baseUrl",
      `baseUrl ${baseUrl} is not an absolute http or https URL of a host and an optional path, such as https://api.paddockai.dev`,
    );
  }
  const origin = baseUrl.replace(/\/+$/, "");
  if (origin.endsWith("/v1")) {
    throw inputError(
      "baseUrl",
      `baseUrl ${baseUrl} ends in /v1; pass the API's origin, such as https://api.paddockai.dev`,
    );
  }
  return `${origin}/v1`;
}

export class Transport {
  readonly baseUrl: string;
  readonly maxRetries: number;
  readonly timeoutMs: number;
  readonly fetch: typeof fetch;
  readonly WebSocket: WebSocketConstructor | undefined;
  readonly #client: string;
  readonly #credential: Credential;
  readonly #renew: Renew | undefined;
  readonly sleep: (ms: number, signal?: AbortSignal) => Promise<void>;
  readonly random: () => number;

  constructor(config: TransportConfig) {
    this.baseUrl = apiBase(config.baseUrl);
    this.maxRetries = Math.max(0, config.maxRetries ?? defaultMaxRetries);
    this.timeoutMs = config.timeoutMs ?? defaultTimeoutMs;
    this.fetch = config.fetch ?? ((input, init) => globalThis.fetch(input, init));
    this.WebSocket = config.WebSocket;
    this.#client = config.client;
    this.#credential = config.credential;
    this.#renew = config.renew;
    this.sleep = config.sleep ?? sleep;
    this.random = config.random ?? Math.random;
  }

  async renew(stale: string): Promise<void> {
    await this.#renew?.(stale);
  }

  url(path: string, query?: Record<string, QueryValue>): string {
    const pairs: string[] = [];
    for (const [name, value] of Object.entries(query ?? {})) {
      if (value === undefined || value === null) continue;
      for (const item of Array.isArray(value) ? value : [String(value)]) {
        pairs.push(`${name}=${encode(name, item)}`);
      }
    }
    return this.baseUrl + path + (pairs.length > 0 ? `?${pairs.join("&")}` : "");
  }

  async credential(): Promise<string> {
    return await this.#credential();
  }

  headers(credential: string): Record<string, string> {
    return { "Paddock-Client": this.#client, ...bearer(credential) };
  }

  async request<T>(call: Call): Promise<T> {
    const { options = {} } = call;
    if (options.retryForMs === undefined) return await this.#request(call, options);
    return await this.together(`${call.method} ${call.path}`, options, (o) => this.#request<T>(call, o));
  }

  /** Runs the requests of one call: its retryForMs is the time of all of them, and none goes on once the call has ended. */
  async together<T>(
    what: string,
    { retryForMs, ...options }: CallOptions,
    run: (options: CallOptions) => Promise<T>,
  ): Promise<T> {
    const scope = new Scope(options.signal);
    const within: CallOptions = { ...options, signal: scope.signal };
    let timer: ReturnType<typeof setTimeout> | undefined;
    if (retryForMs !== undefined) {
      const until = Date.now() + retryForMs;
      const expire = () => scope.abort(limit.failure);
      const limit: Limit = {
        failure: new PaddockTimeoutError(`${what} timed out after ${retryForMs} ms`),
        check: () => {
          if (Date.now() >= until) expire();
        },
      };
      within.limit = limit;
      timer = setTimeout(expire, retryForMs);
    }
    try {
      return await untilAborted(run(within), scope.signal);
    } finally {
      clearTimeout(timer);
      scope.abort();
    }
  }

  async #request<T>(call: Call, options: CallOptions): Promise<T> {
    const { signal, limit } = options;
    const mode = call.retry ?? "replay";
    const timeoutMs = options.timeoutMs ?? call.timeoutMs ?? this.timeoutMs;
    const fixed: Record<string, string> = { ...call.headers };
    if (isWrite(call.method) && mode !== "never" && mode !== "message") {
      fixed["Idempotency-Key"] = options.idempotencyKey ?? randomUuid();
    }
    if (isWrite(call.method) && options.author !== undefined) fixed["Paddock-Author"] = authorHeader(options.author);
    let body = call.body;
    if (call.json !== undefined) {
      body = JSON.stringify(call.json);
      fixed["Content-Type"] = "application/json";
    } else if (call.contentType) {
      fixed["Content-Type"] = call.contentType;
    }
    const url = this.url(call.path, call.query);
    const what = `${call.method} ${call.path}`;
    const stream = isStream(body);
    const retries = mode === "never" || stream ? 0 : limit ? Infinity : this.maxRetries;
    const init: RequestInit & { duplex?: "half" } = {
      method: call.method,
      body,
      ...(stream ? { duplex: "half" } : {}),
    };
    let unanswered = false;
    let renewed = false;
    for (let attempt = 0; ; attempt++) {
      checkRequest(options);
      const result = await this.#attempt(url, init, fixed, call.read ?? "json", timeoutMs, options, what);
      checkRequest(options);
      if ("value" in result) return result.value as T;
      const failure = result.failure;
      const answer = PaddockError.is(failure) ? failure : null;
      if (answer?.status === 401 && this.#renew && !renewed && result.credential) {
        renewed = true;
        await untilAborted(Promise.resolve(this.#renew(result.credential)), signal);
        if (stream) throw failure;
        attempt--;
        continue;
      }
      if (mode === "delete" && unanswered && answer?.status === 404) return undefined as T;
      if (answer?.retryable === false || attempt >= retries) throw failure;
      unanswered ||= answer ? answer.status >= 500 : result.sent;
      if (limit) limit.failure = failure;
      await this.sleep(answer?.retryAfterMs ?? backoff(attempt, this.random), signal);
    }
  }

  async #attempt(
    url: string,
    init: RequestInit,
    fixed: Record<string, string>,
    how: Read,
    timeoutMs: number,
    options: CallOptions,
    what: string,
  ): Promise<
    { value: unknown } | { failure: PaddockError | PaddockConnectionError; sent: boolean; credential?: string }
  > {
    const signal = options.signal;
    const scope = new Scope(signal);
    let timedOut = false;
    let sent = false;
    let streaming = false;
    const timer = setTimeout(() => {
      timedOut = true;
      scope.abort();
    }, timeoutMs);
    try {
      const credential = await untilAborted(Promise.resolve(this.#credential()), scope.signal);
      const headers = { ...this.headers(credential), ...fixed };
      checkRequest(options, scope.signal);
      let res: Response;
      try {
        sent = true;
        res = await this.fetch(url, { ...init, headers, signal: scope.signal });
      } catch (e) {
        if (signal?.aborted) throw signal.reason;
        return {
          sent,
          failure: timedOut
            ? new PaddockTimeoutError(`${what} timed out after ${timeoutMs} ms`, { cause: e })
            : new PaddockConnectionError(`${what}: ${e instanceof Error ? e.message : String(e)}`, { cause: e }),
        };
      }
      if (!res.ok) return { failure: await errorFromResponse(res), sent, credential };
      if (how === "stream") {
        const body = streamOf(res, what);
        streaming = true;
        return { value: { status: res.status, headers: res.headers, body } satisfies BodyStream };
      }
      if (how === "bytes") {
        clearTimeout(timer);
        return { value: await readBytes(res, what) };
      }
      return { value: await read(res, how, what) };
    } catch (e) {
      if (signal?.aborted) throw signal.reason;
      if (timedOut)
        return { sent, failure: new PaddockTimeoutError(`${what} timed out after ${timeoutMs} ms`, { cause: e }) };
      if (PaddockError.is(e) || !sent) throw e;
      if (PaddockConnectionError.is(e)) return { sent, failure: e };
      return {
        sent,
        failure: new PaddockConnectionError(`${what}: ${e instanceof Error ? e.message : String(e)}`, { cause: e }),
      };
    } finally {
      clearTimeout(timer);
      if (!streaming) scope.end();
    }
  }
}

export function bearer(credential: string): Record<string, string> {
  return credential ? { Authorization: `Bearer ${credential}` } : {};
}

export function untilAborted<T>(promise: Promise<T>, signal: AbortSignal | undefined): Promise<T> {
  if (!signal) return promise;
  return new Promise((resolve, reject) => {
    const onAbort = () => reject(signal.reason);
    if (signal.aborted) onAbort();
    else signal.addEventListener("abort", onAbort, { once: true });
    promise.then(resolve, reject).finally(() => signal.removeEventListener("abort", onAbort));
  });
}

function isStream(body: unknown): body is ReadableStream<Uint8Array> {
  return typeof body === "object" && body !== null && typeof (body as ReadableStream).getReader === "function";
}

/**
 * The fetch's own body stream. A response without one comes from a fetch that cannot stream, such as React Native's
 * own fetch: 400 invalid_request with details.field fetch.
 */
export function streamOf(res: Response, what: string): ReadableStream<Uint8Array> {
  const body = (res as { body?: ReadableStream<Uint8Array> | null }).body;
  if (isStream(body)) return body;
  throw inputError(
    "fetch",
    `${what}: the response has no body stream; pass a fetch whose response streams its body, such as expo/fetch on React Native`,
  );
}

function malformed(res: Response, what: string, why: string): PaddockError {
  return new PaddockError({
    status: res.status,
    code: "internal",
    message: `${what}: the ${res.status} response ${why}`,
    requestId: res.headers.get("Request-Id"),
  });
}

async function readBytes(res: Response, what: string): Promise<BodyBytes> {
  const data = new Uint8Array(await res.arrayBuffer());
  let range: BodyBytes["range"] = null;
  let declared: number | null = null;
  if (res.status === 206) {
    const m = /^bytes (\d+)-(\d+)\/(\d+)$/.exec(res.headers.get("Content-Range") ?? "");
    range = m ? { start: Number(m[1]), end: Number(m[2]), size: Number(m[3]) } : null;
    if (!range || range.start > range.end || range.end >= range.size) {
      throw malformed(res, what, "has no valid Content-Range");
    }
    declared = range.end - range.start + 1;
  } else {
    const length = res.headers.get("Content-Length");
    const encoding = res.headers.get("Content-Encoding");
    if (length !== null && /^\d+$/.test(length) && (encoding === null || encoding === "identity")) {
      declared = Number(length);
    }
  }
  if (declared !== null && data.byteLength !== declared) {
    throw new PaddockConnectionError(
      `${what}: ${data.byteLength} bytes arrived of the ${declared} the response declared`,
    );
  }
  return { status: res.status, headers: res.headers, data, range };
}

async function read(res: Response, how: "json" | "none", what: string): Promise<unknown> {
  switch (how) {
    case "none":
      await (res as { body?: ReadableStream | null }).body?.cancel();
      return undefined;
    case "json": {
      const text = await res.text();
      if (!text) return undefined;
      try {
        return JSON.parse(text);
      } catch (e) {
        const err = malformed(res, what, "is not valid JSON");
        err.cause = e;
        throw err;
      }
    }
  }
}
