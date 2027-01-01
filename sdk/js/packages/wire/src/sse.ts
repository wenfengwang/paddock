// SPDX-License-Identifier: Apache-2.0

import { PaddockConnectionError, PaddockTimeoutError } from "./errors";
import { idleTimeoutMs } from "./loop";
import { Scope } from "./scope";

export interface SseFrame {
  event: string;
  data: string;
  id: string | null;
}

export class SseParser {
  #pieces: string[] = [];
  #afterCr = false;
  #event = "";
  #data: string[] = [];
  #id: string | null = null;

  push(chunk: string): SseFrame[] {
    if (chunk === "") return [];
    const lines = chunk.slice(this.#afterCr && chunk.startsWith("\n") ? 1 : 0).split(/\r\n|\r|\n/);
    const rest = lines.pop() ?? "";
    this.#afterCr = chunk.endsWith("\r");
    const frames: SseFrame[] = [];
    for (const line of lines) {
      const frame = this.#line(this.#pieces.join("") + line);
      this.#pieces = [];
      if (frame) frames.push(frame);
    }
    this.#pieces.push(rest);
    return frames;
  }

  #line(line: string): SseFrame | null {
    if (line === "") {
      const frame =
        this.#data.length > 0 ? { event: this.#event || "message", data: this.#data.join("\n"), id: this.#id } : null;
      this.#event = "";
      this.#data = [];
      this.#id = null;
      return frame;
    }
    if (line.startsWith(":")) return null;
    const colon = line.indexOf(":");
    const field = colon < 0 ? line : line.slice(0, colon);
    let value = colon < 0 ? "" : line.slice(colon + 1);
    if (value.startsWith(" ")) value = value.slice(1);
    switch (field) {
      case "event":
        this.#event = value;
        break;
      case "data":
        this.#data.push(value);
        break;
      case "id":
        if (!value.includes("\0")) this.#id = value === "" ? null : value;
        break;
    }
    return null;
  }
}

/** Reads an event stream. The server sends a comment every 15 seconds, so one that stays silent has lost its connection. */
export async function* sseFrames(
  body: ReadableStream<Uint8Array>,
  parent: AbortSignal,
  what: string,
): AsyncGenerator<SseFrame> {
  const reader = body.getReader();
  const scope = new Scope(parent);
  const { signal } = scope;
  const cancel = () => reader.cancel(signal.reason).catch(() => undefined);
  if (signal.aborted) cancel();
  else signal.addEventListener("abort", cancel, { once: true });
  const silence = () => scope.abort(new PaddockTimeoutError(`${what}: no data for ${idleTimeoutMs / 1000} seconds`));
  try {
    const decoder = new TextDecoder();
    const parser = new SseParser();
    for (;;) {
      const timer = setTimeout(silence, idleTimeoutMs);
      let chunk: ReadableStreamReadResult<Uint8Array>;
      try {
        chunk = await reader.read();
      } catch (e) {
        if (signal.aborted) throw signal.reason;
        throw new PaddockConnectionError(`${what}: ${e instanceof Error ? e.message : String(e)}`, { cause: e });
      } finally {
        clearTimeout(timer);
      }
      signal.throwIfAborted();
      if (chunk.done) throw new PaddockConnectionError(`${what}: the stream ended`);
      yield* parser.push(decoder.decode(chunk.value, { stream: true }));
    }
  } finally {
    scope.end();
  }
}
