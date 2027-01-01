// SPDX-License-Identifier: Apache-2.0

import { vi, type Mock } from "vitest";
import {
  PaddockClient,
  PaddockConnectionError,
  PaddockError,
  type AgentUpdate,
  type ClientToken,
  type PaddockClientOptions,
  type Item,
  type Marker,
  type MessageItem,
  type Session,
  type SessionSnapshot,
  type SessionWatchFrameDelta,
  type SessionsUpdate,
  type Task,
  type Thread,
  type Turn,
  type TurnHead,
  type TurnPage,
  type ViewUpdate,
} from "@paddockai/client";
import { FakeServer, errorReply, takeAttachments, type Reply, type SseConnection } from "@paddockai/wire/testing";

type Frame = ViewUpdate | SessionWatchFrameDelta | AgentUpdate | SessionsUpdate;
type Fn = Mock;

export class FakeWatch {
  readonly connections: SseConnection[] = [];
  readonly #waiting: Frame[] = [];
  #refusal: Reply | null = null;

  get closed(): boolean {
    return this.connections.at(-1)?.closed ?? false;
  }

  push(...frames: Frame[]): void {
    for (const f of frames) {
      const conn = this.connections.at(-1);
      if (conn && !conn.closed) conn.frame(f as { kind: string });
      else this.#waiting.push(f);
    }
  }

  drop(): void {
    this.connections.at(-1)?.drop();
  }

  refuse(reply: Reply): void {
    this.#refusal = reply;
    this.drop();
  }

  opened(conn: SseConnection): Reply | undefined {
    if (this.#refusal) {
      const reply = this.#refusal;
      this.#refusal = null;
      return reply;
    }
    this.connections.push(conn);
    this.push(...this.#waiting.splice(0));
    return undefined;
  }
}

export interface FakeSession {
  watch: FakeWatch;
  readonly watches: SseConnection[];
  send: Fn;
  stop: Fn;
  compact: Fn;
  answer: Fn;
  history: Fn;
  getThread: Fn;
  getTask: Fn;
  threads: Fn;
  tasks: Fn;
}

export interface FakeAgent {
  watch: FakeWatch;
  readonly watches: SseConnection[];
  create: Fn;
}

async function reply(call: () => unknown): Promise<Reply> {
  try {
    return { body: (await call()) ?? {} };
  } catch (e) {
    if (PaddockError.is(e))
      return errorReply(e.status, e.code, { reason: e.reason, retryable: e.retryable, message: e.message });
    if (PaddockConnectionError.is(e)) return { network: true };
    throw e;
  }
}

export class FakeClient {
  readonly server = new FakeServer();
  readonly sessions = new Map<string, FakeSession>();
  readonly agents = new Map<string, FakeAgent>();
  readonly sessionsWatch = new FakeWatch();
  /** The agent's sessions, newest first, with which a watch of them begins. */
  agentSessions: Session[] = [];
  readonly token = vi.fn(
    async () => ({ token: "ct_test", expiresAt: "2999-01-01T00:00:00Z" }) as unknown as ClientToken,
  );

  constructor() {
    const s = this.server;
    s.sse("/sessions/{sessionId}/watch", (conn) => this.ses(conn.params.sessionId!).watch.opened(conn));
    s.sse("/agents/{agentId}/watch", (conn) => this.agt(conn.params.agentId!).watch.opened(conn));
    s.sse("/agents/{agentId}/sessions/watch", (conn) => {
      const { since, limit } = conn.request.query;
      if (since) conn.frame({ kind: "synced", cursor: since });
      else {
        for (const session of this.agentSessions.slice(0, Number(limit)))
          conn.frame({ kind: "session", session, cursor: "p0" } as SessionsUpdate & { kind: string });
        const hasMore = this.agentSessions.length > Number(limit);
        conn.frame({ kind: "synced", cursor: "p1", hasMore } as SessionsUpdate & { kind: string });
      }
      return this.sessionsWatch.opened(conn);
    });
    const filesOf = takeAttachments(s);
    const withFiles = (body: unknown) => {
      const { message, ...rest } = body as { message: { attachments?: unknown } };
      return { ...rest, message: { ...message, ...(message.attachments ? { attachments: filesOf(message) } : {}) } };
    };
    s.on("POST", "/sessions/{sessionId}/messages", (req, p) =>
      reply(() => this.ses(p.sessionId!).send(withFiles(req.body).message)),
    );
    s.on("POST", "/sessions/{sessionId}/stop", (req, p) => reply(() => this.ses(p.sessionId!).stop(req.body)));
    s.on("POST", "/sessions/{sessionId}/compact", (req, p) => reply(() => this.ses(p.sessionId!).compact(req.body)));
    s.on("POST", "/sessions/{sessionId}/questions/{questionId}/answer", (req, p) =>
      reply(() => this.ses(p.sessionId!).answer(p.questionId, req.body)),
    );
    s.on("GET", "/sessions/{sessionId}/history", (req, p) => reply(() => this.ses(p.sessionId!).history(req.query)));
    s.on("GET", "/sessions/{sessionId}/threads/{threadId}", (_req, p) =>
      reply(() => this.ses(p.sessionId!).getThread(p.threadId)),
    );
    s.on("GET", "/sessions/{sessionId}/tasks/{taskId}", (_req, p) =>
      reply(() => this.ses(p.sessionId!).getTask(p.taskId)),
    );
    s.on("GET", "/sessions/{sessionId}/threads", (req, p) => reply(() => this.ses(p.sessionId!).threads(req.query)));
    s.on("GET", "/sessions/{sessionId}/tasks", (req, p) => reply(() => this.ses(p.sessionId!).tasks(req.query)));
    s.on("POST", "/agents/{agentId}/sessions", (req, p) =>
      reply(() => this.agt(p.agentId!).create(withFiles(req.body))),
    );
  }

  ses(id: string): FakeSession {
    let s = this.sessions.get(id);
    if (s === undefined) {
      const watch = new FakeWatch();
      s = {
        watch,
        watches: watch.connections,
        send: vi.fn(async (m: { messageId: string }) => ({ messageId: m.messageId, sessionId: id })),
        stop: vi.fn(async () => ({ messageId: "msg_stop", sessionId: id })),
        compact: vi.fn(async () => ({ messageId: "msg_compact", sessionId: id })),
        answer: vi.fn(async (_questionId: string, req: { messageId: string }) => ({
          messageId: req.messageId,
          sessionId: id,
        })),
        history: vi.fn(async (): Promise<TurnPage> => ({
          turns: [],
          items: [],
          markers: [],
          threads: [],
          tasks: [],
          nextCursor: null,
        })),
        getThread: vi.fn(async (threadId: string) => thread(threadId)),
        getTask: vi.fn(async (taskId: string) => task(taskId, "0000")),
        threads: vi.fn(async () => ({ data: [], nextCursor: null })),
        tasks: vi.fn(async () => ({ data: [], nextCursor: null })),
      };
      this.sessions.set(id, s);
    }
    return s;
  }

  agt(id: string): FakeAgent {
    let a = this.agents.get(id);
    if (!a) {
      const watch = new FakeWatch();
      a = {
        watch,
        watches: watch.connections,
        create: vi.fn(),
      };
      this.agents.set(id, a);
    }
    return a;
  }

  watch(id: string): FakeWatch {
    return this.ses(id).watch;
  }

  agentWatch(id: string): FakeWatch {
    return this.agt(id).watch;
  }

  asClient(options: Partial<PaddockClientOptions> = {}): PaddockClient {
    return new PaddockClient({
      token: this.token,
      baseUrl: this.server.baseUrl,
      fetch: this.server.fetch,
      maxRetries: 0,
      timeoutMs: 3_600_000,
      ...options,
    });
  }
}

const stamp = { occurredAt: "2026-01-01T00:00:00Z", recordedAt: "2026-01-01T00:00:00Z" };

export function summary(o: Partial<Session["summary"]> = {}): Session["summary"] {
  return {
    running: false,
    lastTurn: null,
    queued: 0,
    pendingQuestions: [],
    background: [],
    lastActivityAt: "2026-01-01T00:00:00Z",
    turns: 0,
    turnsDurationMs: 0,
    ...o,
  };
}

export function session(id: string, o: Partial<Session> = {}): Session {
  return {
    id,
    agentId: "agt_1",
    externalId: null,
    harness: "claude-code",
    cwd: null,
    metadata: {},
    config: {} as Session["config"],
    createdAt: "2026-01-01T00:00:00Z",
    deleted: false,
    summary: summary(),
    ...o,
  };
}

export function thread(id: string, o: Partial<Thread> = {}): Thread {
  return {
    id,
    generation: 1,
    kind: id === "main" ? "main" : "subagent",
    parentThreadId: id === "main" ? null : "main",
    spawnedBy: null,
    agentType: null,
    description: null,
    prompt: null,
    background: null,
    harnessSessionId: null,
    state: "idle",
    reason: null,
    startedAt: null,
    endedAt: null,
    openTurnId: null,
    model: null,
    usage: null,
    totalTokens: null,
    phases: null,
    phase: null,
    result: null,
    error: null,
    plan: null,
    position: "0000",
    ...o,
  } as Thread;
}

export function turn(id: string, position: string, o: Partial<Turn> = {}): Turn {
  return {
    id,
    threadId: "main",
    generation: 1,
    index: 0,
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
    position,
    modelMessageStops: {},
    items: [],
    ...o,
  } as Turn;
}

export function header(t: Turn): TurnHead {
  const h: Partial<Turn> = { ...t };
  delete h.items;
  return h as TurnHead;
}

export function text(id: string, turnId: string, position: string, body: string, state = "complete"): Item {
  return {
    id,
    threadId: "main",
    turnId,
    at: stamp,
    position,
    state,
    message: { id, kind: "assistant.text", text: body, phase: null, replyTo: null, metadata: {} },
  } as unknown as Item;
}

export function input(id: string, turnId: string | null, position: string, state = "accepted"): MessageItem {
  return {
    id,
    threadId: "main",
    turnId,
    at: stamp,
    position,
    state,
    message: { id, kind: "user.text", text: `text of ${id}`, replyTo: null, metadata: {} },
    actor: { kind: "user", id: "u" },
  } as unknown as MessageItem;
}

export function marker(id: string, type: string, position: string, turnId: string | null, data: unknown = {}): Marker {
  return { id, turnId, at: stamp, position, type, data } as unknown as Marker;
}

export function task(id: string, position: string, o: Partial<Task> = {}): Task {
  return {
    id,
    threadId: "main",
    startedBy: null,
    kind: "shell",
    command: "sleep 1",
    description: null,
    state: "running",
    reason: null,
    exitCode: null,
    output: null,
    startedAt: stamp,
    endedAt: null,
    position,
    ...o,
  } as Task;
}

export function snapshot(id: string, o: Partial<SessionSnapshot> = {}): ViewUpdate {
  const s: SessionSnapshot = {
    ...session(id),
    threads: [thread("main")],
    turns: [],
    nextCursor: null,
    tasks: [],
    queue: [],
    items: [],
    markers: [],
    cursor: "c0",
    live: null,
    ...o,
  } as SessionSnapshot;
  return { kind: "snapshot", session: s, cursor: "c0" };
}

export const synced: ViewUpdate = { kind: "synced", cursor: "c1" };
