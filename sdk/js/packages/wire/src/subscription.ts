// SPDX-License-Identifier: Apache-2.0

import { PaddockConnectionError, errorFromResponse } from "./errors";
import { Ended, Expired, Loop, type ConnectionState } from "./loop";
import { sseFrames, type SseFrame } from "./sse";
import { streamOf, type QueryValue, type Transport } from "./transport";

export interface ConnectionUpdate {
  kind: "connection";
  state: ConnectionState;
  retryInMs: number | null;
  /**
   * Why the last attempt to connect failed, the token callback's own error as it was thrown, until a connection opens
   * again; null when none has failed. A connection that ends after it brought something is not a failed attempt.
   */
  error: Error | null;
}

export interface EndUpdate {
  kind: "end";
  reason: "deleted" | "closed";
}

export interface StreamSpec<T> {
  path: string;
  query?: Record<string, QueryValue>;
  resumeParam?: string;
  cursor?: string | null;
  decode(frame: SseFrame): T | undefined;
  /** Whether the stream yields connection and end updates too. */
  lifecycle?: boolean;
  opened?(): void;
  signal?: AbortSignal;
}

/** The JSON object in a frame's data, or undefined when it holds none. */
export function parseObject(data: string): Record<string, unknown> | undefined {
  try {
    const value = JSON.parse(data) as unknown;
    return typeof value === "object" && value !== null ? (value as Record<string, unknown>) : undefined;
  } catch {
    return undefined;
  }
}

/** A stream of server-sent events, continued after a disconnect from its cursor. */
export class Subscription<T> extends Loop<T> {
  readonly #spec: StreamSpec<T>;
  #cursor: string | null;
  #cursorRefused = false;
  #unauthorized = false;

  constructor(transport: Transport, spec: StreamSpec<T>) {
    super(transport, spec.signal);
    this.#spec = spec;
    this.#cursor = spec.cursor ?? null;
  }

  get cursor(): string | null {
    return this.#cursor;
  }

  get cursorRefused(): boolean {
    return this.#cursorRefused;
  }

  protected report(state: ConnectionState | "deleted" | "closed", retryInMs: number | null): T[] {
    if (!this.#spec.lifecycle) return [];
    if (state === "deleted" || state === "closed") return [{ kind: "end", reason: state } as T];
    return [{ kind: "connection", state, retryInMs, error: this.error } as T];
  }

  protected async connect(credential: string, signal: AbortSignal): Promise<AsyncIterable<T>> {
    const { path, resumeParam } = this.#spec;
    const what = `GET ${path}`;
    const headers: Record<string, string> = { Accept: "text/event-stream", ...this.transport.headers(credential) };
    const query = { ...this.#spec.query };
    if (this.#cursor !== null) {
      if (resumeParam) query[resumeParam] = this.#cursor;
      else headers["Last-Event-ID"] = this.#cursor;
    }
    const url = this.transport.url(path, query);
    let res: Response;
    try {
      res = await this.transport.fetch(url, { headers, signal });
    } catch (e) {
      if (signal.aborted) throw signal.reason;
      throw new PaddockConnectionError(`${what}: ${e instanceof Error ? e.message : String(e)}`, { cause: e });
    }
    if (!res.ok) {
      const error = await errorFromResponse(res);
      this.#cursorRefused = res.status === 400 && resumeParam === "since" && this.#cursor !== null;
      if (res.status !== 401 || this.#unauthorized) throw error;
      this.#unauthorized = true;
      throw new Expired(error.message);
    }
    const frames = sseFrames(streamOf(res, what), signal, what);
    this.#unauthorized = false;
    this.#spec.opened?.();
    return this.#updates(frames);
  }

  async *#updates(frames: AsyncIterable<SseFrame>): AsyncGenerator<T> {
    for await (const frame of frames) {
      if (this.state === "ended") return;
      if (frame.event === "end") {
        const reason = parseObject(frame.data)?.reason;
        if (reason === "token_expired") throw new Expired(reason);
        if (reason === "deleted") throw new Ended();
        throw new PaddockConnectionError(`${this.#spec.path}: the stream ended with ${String(reason)}`);
      }
      this.served = true;
      const update = this.#spec.decode(frame);
      if (frame.id !== null) this.#cursor = frame.id;
      if (update !== undefined) yield update;
    }
  }
}
