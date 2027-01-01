// SPDX-License-Identifier: Apache-2.0

import type * as gen from "./gen/openapi";

export type * from "./gen/openapi";

/** The type of a known event. */
export type EventType = gen.KnownEvent["type"];
/** A harness: one paddock runs today, or one added later. */
export type Harness = "claude-code" | "codex" | "pi" | "native" | (string & {});
/** An error code of the API (design/spec/264 section 2.7). */
export type ErrorCode = gen.Error["code"];

/** A message write with no body of its own: a compact, and the base of a stop and an answer. Each is a message and may carry its own id. */
export interface ControlRequest {
  /** msg_ and a ULID; minted once per call when left out, so every retry of the call is one message. */
  messageId?: string;
}

/** A stop: without a target it stops the main thread's running turn, with one only that child thread or task. */
export interface StopRequest extends ControlRequest {
  target?: { threadId: string } | { taskId: string };
  /** Also cancel every message queued in the session; left out, true without a target and false with one. */
  cancelQueued?: boolean;
}

/** An answer to every question of a pending question request, or its dismissal; an input too, with its own id. */
export type AnswerRequest = ControlRequest & ({ answers: Record<string, gen.QuestionAnswer> } | { dismiss: true });

/** A client token's request: every field of CreateClientTokenRequest, with exactly one of agents and session. */
export type ClientTokenRequest = Omit<gen.CreateClientTokenRequest, "agents" | "session"> &
  ({ agents: string[]; session?: never } | { session: string; agents?: never });

/** Files to commit to an agent's directory. */
export interface CreateCommitRequest {
  /** Says what changed and why. It stays in the agent's history, where the agent reads it. */
  message: string;
  /** The new content of each file, by its path in the directory. null deletes the file; "" leaves it empty. */
  files: Record<string, string | null>;
  /** The version the change was made from: 409 conflict(behind) when it is not the live one. */
  parent?: string;
}

/** What a revert says beside the commit it takes back. */
export interface RevertCommitRequest {
  /** Default: one that names the reverted commit. */
  message?: string;
  /** The version the revert was decided on: 409 conflict(behind) when it is not the live one. */
  parent?: string;
}
