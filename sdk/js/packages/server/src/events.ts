// SPDX-License-Identifier: Apache-2.0

import {
  Routes,
  Subscription,
  list,
  type ConnectionUpdate,
  type Cursor,
  type Event,
  type List,
  type ListParams,
  type QueryValue,
  type RequestOptions,
  type SubscriptionState,
} from "@paddockai/wire";

/** What a read of the raw log reads. */
export interface EventListParams extends ListParams {
  /** Events per page: default 100, at most 1000. */
  limit?: number;
  /** The nextCursor of a page of the same log and filters: it continues in that page's direction, in place of after and before. */
  cursor?: Cursor;
  /** Only that session's view of the log. */
  session?: string;
  /** Only these event types. */
  types?: string[];
  /** Read forward: the events with a seq above it. */
  after?: number;
  /** Read backward: the events just below it; head ends at the newest event. */
  before?: number | "head";
}

/** Where a raw stream starts. */
export interface EventStreamOptions {
  session?: string;
  types?: string[];
  /** Replay the stored events with a seq above it, then go on live. */
  after?: number;
  signal?: AbortSignal;
}

/** One frame of a raw stream. */
export type EventFrame =
  | { kind: "event"; event: Event }
  | { kind: "live"; event: Event }
  | { kind: "synced"; seq: number }
  | ConnectionUpdate
  | { kind: "end"; reason: "deleted" | "closed" };

/** A raw stream: it resumes after a disconnect from the last stored event's seq. */
export interface EventStream extends AsyncIterable<EventFrame> {
  readonly cursor: string | null;
  readonly state: SubscriptionState;
  close(): void;
}

/** The raw event log of an agent, or of one session: a deployment credential only. */
export class Events extends Routes {
  /** A read of the log, a page at a time, each page in ascending seq order. */
  list(p: EventListParams = {}, o?: RequestOptions): List<Event> {
    const { cursor, after, before, ...rest } = p;
    const filters: Record<string, QueryValue> = { ...rest, types: p.types?.join(",") };
    return list<Event>(this.transport, this.at("events"), { ...filters, cursor }, o, { start: { after, before } });
  }

  /** The stored events after after, then live. */
  stream(s: EventStreamOptions = {}): EventStream {
    return new Subscription<EventFrame>(this.transport, {
      path: this.at("stream"),
      query: { session: s.session, types: s.types?.join(","), after: s.after },
      signal: s.signal,
      decode: (frame) => {
        switch (frame.event) {
          case "event":
          case "live":
            return { kind: frame.event, event: JSON.parse(frame.data) as Event };
          case "synced":
            return { kind: "synced", seq: (JSON.parse(frame.data) as { seq: number }).seq };
          default:
            return undefined;
        }
      },
      lifecycle: true,
    });
  }
}

/** The raw event log of one session: the agent's log with the session filter set. */
export interface SessionEvents {
  list(p?: Omit<EventListParams, "session">, o?: RequestOptions): List<Event>;
  stream(s?: Omit<EventStreamOptions, "session">): EventStream;
}
