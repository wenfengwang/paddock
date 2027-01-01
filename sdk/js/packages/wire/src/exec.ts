// SPDX-License-Identifier: Apache-2.0

import { errorFromBody } from "./errors";
import type { RequestOptions } from "./options";
import { Routes } from "./routes";
import { Scope } from "./scope";
import { sseFrames } from "./sse";
import type { BodyStream, Transport } from "./transport";
import type { ExecExit, ExecRequest } from "./types";

/** One frame of a streamed exec: output as it arrives, and last the exit. */
export type ExecEvent =
  { kind: "stdout"; data: string } | { kind: "stderr"; data: string } | ({ kind: "exit" } & ExecExit);

/** What a command gave and how it ended. Each output is cut at 1 MiB; truncated says that one of them was. */
export interface ExecResult extends ExecExit {
  stdout: string;
  stderr: string;
  truncated: boolean;
}

/** A streamed exec; close() ends the stream and kills the command. */
export interface ExecStream extends AsyncIterable<ExecEvent> {
  close(): void;
}

const graceMs = 30_000;
const maxCollected = 1 << 20;

function timeoutOf(req: ExecRequest): number {
  return (req.timeoutSeconds ?? 60) * 1000 + graceMs;
}

function collected(text: string): string {
  const bytes = new TextEncoder().encode(text);
  if (bytes.length <= maxCollected) return text;
  return new TextDecoder("utf-8", { ignoreBOM: true }).decode(bytes.subarray(0, maxCollected), { stream: true });
}

class Stream implements ExecStream {
  readonly #scope: Scope;
  readonly #events: AsyncGenerator<ExecEvent>;

  constructor(transport: Transport, path: string, req: ExecRequest, o?: RequestOptions) {
    this.#scope = new Scope(o?.signal);
    this.#events = this.#run(transport, path, req, o?.timeoutMs);
  }

  close(): void {
    this.#scope.abort();
  }

  [Symbol.asyncIterator](): AsyncIterator<ExecEvent> {
    const it = this.#events;
    return {
      next: () => it.next(),
      return: (value?: unknown) => {
        this.close();
        return it.return(value as ExecEvent);
      },
    };
  }

  async *#run(transport: Transport, path: string, req: ExecRequest, timeoutMs?: number): AsyncGenerator<ExecEvent> {
    const { signal } = this.#scope;
    try {
      const res = await transport.request<BodyStream>({
        method: "POST",
        path,
        json: req,
        headers: { Accept: "text/event-stream" },
        read: "stream",
        retry: "never",
        timeoutMs: timeoutOf(req),
        options: { signal, timeoutMs },
      });
      for await (const frame of sseFrames(res.body, signal, `POST ${path}`)) {
        const data = JSON.parse(frame.data) as Record<string, unknown>;
        if (frame.event === "stdout" || frame.event === "stderr") {
          yield { kind: frame.event, data: data.data as string };
        } else if (frame.event === "exit") {
          yield { kind: "exit", ...(data as ExecExit) };
          return;
        } else if (frame.event === "error") {
          throw errorFromBody({ error: data.error }, data.status as number, res.headers.get("Request-Id"), null);
        }
      }
    } catch (e) {
      if (signal.aborted) return;
      throw e;
    } finally {
      this.close();
    }
  }
}

/** Commands in an agent's sandbox. Each request runs the command once, so the SDK sends it once and never retries. */
export class Exec extends Routes {
  /** Runs a command, not through a shell, and returns its collected output and exit. */
  async run(req: ExecRequest, o: RequestOptions = {}): Promise<ExecResult> {
    const limits = { signal: o.signal, retryForMs: o.timeoutMs ?? timeoutOf(req) };
    return await this.transport.together(`POST ${this.path}`, limits, async ({ signal }) => {
      const out = { stdout: "", stderr: "" };
      for await (const e of this.stream(req, { signal })) {
        if (e.kind === "exit") {
          const [stdout, stderr] = [collected(out.stdout), collected(out.stderr)];
          const truncated = stdout !== out.stdout || stderr !== out.stderr;
          return { exitCode: e.exitCode, signal: e.signal, durationMs: e.durationMs, stdout, stderr, truncated };
        }
        if (out[e.kind].length <= maxCollected) out[e.kind] += e.data;
      }
      throw signal?.reason;
    });
  }

  /**
   * Runs a command and streams its stdout and stderr as they come, then its exit. The server sends a comment every
   * 15 seconds; a connection silent for 45 has gone, and ends the stream with a PaddockTimeoutError.
   */
  stream(req: ExecRequest, o?: RequestOptions): ExecStream {
    return new Stream(this.transport, this.path, req, o);
  }
}
