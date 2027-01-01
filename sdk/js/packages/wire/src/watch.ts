// SPDX-License-Identifier: Apache-2.0

import type { SseFrame } from "./sse";
import { Subscription, parseObject, type StreamSpec } from "./subscription";
import type { Transport } from "./transport";
import type { AssistantReasonMessage, AssistantTextMessage, Item, KnownSessionWatchFrame, MessageItem } from "./types";
import type {
  AgentSubscription,
  AgentUpdate,
  AgentWatchOptions,
  SessionSubscription,
  SessionsUpdate,
  SessionsWatchOptions,
  ViewUpdate,
  WatchOptions,
  WatchSubscription,
} from "./view";

/** The update of a watch's frame: the event is its kind, the data its other fields. */
export function updateOf(frame: SseFrame): unknown {
  const data = parseObject(frame.data);
  return data && { kind: frame.event, ...data };
}

function watch<T>(transport: Transport, path: string, w: AgentWatchOptions = {}, more?: Partial<StreamSpec<T>>) {
  return new Subscription<T>(transport, {
    path: `${path}/watch`,
    resumeParam: "since",
    cursor: w.since,
    signal: w.signal,
    lifecycle: true,
    decode: (frame) => updateOf(frame) as T | undefined,
    ...more,
  });
}

type Growing = MessageItem & { message: AssistantTextMessage | AssistantReasonMessage };

const isGrowing = (item: Item): item is Growing => item.state === "streaming";

/** Puts each delta onto the item it belongs to, as the connection gave it, and yields that item whole. */
export function watchSession(transport: Transport, path: string, w: WatchOptions = {}): SessionSubscription {
  const streaming = new Map<string, Growing>();
  const hold = (item: Item) => {
    if (isGrowing(item)) streaming.set(item.id, item);
    else streaming.delete(item.id);
  };
  const decode = (frame: SseFrame): ViewUpdate | undefined => {
    const u = updateOf(frame) as KnownSessionWatchFrame | undefined;
    if (u?.kind === "delta") {
      const item = streaming.get(u.itemId);
      if (!item) return undefined;
      const grown = { ...item, message: { ...item.message, text: item.message.text + u.append } };
      streaming.set(item.id, grown);
      return { kind: "item", item: grown, cursor: null };
    }
    if (u?.kind === "snapshot") {
      streaming.clear();
      for (const turn of u.session.turns) turn.items.forEach(hold);
    }
    if (u?.kind === "item") hold(u.item);
    return u as ViewUpdate | undefined;
  };
  return watch(transport, path, w, { query: { turns: w.turns }, opened: () => streaming.clear(), decode });
}

export function watchAgent(transport: Transport, path: string, w?: AgentWatchOptions): AgentSubscription {
  return watch<AgentUpdate>(transport, path, w);
}

export function watchSessions<T = SessionsUpdate>(
  transport: Transport,
  path: string,
  w: SessionsWatchOptions,
  more?: Partial<StreamSpec<T>>,
): WatchSubscription<T> {
  return watch<T>(transport, path, w, { query: { limit: w.limit, order: w.order }, ...more });
}
