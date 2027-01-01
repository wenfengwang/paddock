// SPDX-License-Identifier: Apache-2.0

import type { SubscriptionState } from "./loop";
import type { SessionOrder } from "./session-list";
import type { ConnectionUpdate, EndUpdate } from "./subscription";
import type {
  AgentWatchFrameEnd,
  Cursor,
  KnownAgentWatchFrame,
  KnownSessionWatchFrame,
  KnownSessionsWatchFrame,
  SessionsWatchFrameEnd,
  SessionWatchFrameDelta,
  SessionWatchFrameEnd,
  UnknownKind,
} from "./types";

/** One update of a session watch. */
export type ViewUpdate =
  | Exclude<KnownSessionWatchFrame, SessionWatchFrameEnd | SessionWatchFrameDelta>
  | ConnectionUpdate
  | EndUpdate
  | { kind: UnknownKind; cursor?: Cursor | null };

/** One update of an agent watch. */
export type AgentUpdate =
  | Exclude<KnownAgentWatchFrame, AgentWatchFrameEnd>
  | ConnectionUpdate
  | EndUpdate
  | { kind: UnknownKind; cursor?: Cursor | null };

/** One update of a watch of an agent's sessions. */
export type SessionsUpdate =
  | Exclude<KnownSessionsWatchFrame, SessionsWatchFrameEnd>
  | ConnectionUpdate
  | EndUpdate
  | { kind: UnknownKind; cursor?: Cursor | null };

/** What a watch of an agent's sessions begins with. */
export interface SessionsWatchOptions {
  /** Continue after this cursor; without one the watch begins with the sessions that the agent has, newest first. */
  since?: Cursor;
  /** How many sessions a watch without since begins with: all of them when left out, none with 0. */
  limit?: number;
  /** The fact that says which sessions are the newest: createdAt, the default, or lastActivityAt. */
  order?: SessionOrder;
  /** Ends the watch with end, reason closed. */
  signal?: AbortSignal;
}

/** Where a session watch starts. */
export interface WatchOptions {
  /** Continue after this cursor; without one the watch starts with a snapshot. */
  since?: Cursor;
  /** The main thread's turns in the first snapshot, 1 to 50; default 20. */
  turns?: number;
  /** Ends the watch with end, reason closed. */
  signal?: AbortSignal;
}

/** Where an agent watch starts. */
export interface AgentWatchOptions {
  /** Continue after this cursor; without one the watch starts with a snapshot of the agent. */
  since?: Cursor;
  /** Ends the watch with end, reason closed. */
  signal?: AbortSignal;
}

/** A watch, continued after a disconnect from where it stopped. */
export interface WatchSubscription<U> extends AsyncIterable<U> {
  /** The cursor of the latest update that carried one. */
  readonly cursor: Cursor | null;
  readonly state: SubscriptionState;
  close(): void;
  /**
   * Drops the current connection at once and opens a new one from cursor, without the backoff wait; also cuts a backoff
   * wait short. For an app that knows its network changed or that came back to the foreground.
   */
  reconnect(): void;
}

/** A session watch: its current state, then each change. */
export type SessionSubscription = WatchSubscription<ViewUpdate>;

/** An agent watch: the agent, then each change of it and of its agent-level facts. */
export type AgentSubscription = WatchSubscription<AgentUpdate>;

/** A watch of an agent's sessions: those it has, then synced, then each change of them. */
export type SessionsSubscription = WatchSubscription<SessionsUpdate>;
