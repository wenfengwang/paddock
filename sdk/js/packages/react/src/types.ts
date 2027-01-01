// SPDX-License-Identifier: Apache-2.0

import type { PaddockConnectionError, PaddockError } from "@paddockai/client";

/**
 * The state of a store's subscription: connecting until the first snapshot or list, live once synced, reconnecting
 * while the SDK restores a dropped connection (the data stays), deleted when the session or agent is deleted (the data
 * stays), error when the subscription ended with an error that does not go away on retry; reconnect() opens it again.
 */
export type Connection = "connecting" | "live" | "reconnecting" | "deleted" | "error";

/**
 * One row of a timeline or of a turn. The id is the React key: a turn's, item's or marker's id, or for a pending
 * send its message id. Read the row with useTurn, useItem, useMarker, or useComposer().pending.
 */
export interface Entry {
  kind: "turn" | "item" | "marker" | "pending";
  id: string;
}

/** Why a message's attachments cannot be sent: more than 10, one over 20 MiB, or over 32 MiB together. */
export type AttachmentProblem = "too_many" | "file_too_large" | "total_too_large";

/**
 * A send the server has not confirmed yet. sending: still being sent, retried with the same id while its outcome is
 * unknown; failed: not confirmed, retry or discard it. Once the watch shows its id it is an input of the
 * timeline and leaves the pending list.
 */
export interface PendingInput {
  messageId: string;
  text: string;
  attachments: readonly { name: string; mediaType: string; size: number }[];
  /** The metadata given to the composer's send; null when it was given none. */
  metadata: Readonly<Record<string, unknown>> | null;
  state: "sending" | "failed";
  error: PaddockError | PaddockConnectionError | Error | null;
}
