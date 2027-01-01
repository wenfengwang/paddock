// SPDX-License-Identifier: Apache-2.0

import { PaddockConnectionError, PaddockError, inputError } from "./errors";
import { TerminalsRoutes } from "./gen/methods";
import { Ended, Loop } from "./loop";
import type { WebSocketConstructor } from "./options";
import { segment, untilAborted, type Transport } from "./transport";

/** One message of an attached terminal. */
export type TerminalMessage =
  | { kind: "output"; data: Uint8Array }
  | { kind: "exit"; exitCode: number | null }
  | { kind: "connection"; state: "open" | "reconnecting" };

/**
 * A client attached to a terminal: output to read, input and resizes to send. Iterating it connects, and each
 * open of the connection, the first included, is yielded as `{ kind: "connection", state: "open" }`.
 */
export interface TerminalConnection extends AsyncIterable<TerminalMessage> {
  /**
   * Sends input. Input given before the connection first opens, also while a first attach the server refused is
   * attempted again, is copied, kept and sent at that open, in order; more than 1 MiB of it is refused with a
   * PaddockError (invalid_request) and not kept. Input while a dropped connection reconnects is dropped.
   */
  write(data: Uint8Array | string): void;
  /**
   * Sends a resize. Of the resizes given before the connection first opens, the latest is kept and sent at that
   * open, before the input; a resize while a dropped connection reconnects is dropped.
   */
  resize(cols: number, rows: number): void;
  /** Detaches this client; the terminal keeps running. */
  close(): void;
}

const terminalProtocol = "paddock.terminal.v1";

const maxInputBeforeOpen = 1 << 20;

/** What the app gave before the connection first opened: the input in its order, and the latest size. */
interface Early {
  input: Uint8Array[];
  bytes: number;
  resize?: string;
}

/**
 * An attach that survives disconnects: it attaches again with backoff and so gets the scrollback again, after the
 * connection's open. When the server refuses an attach, the terminal's GET tells why: a 401 there renews the
 * client token, sleeping allows another attach since it can wake the sandbox, and a failed wake or another error
 * that a retry cannot fix ends the attach with that PaddockError.
 */
class Attachment extends Loop<TerminalMessage> implements TerminalConnection {
  readonly #WebSocket: WebSocketConstructor;
  readonly #url: string;
  readonly #check: (signal: AbortSignal) => Promise<unknown>;
  #ws: WebSocket | null = null;
  #early: Early | null = { input: [], bytes: 0 };

  constructor(
    transport: Transport,
    url: string,
    WS: WebSocketConstructor,
    check: (signal: AbortSignal) => Promise<unknown>,
    signal?: AbortSignal,
  ) {
    super(transport, signal);
    this.#url = url;
    this.#WebSocket = WS;
    this.#check = check;
  }

  write(data: Uint8Array | string): void {
    const bytes = typeof data === "string" ? new TextEncoder().encode(data) : data;
    if (this.#ws?.readyState === 1) return this.#ws.send(bytes);
    if (!this.#early || this.state === "ended") return;
    if (this.#early.bytes + bytes.byteLength > maxInputBeforeOpen) {
      throw inputError("data", "more than 1 MiB of input before the terminal's connection opened");
    }
    this.#early.input.push(bytes.slice());
    this.#early.bytes += bytes.byteLength;
  }

  resize(cols: number, rows: number): void {
    const message = JSON.stringify({ resize: { cols, rows } });
    if (this.#ws?.readyState === 1) this.#ws.send(message);
    else if (this.#early) this.#early.resize = message;
  }

  protected report(state: string): TerminalMessage[] {
    return state === "open" || state === "reconnecting" ? [{ kind: "connection", state }] : [];
  }

  protected async connect(credential: string, signal: AbortSignal): Promise<AsyncIterable<TerminalMessage>> {
    const protocols = credential ? [terminalProtocol, `bearer.${credential}`] : [terminalProtocol];
    const ws = new this.#WebSocket(this.#url, protocols);
    ws.binaryType = "arraybuffer";
    this.#ws = ws;
    const messages: TerminalMessage[] = [];
    let code: number | null = null;
    let wake = () => {};
    ws.addEventListener("message", ({ data }: MessageEvent<string | ArrayBuffer>) => {
      if (typeof data !== "string") messages.push({ kind: "output", data: new Uint8Array(data) });
      else {
        const { exit } = JSON.parse(data) as { exit?: { exitCode: number | null } };
        if (exit) messages.push({ kind: "exit", exitCode: exit.exitCode });
      }
      wake();
    });
    const opened = new Promise<boolean>((resolve) => {
      ws.addEventListener("open", () => {
        if (!signal.aborted) this.#sendEarly(ws);
        resolve(true);
      });
      ws.addEventListener("close", (ev: CloseEvent) => {
        code = ev.code;
        resolve(false);
        wake();
      });
      // Node.js reports a refused upgrade only as an error, with no close after it.
      ws.addEventListener("error", () => resolve(false));
    });
    signal.addEventListener("abort", () => {
      ws.close(1000);
      wake();
    });
    if (!(await untilAborted(opened, signal))) await this.#refused(signal);
    return (async function* () {
      for (;;) {
        const message = messages.shift();
        if (message) yield message;
        else if (signal.aborted) throw signal.reason;
        else if (code !== null) throw code === 1000 ? new Ended() : new PaddockConnectionError(`closed with ${code}`);
        else await new Promise<void>((resolve) => (wake = resolve));
        if (message?.kind === "exit") throw new Ended();
      }
    })();
  }

  #sendEarly(ws: WebSocket): void {
    if (this.#early?.resize) ws.send(this.#early.resize);
    for (const bytes of this.#early?.input ?? []) ws.send(bytes);
    this.#early = null;
  }

  async #refused(signal: AbortSignal): Promise<never> {
    try {
      await this.#check(signal);
    } catch (e) {
      if (PaddockError.is(e) && (e.reason === "wake_failed" || (e.status !== 503 && !e.retryable))) throw new Ended(e);
    }
    throw new PaddockConnectionError("the attach was refused");
  }
}

/** The terminals of an agent's sandbox, by ids the client chooses. */
export class Terminals<A extends object = object> extends TerminalsRoutes<A> {
  /**
   * Attaches to the terminal: its scrollback, then live output. Input and a resize given before the connection first
   * opens are sent at that open. After a disconnect it attaches again; each open of the connection comes right before
   * the scrollback replays, so an open that follows a reconnecting is the moment to clear the screen.
   */
  attach(terminalId: string, o?: { signal?: AbortSignal }): TerminalConnection {
    const path = this.at(segment("terminalId", terminalId), "attach");
    const WS = this.transport.WebSocket ?? (globalThis.WebSocket as WebSocketConstructor | undefined);
    if (!WS) {
      throw inputError("WebSocket", "no WebSocket: pass one in the options");
    }
    const url = this.transport.url(path).replace(/^http/, "ws");
    return new Attachment(this.transport, url, WS, (signal) => this.get(terminalId, { signal }), o?.signal);
  }
}
