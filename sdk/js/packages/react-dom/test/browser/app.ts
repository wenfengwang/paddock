// SPDX-License-Identifier: Apache-2.0

import { createElement as h, StrictMode, useRef, useState, type KeyboardEvent } from "react";
import { createRoot } from "react-dom/client";
import type {
  Item,
  PaddockClient,
  SessionSnapshot,
  Thread,
  Turn,
  TurnHead,
  TurnPage,
  ViewUpdate,
} from "@paddockai/client";
import { PaddockProvider, SessionScope, useComposer, useItem, useThread, useTurn, type Entry } from "@paddockai/react";
import { useComposerInput, useStickToBottom } from "../../src/index";

class Stream implements AsyncIterable<ViewUpdate> {
  readonly #frames: ViewUpdate[] = [];
  #wake: (() => void) | null = null;
  #done = false;
  state = "open";
  cursor = null;

  push(...frames: ViewUpdate[]): void {
    this.#frames.push(...frames);
    this.#wake?.();
  }

  close(): void {
    this.#done = true;
    this.state = "ended";
    this.#wake?.();
  }

  async *[Symbol.asyncIterator](): AsyncIterator<ViewUpdate> {
    for (;;) {
      const next = this.#frames.shift();
      if (next !== undefined) {
        yield next;
        continue;
      }
      if (this.#done) return;
      await new Promise<void>((resolve) => (this.#wake = resolve));
      this.#wake = null;
    }
  }
}

const stamp = { occurredAt: "2026-01-01T00:00:00Z", recordedAt: "2026-01-01T00:00:00Z" };

interface Options {
  strict?: boolean;
  layout?: "inside" | "wrapped" | "outside";
  widgets?: boolean;
}

const options = ((window as { appOptions?: Options }).appOptions ?? {}) as Options;

interface Where {
  session: string;
  thread: string;
}

const here = (session = "ses_1", thread = "main"): Where => ({ session, thread });

function position(n: number): string {
  return String(n).padStart(6, "0");
}

function prefix(w: Where): string {
  return w.thread === "main" ? "" : `${w.thread}-`;
}

function label(w: Where): string {
  return `${w.session === "ses_1" ? "" : `${w.session} `}${w.thread === "main" ? "" : `${w.thread} `}`;
}

function item(w: Where, n: number, lines: number): Item {
  const id = `${prefix(w)}i${n}`;
  const text = Array.from({ length: lines }, (_, i) => `${label(w)}turn ${n} line ${i + 1}`).join("\n");
  return {
    id,
    threadId: w.thread,
    turnId: `${prefix(w)}t${n}`,
    at: stamp,
    position: `${position(n)}.1`,
    state: "complete",
    message: { id, kind: "assistant.text", text, phase: null, replyTo: null, metadata: {} },
  };
}

function turn(w: Where, n: number, lines = 3): Turn {
  return {
    id: `${prefix(w)}t${n}`,
    threadId: w.thread,
    generation: 1,
    index: n,
    origin: "user",
    triggers: null,
    harnessTurnId: null,
    state: "completed",
    reason: null,
    error: null,
    stats: null,
    results: [],
    stoppedBy: null,
    startedAt: stamp,
    endedAt: stamp,
    position: position(n),
    modelMessageStops: {},
    items: [item(w, n, lines)],
  };
}

function header(t: Turn): TurnHead {
  const copy: Partial<Turn> = { ...t };
  delete copy.items;
  return copy as TurnHead;
}

function range(first: number, last: number): number[] {
  return Array.from({ length: last - first + 1 }, (_, i) => first + i);
}

const ranges = new Map<string, { first: number; last: number }>();
const children = new Map<string, string[]>();
const watches = new Map<string, Stream>();
let held: { w: Where; resolve: (page: TurnPage) => void } | null = null;
let pageSize = 0;

const key = (w: Where) => `${w.session}/${w.thread}`;

function snapshotFrames(session: string): ViewUpdate[] {
  const r = ranges.get(key(here(session)));
  if (!r) return [];
  const w = here(session);
  const snapshot: SessionSnapshot = {
    id: session,
    agentId: "agt_1",
    externalId: null,
    harness: "claude-code",
    cwd: null,
    metadata: {},
    config: {} as SessionSnapshot["config"],
    createdAt: "2026-01-01T00:00:00Z",
    deleted: false,
    summary: {
      running: false,
      lastTurn: null,
      queued: 0,
      pendingQuestions: [],
      background: [],
      lastActivityAt: "2026-01-01T00:00:00Z",
      turns: 0,
      turnsDurationMs: 0,
    },
    threads: [
      { id: "main", kind: "main", state: "idle", position: "000000" } as Thread,
      ...(children.get(session) ?? []).map(
        (id) => ({ id, kind: "subagent", state: "running", position: "000000" }) as Thread,
      ),
    ],
    turns: range(r.first, r.last).map((n) => turn(w, n)),
    nextCursor: r.first > 1 ? `before-${r.first}` : null,
    tasks: [],
    queue: [],
    items: [],
    markers: [],
    cursor: "c0",
    live: null,
  };
  return [
    { kind: "snapshot", session: snapshot, cursor: "c0" } as ViewUpdate,
    { kind: "synced", cursor: "c1" } as ViewUpdate,
  ];
}

function page(w: Where, from: number, to: number): TurnPage {
  return {
    turns: range(from, to).map((k) => turn(w, k)),
    items: [],
    markers: [],
    threads: [],
    tasks: [],
    nextCursor: from > 1 ? `before-${from}` : null,
  };
}

const show: { current: (w: Where) => void } = { current: () => undefined };

const harness = {
  historyCalls: 0,
  sends: [] as string[],
  attachments: [] as string[],
  focusedInClick: false,

  snapshot(from: number, to: number, session = "ses_1", threads: Record<string, [number, number]> = {}): void {
    ranges.set(key(here(session)), { first: from, last: to });
    for (const [id, [f, l]] of Object.entries(threads)) ranges.set(key(here(session, id)), { first: f, last: l });
    children.set(session, Object.keys(threads));
    watches.get(session)?.push(...snapshotFrames(session));
  },

  addTurn(lines = 3, session = "ses_1", thread = "main"): void {
    const w = here(session, thread);
    const r = ranges.get(key(w))!;
    r.last += 1;
    const t = turn(w, r.last, lines);
    const [it] = t.items;
    watches
      .get(session)
      ?.push(
        { kind: "turn", turn: header(t), cursor: "c" } as ViewUpdate,
        { kind: "item", item: it, cursor: "c" } as ViewUpdate,
      );
  },

  grow(n: number, lines: number, session = "ses_1", thread = "main"): void {
    watches
      .get(session)
      ?.push({ kind: "item", item: item(here(session, thread), n, lines), cursor: "c" } as ViewUpdate);
  },

  holdHistory(n: number): void {
    pageSize = n;
  },

  release(): void {
    const h0 = held;
    if (!h0) return;
    held = null;
    const r = ranges.get(key(h0.w))!;
    const to = r.first - 1;
    const from = Math.max(1, to - pageSize + 1);
    r.first = from;
    h0.resolve(page(h0.w, from, to));
  },

  show(session: string, thread = "main"): void {
    show.current(here(session, thread));
  },
};

const client = {
  session: (id: string) => ({
    id,
    watch: () => {
      const w = new Stream();
      watches.set(id, w);
      w.push(...snapshotFrames(id));
      return w;
    },
    history: (o: { threadId?: string; cursor?: string } = {}) => {
      const w = here(id, o.threadId ?? "main");
      if (o.cursor === undefined) {
        const r = ranges.get(key(w))!;
        return Promise.resolve(page(w, r.first, r.last));
      }
      harness.historyCalls += 1;
      return new Promise<TurnPage>((resolve) => {
        held = { w, resolve };
      });
    },
    send: async (m: { messageId: string; text: string }) => {
      harness.sends.push(m.text);
      return { messageId: m.messageId, sessionId: id };
    },
    stop: async () => ({}),
    compact: async () => ({}),
    answer: async () => ({}),
  }),
  agent: () => ({}),
} as unknown as PaddockClient;

function ItemView({ id }: { id: string }) {
  const it = useItem(id);
  const text = it?.message?.kind === "assistant.text" ? it.message.text : "";
  return h("p", { style: { margin: 0, whiteSpace: "pre-wrap", lineHeight: "20px" } }, text);
}

const widgetKeys = new Set(["ArrowUp", "ArrowDown", "Home", "End"]);

function Widgets({ id }: { id: string }) {
  const radios = ["a", "b"].map((v) =>
    h(
      "button",
      {
        key: v,
        role: "radio",
        id: `radio-${id}-${v}`,
        tabIndex: 0,
        onKeyDown: (e: KeyboardEvent<HTMLElement>) => {
          if (widgetKeys.has(e.key)) e.preventDefault();
        },
      },
      v,
    ),
  );
  const code = Array.from({ length: 20 }, (_, i) => `output ${i + 1}`).join("\n");
  return h(
    "div",
    null,
    h("div", { role: "radiogroup" }, radios),
    h("pre", { id: `code-${id}`, style: { height: "60px", overflowY: "auto", margin: 0, lineHeight: "20px" } }, code),
  );
}

function TurnView({ id }: { id: string }) {
  const { entries } = useTurn(id);
  return h(
    "div",
    { style: { padding: "10px 0", borderBottom: "1px solid #ccc" } },
    entries.map((e) => h(ItemView, { key: e.id, id: e.id })),
    options.widgets ? h(Widgets, { id }) : null,
  );
}

function Row({ entry }: { entry: Entry }) {
  if (entry.kind === "turn") return h("div", { "data-entry": entry.id }, h(TurnView, { id: entry.id }));
  return h("div", { "data-entry": entry.id, style: { height: "40px" } }, entry.kind);
}

function Timeline({ threadId }: { threadId: string }) {
  const scrollRef = useRef<HTMLDivElement>(null);
  const scroll = useStickToBottom(scrollRef, threadId === "main" ? undefined : { threadId });
  const { entries } = useThread(threadId);
  const button = h("button", { id: "load", ...scroll.loadMoreProps }, "Load earlier");
  const load =
    options.layout === "wrapped" ? h("div", { style: { display: "flex", justifyContent: "center" } }, button) : button;
  const rows = entries.map((e) => h(Row, { key: e.id, entry: e }));
  const inside = options.layout !== "outside";
  const viewport = h(
    "div",
    {
      id: "viewport",
      ref: scrollRef,
      "data-following": String(scroll.following),
      style: { height: "400px", overflowY: "auto", overflowAnchor: "none", border: "1px solid #000" },
      ...scroll.viewportProps,
    },
    inside ? null : load,
    h("div", { id: "content", ref: scroll.contentRef }, inside ? load : null, rows),
  );
  return h("div", null, viewport, h("button", { id: "bottom", onClick: scroll.scrollToBottom }, "Bottom"));
}

function Composer() {
  const composer = useComposer();
  const input = useComposerInput(composer);
  harness.attachments = composer.attachments.map((a) => a.name);
  return h(
    "div",
    null,
    h("textarea", { id: "input", ...input.inputProps }),
    h(
      "button",
      {
        id: "focus",
        onClick: () => {
          input.focus();
          harness.focusedInClick = document.activeElement?.id === "input";
        },
      },
      "Reply",
    ),
    h("output", { id: "attachments" }, composer.attachments.length),
  );
}

function App() {
  const [where, setWhere] = useState(here());
  show.current = setWhere;
  return h(
    PaddockProvider,
    { client },
    h(SessionScope, { sessionId: where.session }, h(Timeline, { threadId: where.thread }), h(Composer)),
  );
}

Object.assign(window, { harness });

const app = h(App);
createRoot(document.getElementById("root") as HTMLElement).render(options.strict ? h(StrictMode, null, app) : app);
