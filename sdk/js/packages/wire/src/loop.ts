// SPDX-License-Identifier: Apache-2.0

import { PaddockConnectionError, PaddockError, PaddockTimeoutError } from "./errors";
import { Scope } from "./scope";
import { untilAborted, type Transport } from "./transport";

export const minReconnectMs = 500;
export const maxReconnectMs = 30_000;
export const idleTimeoutMs = 45_000;
export const stableAfterMs = 30_000;

export type ConnectionState = "connecting" | "open" | "reconnecting";
export type SubscriptionState = ConnectionState | "ended";

export function reconnectDelay(attempt: number, random: () => number = Math.random): number {
  const base = Math.min(maxReconnectMs, minReconnectMs * 2 ** attempt);
  return Math.min(maxReconnectMs, Math.max(minReconnectMs, Math.round(base * (0.8 + 0.4 * random()))));
}

/** Thrown by a connection whose credential the server takes no longer: the next one gets a new one, at once. */
export class Expired extends PaddockConnectionError {}

/** Thrown by a connection to end the loop: with the error that the reader gets, or without one. */
export class Ended extends Error {
  constructor(cause?: unknown) {
    super("the stream ended", { cause });
  }
}

class CredentialFailure extends PaddockConnectionError {}

function credentialFailed(cause: unknown): never {
  throw new CredentialFailure("the credential could not be read", { cause });
}

/** The failure as the reader is told it. It throws what no retry can fix. */
function reasonOf(failure: unknown): Error {
  const reason = failure instanceof CredentialFailure ? failure.cause : failure;
  if (PaddockError.is(reason) && !reason.retryable) throw reason;
  if (!PaddockError.is(failure) && !PaddockConnectionError.is(failure)) throw failure;
  return reason instanceof Error ? reason : failure;
}

/**
 * The one loop behind every connection that the SDK keeps: it connects, yields what comes, and connects again after a
 * disconnect, until it is closed or an error comes that no retry can fix.
 */
export abstract class Loop<T> implements AsyncIterable<T> {
  protected readonly transport: Transport;
  /** Why the last attempt to connect failed, until a connection opens again. */
  protected error: Error | null = null;
  /** Whether this connection has brought something: one that ends before it does is a failed attempt too. */
  protected served = false;
  readonly #scope: Scope;
  #state: SubscriptionState = "connecting";
  #reported = "";
  #iterator: AsyncGenerator<T> | undefined;
  /** What reconnect() cuts short: the connection, or the wait for the next one. */
  #phase: Scope | null = null;
  #kicked = false;
  #failures = 0;

  constructor(transport: Transport, signal?: AbortSignal) {
    this.transport = transport;
    this.#scope = new Scope(signal);
  }

  /** Connects. It resolves once the connection is open, and the updates end by throwing what ended them. */
  protected abstract connect(credential: string, signal: AbortSignal): Promise<AsyncIterable<T>>;
  /** The updates that tell of the connection itself, for a stream that has them. */
  protected abstract report(state: ConnectionState | "deleted" | "closed", retryInMs: number | null): T[];

  get state(): SubscriptionState {
    return this.#scope.signal.aborted ? "ended" : this.#state;
  }

  close(): void {
    this.#scope.abort();
  }

  reconnect(): void {
    this.#kicked = true;
    this.#phase?.abort(new PaddockConnectionError("reconnect"));
  }

  [Symbol.asyncIterator](): AsyncIterator<T> {
    this.#iterator ??= this.#run();
    const it = this.#iterator;
    return {
      next: () => it.next(),
      return: (value?: unknown) => {
        this.close();
        return it.return(value as T);
      },
    };
  }

  *#enter(state: ConnectionState, retryInMs: number | null = null): Generator<T> {
    this.#state = state;
    if (this.#reported === `${state} ${retryInMs}`) return;
    this.#reported = `${state} ${retryInMs}`;
    yield* this.report(state, retryInMs);
  }

  async *#run(): AsyncGenerator<T> {
    const { signal } = this.#scope;
    let renewed = false;
    try {
      for (;;) {
        signal.throwIfAborted();
        if (renewed) this.#state = "connecting";
        else yield* this.#enter("connecting");
        renewed = false;
        this.#kicked = false;
        this.served = false;
        const phase = (this.#phase = new Scope(signal));
        const opening = setTimeout(
          () => phase.abort(new PaddockTimeoutError(`no answer for ${idleTimeoutMs / 1000} seconds`)),
          idleTimeoutMs,
        );
        let credential = "";
        let openedAt = Infinity;
        let failure: unknown;
        try {
          credential = await untilAborted(this.transport.credential().catch(credentialFailed), phase.signal);
          const updates = await this.connect(credential, phase.signal);
          openedAt = Date.now();
          clearTimeout(opening);
          this.error = null;
          yield* this.#enter("open");
          yield* updates;
        } catch (e) {
          failure = e;
        } finally {
          clearTimeout(opening);
          phase.abort();
        }
        signal.throwIfAborted();
        if (Date.now() - openedAt >= stableAfterMs) this.#failures = 0;
        if (failure instanceof Ended) {
          if (failure.cause) throw failure.cause;
          this.#state = "ended";
          yield* this.report("deleted", null);
          return;
        }
        if (this.#kicked) {
          yield* this.#enter("reconnecting", 0);
          continue;
        }
        if (failure instanceof Expired && credential) {
          try {
            await untilAborted(this.transport.renew(credential).catch(credentialFailed), signal);
            renewed = true;
            continue;
          } catch (e) {
            signal.throwIfAborted();
            failure = e;
            this.served = false;
          }
        }
        const reason = reasonOf(failure);
        if (!this.served) this.error = reason;
        yield* this.#pause(PaddockError.is(reason) ? (reason.retryAfterMs ?? 0) : 0);
      }
    } catch (e) {
      this.#state = "ended";
      if (!signal.aborted) throw e;
      yield* this.report("closed", null);
    } finally {
      this.#state = "ended";
      this.#scope.end();
    }
  }

  async *#pause(atLeastMs: number): AsyncGenerator<T> {
    let ms = 0;
    if (!this.#kicked) {
      const delay = reconnectDelay(this.#failures++, this.transport.random);
      ms = Math.min(maxReconnectMs, Math.max(delay, atLeastMs));
    }
    yield* this.#enter("reconnecting", ms);
    if (!this.#kicked) {
      this.#phase = new Scope(this.#scope.signal);
      await this.transport.sleep(ms, this.#phase.signal).catch(() => undefined);
      this.#phase.end();
    }
    this.#scope.signal.throwIfAborted();
    if (this.#kicked) yield* this.#enter("reconnecting", 0);
  }
}
