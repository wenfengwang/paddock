// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useMemo, useState } from "react";
import type {
  Agent,
  AttachmentInput,
  Attachments,
  CreateSessionRequest,
  Item,
  Marker,
  PaddockConnectionError,
  PaddockError,
  Question,
  QuestionAnswer,
  SessionQuestionAskedItem,
  Session,
  SessionLive,
  Task,
  Thread,
  TurnHead,
  UsageQuery,
  UsageRows,
} from "@paddockai/client";
import { useLatest, useOpen, usePaddock, useRegistry, useScopeId, useScopedStore, useSelect } from "./context";
import { Drafts } from "./drafts";
import { asActionError, type ActionError } from "./errors";
import { questionForm } from "./question-form";
import type { SessionsOptions } from "./sessions-store";
import type { AttachmentProblem, Connection, Entry, PendingInput } from "./types";

interface Watched {
  connection: Connection;
  retryInMs: number | null;
  /**
   * Why the last attempt to connect failed, from the first that failed until the connection is back. With connection
   * error it is final; with any other it goes on by itself. A connection that breaks and is back at once sets none.
   */
  error: ActionError | null;
  reconnect(): void;
}

interface Paged<E = ActionError> {
  loading: boolean;
  hasMore: boolean;
  loadMore(): Promise<void>;
  loadingMore: boolean;
  error: E | null;
}

const canStop = (x: Thread | Task | undefined): boolean => x?.state === "running" || x?.state === "unknown";

/** The scoped session: its subscription state, the session with its summary, and stop and compact. */
export function useSession(): Watched & {
  session: Session | null;
  /** Without a target, or with main, ends the main thread's running turn and cancels the inputs queued then; with a child thread or a task, stops only that and cancels none. */
  stop(target?: { threadId: string } | { taskId: string }): Promise<void>;
  compact(): Promise<void>;
} {
  const store = useScopedStore();
  return useSelect([store], () => ({
    connection: store.connection,
    retryInMs: store.retryInMs,
    session: store.session,
    error: store.watchError ?? store.actionError,
    reconnect: store.reconnect,
    stop: store.stop,
    compact: store.compact,
  }));
}

/**
 * The live facts the session's harness last reported (its commands, skills, model and the rest), with when the
 * daemon read them; null until the session has reported. It reads the session's store, kept current by its one watch:
 * the snapshot's facts, then each change the server pushes, also while the sandbox sleeps.
 */
export function useLive(sessionId: string): SessionLive | null {
  const store = useOpen(useRegistry().session(sessionId));
  return useSelect([store], () => store.live);
}

/** A usage read: the last answer, which stays while a new read runs, loading until the first answer, and the last error. */
export interface UsageResult {
  usage: UsageRows | null;
  loading: boolean;
  error: ActionError | null;
  refresh(): void;
}

function useUsage(read: () => Promise<UsageRows>, key: string): UsageResult {
  const [state, setState] = useState<Omit<UsageResult, "refresh">>({ usage: null, loading: true, error: null });
  const [reads, setReads] = useState(0);
  const latest = useLatest(read);
  useEffect(() => {
    let current = true;
    latest.current().then(
      (usage) => current && setState({ usage, loading: false, error: null }),
      (e: unknown) => current && setState((s) => ({ ...s, loading: false, error: asActionError(e) })),
    );
    return () => {
      current = false;
    };
  }, [key, reads]);
  const refresh = useCallback(() => setReads((n) => n + 1), []);
  return useMemo(() => ({ ...state, refresh }), [state, refresh]);
}

/**
 * What the session's model calls used (ses.usage()). It reads again each time the session's store applies the end of one
 * of its turns, so the numbers follow the conversation with no polling.
 */
export function useSessionUsage(sessionId: string, query?: UsageQuery): UsageResult {
  const client = usePaddock();
  const store = useOpen(useRegistry().session(sessionId));
  const ended = useSelect([store], () => store.endedTurns.size);
  return useUsage(() => client.session(sessionId).usage(query), JSON.stringify([sessionId, ended, query]));
}

/** What the agent's model calls and sandbox used (agt.usage()); it reads on mount, on a change of its arguments and on refresh(). */
export function useAgentUsage(agentId: string, query?: UsageQuery): UsageResult {
  const client = usePaddock();
  return useUsage(() => client.agent(agentId).usage(query), JSON.stringify([agentId, query]));
}

/** The main thread's timeline: turns, markers and the items converted from markers by position, then the queue, then the pending sends. */
export function useTimeline(): Paged & { entries: readonly Entry[] } {
  const store = useScopedStore();
  return useSelect([store, store.drafts], () => store.timeline("main"));
}

/** A turn's header and its items and markers by position; item content changes do not re-render it. */
export function useTurn(turnId: string): { turn: TurnHead | undefined; entries: readonly Entry[] } {
  const store = useScopedStore();
  return useSelect([store], () => ({ turn: store.turns.get(turnId), entries: store.turnEntries(turnId) }));
}

/** An item as the watch last pushed it; a streaming text grows about every 50 ms. */
export function useItem(itemId: string): Item | undefined {
  const store = useScopedStore();
  return useSelect([store], () => store.items.get(itemId));
}

/** A marker, as the view gives it. */
export function useMarker(markerId: string): Marker | undefined {
  const store = useScopedStore();
  return useSelect([store], () => store.markers.get(markerId));
}

/** A thread and its timeline; a child thread's timeline loads while a component uses it. */
export function useThread(
  threadId: string,
): Paged & { thread: Thread | undefined; canStop: boolean; entries: readonly Entry[] } {
  const store = useScopedStore();
  useEffect(() => store.use("turns", threadId), [store, threadId]);
  useEffect(() => store.use("thread", threadId), [store, threadId]);
  return useSelect([store, threadId === "main" ? store.drafts : null], () => {
    const thread = store.threads.get(threadId);
    const { running = false, queued = 0 } = store.session?.summary ?? {};
    const stoppable = threadId === "main" ? running || queued > 0 : canStop(thread);
    return { thread, canStop: stoppable, ...store.timeline(threadId) };
  });
}

/** A page-by-page list of the session's child threads or tasks, newest first, kept current by the session's watch. */
export interface ChildList<T> extends Paged<PaddockError | PaddockConnectionError> {
  items: readonly T[];
}

function useChildList<T extends Thread | Task>(kind: "threads" | "tasks"): ChildList<T> {
  const store = useScopedStore();
  useEffect(() => store.use(kind), [store, kind]);
  return useSelect([store], () => store.childList(kind)) as ChildList<T>;
}

/**
 * Every child thread of the session, whatever its state, newest first: the first page of ses.threads() when it
 * mounts, each later page on loadMore(), and every newer thread the watch brings.
 */
export function useThreadList(): ChildList<Thread> {
  return useChildList<Thread>("threads");
}

/**
 * Every task of the session, whatever its state, newest first: the first page of ses.tasks() when it mounts, each
 * later page on loadMore(), and every newer task the watch brings.
 */
export function useTaskList(): ChildList<Task> {
  return useChildList<Task>("tasks");
}

/** The scoped session's known child threads by position, including all open ones. Does not load history or list pages. */
export function useThreads(): readonly Thread[] {
  const store = useScopedStore();
  return useSelect([store], () => store.childThreads());
}

/** Tasks by position: the main thread's without a filter, one thread's, or all of the session's. */
export function useTasks(filter?: { threadId: string } | { allThreads: true }): readonly Task[] {
  const store = useScopedStore();
  const threadId = filter && "allThreads" in filter ? null : (filter?.threadId ?? "main");
  return useSelect([store], () => store.tasksOf(threadId));
}

/** A task and whether it can be stopped; stop it with useSession().stop({ taskId }). A task the store does not hold is read once. */
export function useTask(taskId: string): { task: Task | undefined; canStop: boolean } {
  const store = useScopedStore();
  useEffect(() => store.use("task", taskId), [store, taskId]);
  return useSelect([store], () => {
    const task = store.tasks.get(taskId);
    return { task, canStop: canStop(task) };
  });
}

/**
 * A question's facts, its draft kept at Provider level, and submit and dismiss. `toggleOption` chooses an option,
 * or clears it when it is chosen already; on a single-choice sub-question choosing one replaces the other.
 */
export function useQuestionForm(questionId: string): {
  questions: readonly Question[];
  state: SessionQuestionAskedItem["state"] | undefined;
  draft: Readonly<Record<string, QuestionAnswer>>;
  toggleOption(subQuestionId: string, optionId: string): void;
  setText(subQuestionId: string, text: string): void;
  canSubmit: boolean;
  submit(): Promise<void>;
  dismiss(): Promise<void>;
  submitting: boolean;
  error: ActionError | null;
} {
  const store = useScopedStore();
  const form = useMemo(() => questionForm(store, questionId), [store, questionId]);
  return useSelect([store, store.drafts], form);
}

/** The new conversation a composer starts on an agent: its first send creates the session with the message. */
export interface NewSession {
  agentId: string;
  /** Passed to agt.sessions.create as it is; externalId defaults to the first message's id. */
  session?: Omit<CreateSessionRequest, "message">;
  /** Called once the session exists; show it with a SessionScope and useComposer() from here on. */
  onSessionCreated(sessionId: string): void;
}

export interface Composer {
  text: string;
  setText(text: string): void;
  /** The attachments of the next send, in order; a File is given as { name, data: the File, mediaType: its type }. */
  attachments: readonly AttachmentInput[];
  addAttachments(files: ReadonlyArray<Attachments[number]>): void;
  removeAttachment(index: number): void;
  attachmentProblem: AttachmentProblem | null;
  canSend: boolean;
  /** Sends the text and attachments, with metadata when given. Stops trying after 30 seconds without confirmation. */
  send(options?: { metadata?: Record<string, unknown> }): void;
  pending: readonly PendingInput[];
  /** Tries a failed send for another 30 seconds with the same message id. */
  retry(messageId: string): void;
  /** Removes a failed send locally. It cannot recall a message the server already took. */
  discard(messageId: string): void;
  error: PaddockError | PaddockConnectionError | Error | null;
}

/**
 * The composer of the scoped session, or with newSession the composer of a new conversation on that agent, whose
 * first send creates the session. Sends are optimistic: each pending send is sending or failed until the watch shows it.
 */
export function useComposer(newSession?: NewSession): Composer {
  const registry = useRegistry();
  const scopeId = useScopeId();
  const agentId = newSession?.agentId;
  if (agentId === undefined && scopeId === null) {
    throw new Error("useComposer() must be used inside a SessionScope; give { agentId } for a new conversation");
  }
  const store = useOpen(agentId === undefined ? registry.session(scopeId as string) : null);
  const drafts = useMemo(() => store?.drafts ?? new Drafts(true), [store, agentId]);
  useEffect(() => (store ? undefined : () => drafts.stop()), [store, drafts]);
  const latest = useLatest({ registry, newSession });
  const send = useCallback(
    (options?: { metadata?: Record<string, unknown> }) => {
      const { newSession } = latest.current;
      if (!drafts.ready || store?.connection === "deleted") return;
      if (store) {
        drafts.send(options?.metadata, (message, o) =>
          latest.current.registry.client.session(store.id).send(message, o),
        );
      } else if (newSession) {
        const { agentId, session } = newSession;
        drafts.send(
          options?.metadata,
          (message, o) =>
            latest.current.registry.client
              .agent(agentId)
              .sessions.create({ ...session, externalId: session?.externalId ?? message.messageId, message }, o),
          ({ session: { id } }, entry) => {
            const created = latest.current.registry.session(id);
            if (!created.items.has(entry.messageId)) created.drafts.adopt(entry);
            latest.current.newSession?.onSessionCreated(id);
          },
        );
      }
    },
    [store, drafts, latest],
  );
  return useSelect([store, drafts], () => ({
    text: drafts.text,
    setText: drafts.setText,
    attachments: drafts.attachments,
    addAttachments: drafts.addAttachments,
    removeAttachment: drafts.removeAttachment,
    attachmentProblem: drafts.problem,
    canSend: drafts.ready && store?.connection !== "deleted",
    send,
    pending: drafts.pending,
    retry: drafts.retry,
    discard: drafts.discard,
    error: drafts.error,
  }));
}

/** An agent and its sandbox, from the agent's watch; without agentId, the scoped session's agent. */
export function useAgent(agentId?: string): Watched & { agent: Agent | null } {
  const registry = useRegistry();
  const scopeId = useScopeId();
  if (agentId === undefined && scopeId === null) {
    throw new Error("give an agentId, or use this paddock hook inside a SessionScope");
  }
  const scoped = useOpen(agentId === undefined ? registry.session(scopeId as string) : null);
  const id = useSelect([scoped], () => agentId ?? scoped?.session?.agentId);
  const store = useOpen(id === undefined ? null : registry.agent(id));
  const watched = store ?? scoped;
  const reconnect = useCallback(() => watched?.reconnect(), [watched]);
  return useSelect([watched], () => ({
    connection: watched?.connection ?? "connecting",
    retryInMs: watched?.retryInMs ?? null,
    agent: store?.agent ?? null,
    error: watched?.watchError ?? null,
    reconnect,
  }));
}

/**
 * The agent's sessions, newest first by creation or by activity, in one list kept current by the agent's session watch
 * (agt.sessions.follow()).
 */
export function useSessions(
  agentId: string,
  options: SessionsOptions = {},
): Watched & Paged & { sessions: readonly Session[] } {
  const store = useOpen(useRegistry().sessions(agentId, options));
  return useSelect([store], () => store.view);
}
