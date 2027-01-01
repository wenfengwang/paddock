// SPDX-License-Identifier: Apache-2.0

import type {
  Item,
  Marker,
  PaddockClient,
  PendingQuestion,
  Session,
  SessionHandle,
  SessionLive,
  SessionSnapshot,
  SessionSubscription,
  Task,
  Thread,
  TurnHead,
  ViewUpdate,
} from "@paddockai/client";
import type { Drafts } from "./drafts";
import { equal } from "./emitter";
import { asActionError, type ActionError } from "./errors";
import { Rows, byPosition, inWindow, type Placed } from "./rows";
import type { Entry } from "./types";
import { WatchedStore } from "./watched-store";

export const retainedSessions = 8;

interface Facts {
  threads?: readonly Thread[];
  tasks?: readonly Task[];
  turns?: readonly (TurnHead & { items?: readonly Item[] })[];
  items?: readonly Item[];
  markers?: readonly Marker[];
}

interface Page extends Facts {
  nextCursor: string | null;
  start?: string | null;
}

type Source = "frame" | "snapshot" | "page";

type Kind = "turns" | "thread" | "task" | "threads" | "tasks";

export interface PagedView {
  loading: boolean;
  hasMore: boolean;
  loadingMore: boolean;
  error: ActionError | null;
  loadMore(): Promise<void>;
}

class Reading {
  readonly kind: Kind;
  readonly id: string;
  readonly loadMore: () => Promise<void>;
  users = 0;
  loaded = false;
  cursor: string | null = null;
  start: string | null = null;
  busy: Promise<void> | null = null;
  error: ActionError | null = null;

  constructor(kind: Kind, id: string, read: (reading: Reading) => Promise<void>) {
    this.kind = kind;
    this.id = id;
    this.loadMore = () => read(this);
  }

  took(page?: Page): void {
    this.loaded = page !== undefined;
    this.cursor = page?.nextCursor ?? null;
    this.start = this.cursor === null ? null : (page?.start ?? this.start);
    this.busy = null;
    this.error = null;
  }

  get view(): PagedView {
    return {
      loading: !this.loaded,
      hasMore: this.cursor !== null,
      loadingMore: this.loaded && this.busy !== null,
      error: this.error,
      loadMore: this.loadMore,
    };
  }
}

const viewFields = new Set(["threads", "turns", "nextCursor", "tasks", "queue", "items", "markers", "cursor", "live"]);

function sessionOf(s: SessionSnapshot): Session {
  return Object.fromEntries(Object.entries(s).filter(([key]) => !viewFields.has(key))) as Session;
}

export class SessionStore extends WatchedStore<ViewUpdate> {
  readonly drafts: Drafts;
  session: Session | null = null;
  live: SessionLive | null = null;
  actionError: ActionError | null = null;
  readonly threads = new Map<string, Thread>();
  readonly turns = new Map<string, TurnHead>();
  readonly items = new Map<string, Item>();
  readonly tasks = new Map<string, Task>();
  readonly markers = new Map<string, Marker>();
  readonly endedTurns = new Set<string>();
  readonly #retained: Set<SessionStore>;
  readonly #rows = new Rows();
  readonly #readings = new Map<string, Reading>();
  readonly #lists = new Map<string, { changes: number; pending: unknown; value: readonly unknown[] }>();
  readonly #questions = new Map<string, PendingQuestion>();
  #newest = "";

  constructor(id: string, client: PaddockClient, drafts: Drafts, retained: Set<SessionStore>) {
    super(id, client);
    this.drafts = drafts;
    this.#retained = retained;
  }

  get handle(): SessionHandle {
    return this.client.session(this.id);
  }

  question(id: string): PendingQuestion | undefined {
    const asked = this.session?.summary.pendingQuestions.find((q) => q.id === id);
    if (asked && !equal(asked, this.#questions.get(id))) this.#questions.set(id, asked);
    return asked && this.#questions.get(id);
  }

  childThreads(): readonly Thread[] {
    return this.#list("threads", () => [...this.threads.values()].filter((t) => t.id !== "main").sort(byPosition));
  }

  tasksOf(threadId: string | null): readonly Task[] {
    return this.#list(`tasks ${threadId ?? ""}`, () =>
      [...this.tasks.values()].filter((t) => threadId === null || t.threadId === threadId).sort(byPosition),
    );
  }

  turnEntries(turnId: string): readonly Entry[] {
    return this.#list(`turn ${turnId}`, () => this.#rows.entries(`turn ${turnId}`));
  }

  timeline(threadId: string): PagedView & { entries: readonly Entry[] } {
    const { loaded, start, view } = this.#reading("turns", threadId);
    const entries = this.#list(`timeline ${threadId}`, () => {
      const placed = loaded ? this.#rows.entries(`thread ${threadId}`, start) : [];
      if (threadId !== "main") return placed;
      const sent = this.drafts.pending.filter((p) => !this.items.has(p.messageId));
      return [
        ...placed,
        ...this.#rows.entries("queue"),
        ...sent.map(({ messageId }): Entry => ({ kind: "pending", id: messageId })),
      ];
    });
    return { entries, ...view };
  }

  childList(kind: "threads" | "tasks"): PagedView & { items: readonly (Thread | Task)[] } {
    const { loaded, start, view } = this.#reading(kind);
    const all: readonly (Thread | Task)[] = kind === "threads" ? this.childThreads() : this.tasksOf(null);
    const items = this.#list(`list ${kind}`, () =>
      all.filter((x) => loaded && inWindow(start, x)).sort((a, b) => byPosition(b, a)),
    );
    return { items, ...view };
  }

  #list<T>(key: string, make: () => readonly T[]): readonly T[] {
    const { changes } = this.#rows;
    const { pending } = this.drafts;
    const last = this.#lists.get(key);
    if (last?.changes === changes && last.pending === pending) return last.value as readonly T[];
    const made = make();
    const value = last && equal(last.value, made) ? (last.value as readonly T[]) : made;
    this.#lists.set(key, { changes, pending, value });
    return value;
  }

  #reading(kind: Kind, id = ""): Reading {
    const key = `${kind} ${id}`;
    let reading = this.#readings.get(key);
    if (!reading) this.#readings.set(key, (reading = new Reading(kind, id, (r) => this.#more(r))));
    return reading;
  }

  use(kind: Kind, id?: string): () => void {
    const reading = this.#reading(kind, id);
    reading.users++;
    this.#start(reading);
    return () => {
      reading.users--;
    };
  }

  #start({ kind, id, users, loaded, loadMore }: Reading): void {
    const held = (kind === "thread" && this.threads.has(id)) || (kind === "task" && this.tasks.has(id));
    if (users > 0 && !loaded && !held) void loadMore();
  }

  #more(reading: Reading): Promise<void> {
    if (reading.busy) return reading.busy;
    if (!this.snapshotted || (reading.loaded && reading.cursor === null)) return Promise.resolve();
    reading.error = null;
    reading.busy = this.#read(reading);
    this.changed();
    return reading.busy;
  }

  async #read(reading: Reading): Promise<void> {
    const { generation } = this;
    try {
      const page = await this.#fetch(reading);
      if (generation !== this.generation) return;
      this.#merge(page, "page");
      reading.took(page);
      this.#rows.changes++;
    } catch (e) {
      if (generation !== this.generation) return;
      reading.busy = null;
      reading.error = asActionError(e);
      reading.loaded ||= reading.kind === "thread" || reading.kind === "task";
    }
    this.changed();
  }

  async #fetch({ kind, id, cursor }: Reading): Promise<Page> {
    const at = cursor === null ? {} : { cursor };
    if (kind === "thread") return { threads: [await this.handle.getThread(id)], nextCursor: null };
    if (kind === "task") return { tasks: [await this.handle.getTask(id)], nextCursor: null };
    if (kind === "turns") {
      const page = await this.handle.history({ threadId: id, ...at });
      return { ...page, start: page.turns[0]?.position };
    }
    const { data, nextCursor } = await (kind === "threads" ? this.handle.threads(at) : this.handle.tasks(at));
    return { [kind]: data, nextCursor, start: data.at(-1)?.position };
  }

  readonly stop = (target?: { threadId: string } | { taskId: string }): Promise<void> => {
    const main = !target || ("threadId" in target && target.threadId === "main");
    return this.#act(() => this.handle.stop(main ? {} : { target }));
  };

  readonly compact = (): Promise<void> => this.#act(() => this.handle.compact());

  async #act(call: () => Promise<unknown>): Promise<void> {
    this.actionError = null;
    this.changed();
    try {
      await call();
    } catch (e) {
      this.actionError = asActionError(e);
      this.changed();
    }
  }

  protected watch(from: { since?: string }): SessionSubscription {
    return this.handle.watch(from);
  }

  protected override open(): void {
    this.#retained.delete(this);
    super.open();
  }

  protected override keep(): boolean {
    this.#retained.add(this);
    const [oldest] = this.#retained;
    if (this.#retained.size > retainedSessions) oldest?.discard();
    return true;
  }

  protected override emit(): void {
    const seenUntil = this.connection === "live" ? this.triedAt : 0;
    this.drafts.confirm((messageId, recordedAt) => this.items.has(messageId) || recordedAt < seenUntil);
    super.emit();
  }

  #clear(): void {
    for (const held of [this.threads, this.turns, this.items, this.tasks, this.markers, this.#rows]) held.clear();
    for (const reading of this.#readings.values()) reading.took();
  }

  protected reset(): void {
    this.#retained.delete(this);
    this.#clear();
    this.#lists.clear();
    this.session = null;
    this.live = null;
    this.actionError = null;
  }

  protected apply(u: ViewUpdate): void {
    if (u.kind === "snapshot") return this.#snapshot(u.session);
    if (u.kind === "session") this.session = u.session;
    else if (u.kind === "live") this.live = u.live;
    else if (u.kind === "thread") this.#merge({ threads: [u.thread] }, "frame");
    else if (u.kind === "turn") this.#merge({ turns: [u.turn] }, "frame");
    else if (u.kind === "item") this.#merge({ items: [u.item] }, "frame");
    else if (u.kind === "task") this.#merge({ tasks: [u.task] }, "frame");
    else if (u.kind === "marker") this.#merge({ markers: [u.marker] }, "frame");
    else return;
    this.changed();
  }

  #snapshot(s: SessionSnapshot): void {
    this.snapshot();
    this.#clear();
    this.session = sessionOf(s);
    this.live = s.live;
    this.#merge({ ...s, items: [...s.items, ...s.queue] }, "snapshot");
    this.#reading("turns", "main").took({ nextCursor: s.nextCursor, start: s.turns[0]?.position });
    for (const reading of this.#readings.values()) this.#start(reading);
    this.flush();
  }

  #merge({ threads = [], tasks = [], turns = [], items = [], markers = [] }: Facts, from: Source): void {
    const newest = this.#newest;
    const threadsTaken = this.#take(this.threads, threads, from);
    const tasksTaken = this.#take(this.tasks, tasks, from);
    if (threadsTaken.length + tasksTaken.length > 0) this.#rows.changes++;
    for (const { id, position } of threadsTaken) {
      if (from === "frame" && position > newest) this.#reading("turns", id).took({ nextCursor: null });
    }
    const heads = turns.map(({ items: _, ...head }) => head);
    for (const { id, position, threadId, endedAt } of this.#take(this.turns, heads, from)) {
      this.#rows.put("turn", id, position, `thread ${threadId}`);
      if (from !== "page" && endedAt !== null) this.#ended(id);
    }
    for (const item of this.#take(this.items, [...turns.flatMap((t) => t.items ?? []), ...items], from)) {
      const queued = item.state === "queued";
      const place = item.turnId !== null ? `turn ${item.turnId}` : queued ? "queue" : `thread ${item.threadId}`;
      this.#rows.put("item", item.id, item.position, place);
    }
    if (this.#take(this.markers, markers, from).length + turns.length === 0) return;
    for (const { id, position, turnId } of this.markers.values()) {
      const inTurn = turnId !== null && this.turns.has(turnId);
      this.#rows.put("marker", id, position, inTurn ? `turn ${turnId}` : "thread main");
    }
  }

  #ended(turnId: string): void {
    this.endedTurns.add(turnId);
    for (const item of this.items.values()) {
      if (item.turnId === turnId && item.state === "streaming")
        this.items.set(item.id, { ...item, state: "unfinished" });
    }
  }

  #take<T extends Placed & { id: string }>(held: Map<string, T>, brought: readonly T[], from: Source): T[] {
    return brought.filter((x) => {
      const placeable = typeof x.id === "string" && (typeof x.position === "string" || x.position === null);
      if (!placeable || (from === "page" && held.has(x.id))) return false;
      held.set(x.id, x);
      if (from !== "page" && x.position !== null && x.position > this.#newest) this.#newest = x.position;
      return true;
    });
  }
}
