// SPDX-License-Identifier: Apache-2.0

import type { Author } from "./types";

/** The last, optional argument of every method. */
export interface RequestOptions {
  /** Aborts the call: the attempt in flight and any retry still to come. */
  signal?: AbortSignal;
  /** The timeout of each attempt, overriding the client's. */
  timeoutMs?: number;
}

/**
 * The last, optional argument of a message write: send, stop, compact, answer and a session's create with a message.
 * Its message id makes a retry safe.
 */
export interface MessageOptions extends RequestOptions {
  /**
   * How long the call may go on trying, instead of the client's maxRetries. The time covers reading the attachments,
   * the credential, every attempt and every wait; no attempt starts after it, and the call then fails with the last
   * attempt's error, or with a PaddockTimeoutError when none has ended.
   */
  retryForMs?: number;
}

/** The last, optional argument of every write but a message write. */
export interface WriteOptions extends RequestOptions {
  /**
   * The Idempotency-Key of a write that stores a receipt. The SDK mints one per call when it is left out and sends
   * it on every retry; a caller's own key also makes a retry from another process replay the same receipt.
   */
  idempotencyKey?: string;
}

/** What the server SDK adds to the options of every write; a client token's writes are its own author's. */
export interface AuthorOption {
  /** The person the write is made for, sent in the Paddock-Author header. */
  author?: Author;
}

/** The constructor of a WebSocket, the global one by default. */
export type WebSocketConstructor = new (url: string | URL, protocols?: string | string[]) => WebSocket;
