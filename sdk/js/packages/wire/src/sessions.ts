// SPDX-License-Identifier: Apache-2.0

import { postMessage, type Attachments } from "./attachments";
import { AgentSessionsRoutes } from "./gen/methods";
import type { MessageOptions, WriteOptions } from "./options";
import { followSessions, type SessionsFollow } from "./session-list";
import type { CreateSessionResult, LayerConfigInput } from "./types";
import type { SessionsSubscription, SessionsWatchOptions } from "./view";
import { watchSessions } from "./watch";

/** A user message: the one shape of send's message and of a session's create's first message. */
export interface SessionMessage {
  /** msg_ and a ULID; minted once per call when left out, so every retry of the call sends the same message. */
  messageId?: string;
  text: string;
  metadata?: Record<string, unknown>;
  /** Files sent with the message, written to /home/user/workspace/.paddock/attachments/<messageId>/ before it is queued. */
  attachments?: Attachments;
}

/** A session's create: every field optional, but a session of a bare agent names its harness. */
export interface CreateSessionRequest {
  /** The app's own id of the session, unique among the agent's live sessions; one a live session has returns that session, created false. */
  externalId?: string;
  harness?: string;
  cwd?: string;
  systemPrompt?: string;
  config?: LayerConfigInput;
  metadata?: Record<string, unknown>;
  /** The first message; with an externalId a live session has, it is sent to that session. */
  message?: SessionMessage;
}

/** The sessions of an agent: create, list, watch and follow; every operation on a known session is on its handle. */
export class AgentSessions<A extends object = object> extends AgentSessionsRoutes<A> {
  /**
   * Creates a session with its first message, which gets a messageId minted once per call when it has none. It is a
   * message write: a retry from another process passes the same messageId, and the outcome is one session and one message.
   */
  create(req: CreateSessionRequest & { message: SessionMessage }, o?: MessageOptions & A): Promise<CreateSessionResult>;
  /**
   * Creates a session without a message. A retry from another process passes the same idempotencyKey, or the same
   * externalId, and the outcome is one session.
   */
  create(req?: Omit<CreateSessionRequest, "message">, o?: WriteOptions & A): Promise<CreateSessionResult>;
  async create(req: CreateSessionRequest = {}, o?: MessageOptions & WriteOptions & A): Promise<CreateSessionResult> {
    const { message } = req;
    if (message) return await postMessage(this.transport, this.path, { ...req, message }, o);
    return await this.transport.request({ method: "POST", path: this.path, json: req, options: o });
  }

  /**
   * The sessions that the agent has, each a session update, then synced; then each one created or changed (a session
   * update) or deleted (a sessionDeleted update). A watch cut before its first synced begins again: a reader that
   * collects the sessions drops what it had when connection says reconnecting.
   */
  watch(w: SessionsWatchOptions = {}): SessionsSubscription {
    return watchSessions(this.transport, this.path, w);
  }

  /**
   * The agent's newest sessions, 50 or limit of them, as one list update, and the whole list again after each change: a
   * session that changed is in it once, as it is now, and a new one joins it. For older sessions than these, follow again
   * with a larger limit.
   */
  follow(options: Omit<SessionsWatchOptions, "since"> = {}): SessionsFollow {
    return followSessions(this.transport, this.path, options);
  }
}
