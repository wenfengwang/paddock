// SPDX-License-Identifier: Apache-2.0

import type { SessionListParams } from "./gen/methods";
import type { SseFrame } from "./sse";
import type { ConnectionUpdate, EndUpdate } from "./subscription";
import type { Transport } from "./transport";
import type { KnownSessionsWatchFrame, Session } from "./types";
import type { SessionsWatchOptions, WatchSubscription } from "./view";
import { updateOf, watchSessions } from "./watch";

/** The fact a session list sorts on, newest first: its creation, or its summary's lastActivityAt. */
export type SessionOrder = NonNullable<SessionListParams["order"]>;

/** The newest-first comparison of a session list's order, ties broken by id. */
export function sessionOrder(order: SessionOrder): (a: Session, b: Session) => number {
  const key = (s: Session) => (order === "createdAt" ? s.createdAt : s.summary.lastActivityAt);
  return (a, b) => {
    const ka = key(a);
    const kb = key(b);
    if (ka !== kb) return ka < kb ? 1 : -1;
    return a.id < b.id ? 1 : a.id > b.id ? -1 : 0;
  };
}

/** The newest sessions of an agent, in the list's order. */
export interface SessionList {
  readonly kind: "list";
  readonly sessions: readonly Session[];
  /** Whether the agent has older sessions than these. */
  readonly hasMore: boolean;
}

/** A session list kept current: the list, then the whole list again after each change. */
export type SessionsFollow = WatchSubscription<SessionList | ConnectionUpdate | EndUpdate>;

export function followSessions(transport: Transport, path: string, options: SessionsWatchOptions): SessionsFollow {
  const { order = "createdAt", limit = 50, signal } = options;
  const newestFirst = sessionOrder(order);
  let opening: Session[] = [];
  let list: SessionList | undefined;
  const opened = () => (opening = []);
  const decode = (frame: SseFrame): SessionList | undefined => {
    const u = updateOf(frame) as KnownSessionsWatchFrame | undefined;
    if (!list) {
      if (u?.kind === "session") opening.push(u.session);
      if (u?.kind === "synced") list = { kind: "list", sessions: opening, hasMore: u.hasMore === true };
      return list;
    }
    if (u?.kind !== "session" && u?.kind !== "sessionDeleted") return undefined;
    const { sessions, hasMore } = list;
    const id = u.kind === "session" ? u.session.id : u.sessionId;
    const next = sessions.filter((s) => s.id !== id);
    const last = sessions[sessions.length - 1];
    const joins = u.kind === "session" && !(hasMore && last && newestFirst(u.session, last) > 0);
    if (next.length === sessions.length && !joins) return undefined;
    if (u.kind === "session") next.push(u.session);
    list = { kind: "list", sessions: next.sort(newestFirst), hasMore };
    return list;
  };
  return watchSessions(transport, path, { order, limit, signal }, { opened, decode });
}
