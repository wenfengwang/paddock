// SPDX-License-Identifier: Apache-2.0

import { postMessage } from "./attachments";
import { sessionConfig, type ConfigHandle } from "./config";
import { Files, type FileContent, type FileRange, readContent } from "./files";
import { AgentRoutes, SessionRoutes } from "./gen/methods";
import { list, type List, type ListParams } from "./list";
import type { MessageOptions, RequestOptions, WriteOptions } from "./options";
import { AgentSessions, type SessionMessage } from "./sessions";
import { Terminals } from "./terminals";
import { segment, type Transport } from "./transport";
import type { Model, SendReceipt, UsageRows } from "./types";
import type { UsageQuery } from "./usage";
import type { AgentSubscription, AgentWatchOptions, SessionSubscription, WatchOptions } from "./view";
import { watchAgent, watchSession } from "./watch";

/** An agent handle with what a client token can call; the server SDK extends it. Local: it sends no request when made and holds no data of the agent. */
export class AgentHandle<A extends object = object> extends AgentRoutes<A> {
  readonly id: string;
  readonly sessions: AgentSessions<A>;
  readonly files: Files<A>;
  readonly terminals: Terminals;

  constructor(id: string, transport: Transport) {
    super(transport, `/agents/${segment("agentId", id)}`);
    this.id = id;
    this.sessions = new AgentSessions(transport, this.at("sessions"));
    this.files = new Files(transport, this.path);
    this.terminals = new Terminals(transport, this.at("terminals"));
  }

  /** The agent, then each change of it and of its agent-level facts. */
  watch(w?: AgentWatchOptions): AgentSubscription {
    return watchAgent(this.transport, this.path, w);
  }

  /** The model catalog of the agent's project: the models of the deployment's model providers and of the project's, which every harness runs. */
  models(p?: ListParams, o?: RequestOptions): List<Model> {
    return list<Model>(this.transport, this.at("models"), { ...p }, o);
  }

  /** What the agent's model calls and its sandbox used. A client token needs usage:read and may not be narrowed to a session. */
  async usage(query?: UsageQuery, o?: RequestOptions): Promise<UsageRows> {
    return await this.transport.request({ method: "GET", path: this.at("usage"), query: { ...query }, options: o });
  }
}

/** A session handle with what a client token can call; the server SDK extends it. Local: it sends no request when made and holds no data of the session. */
export class SessionHandle<A extends object = object> extends SessionRoutes<A> {
  readonly id: string;
  /** The session's own config; its writes take no resetSessions. */
  readonly config: ConfigHandle<WriteOptions & A>;

  constructor(id: string, transport: Transport) {
    super(transport, `/sessions/${segment("sessionId", id)}`);
    this.id = id;
    this.config = sessionConfig<WriteOptions & A>(transport, this.path);
  }

  /**
   * Sends a user message, the one way to send; steering is a send too. The receipt confirms only that it was taken;
   * the watch shows where it went. A message without a messageId gets one, which every retry of the call carries.
   */
  async send(message: SessionMessage, o?: MessageOptions & A): Promise<SendReceipt> {
    return await postMessage(this.transport, this.at("messages"), { message }, o);
  }

  /** Reads one attachment of one of the session's inputs; any credential that reads the session may. A file changed since the send is 409 attachment_changed. */
  async readAttachment(
    messageId: string,
    name: string,
    p: { range?: FileRange } = {},
    o?: RequestOptions,
  ): Promise<FileContent> {
    return await readContent(
      this.transport,
      this.at("messages", segment("messageId", messageId), "attachments", segment("name", name)),
      p.range,
      o,
    );
  }

  /** What the session's model calls used, which is there after the session is deleted too. A client token needs usage:read. */
  async usage(query?: UsageQuery, o?: RequestOptions): Promise<UsageRows> {
    return await this.transport.request({ method: "GET", path: this.at("usage"), query: { ...query }, options: o });
  }

  /**
   * The session's current state, then each change, continued after a disconnect from where it stopped. A text that
   * grows comes as a whole item each time.
   */
  watch(w?: WatchOptions): SessionSubscription {
    return watchSession(this.transport, this.path, w);
  }
}
