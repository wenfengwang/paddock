// SPDX-License-Identifier: Apache-2.0

import {
  type AuthorOption,
  SessionHandle as ClientSessionHandle,
  Transport,
  inputError,
  segment,
  type Credential,
  type ProjectUsageQuery,
  type RequestOptions,
  type UsageRows,
  type WebSocketConstructor,
} from "@paddockai/wire";
import {
  ModelProviders,
  Models,
  ProjectAgents,
  ProjectRoutes,
  ProjectSessions,
  Projects,
  SandboxProviders,
  Tokens,
} from "@paddockai/wire/server";
import { AgentHandle } from "./agents";
import { env } from "./credentials";
import { Events, type SessionEvents } from "./events";
import { Templates } from "./templates";

declare const __PADDOCK_VERSION__: string;

/** Options of the server SDK. */
export interface PaddockOptions {
  /**
   * The deployment credential, or a function that returns the current one, read on every attempt of every request
   * and on every stream connection, so a replaced credential applies at once. Default PADDOCK_CREDENTIAL; with none,
   * requests carry no Authorization and are refused with 401.
   */
  credential?: string | (() => string | Promise<string>);
  /**
   * Called with the refused credential when a request or a stream connection that sent one gets 401, once per request
   * and per connection. When it settles, the credential is read again and the call retried once; a second 401 is
   * thrown. Concurrent calls may pass the same stale credential: compare it with the current one, refresh one at a
   * time, and throw when the person can no longer be authorized. A request throws what it throws; a stream reconnects
   * after a backoff, and its next 401 ends it.
   */
  renew?: (stale: string) => void | Promise<void>;
  /** The API's origin, such as https://api.paddockai.dev, without /v1; the SDK adds the API version. Default PADDOCK_BASE_URL; the constructor throws when neither is set. */
  baseUrl?: string;
  /** Retries of a retryable error, a connection error or a timed-out attempt; default 2. */
  maxRetries?: number;
  /** The timeout of each attempt; default 60 seconds. */
  timeoutMs?: number;
  /** A fetch to use instead of the global one. */
  fetch?: typeof fetch;
  /** A WebSocket constructor to use instead of the global one. */
  WebSocket?: WebSocketConstructor;
}

function readCredential(given: PaddockOptions["credential"]): Credential {
  if (typeof given === "function") return given;
  const value = given || env("PADDOCK_CREDENTIAL") || "";
  return () => value;
}

/** A project handle: local, it sends no request when made and holds no data of the project. */
export class ProjectHandle extends ProjectRoutes {
  readonly id: string;
  readonly templates: Templates;
  readonly models: Models;
  readonly modelProviders: ModelProviders;
  readonly sandboxProviders: SandboxProviders;
  readonly agents: ProjectAgents;
  /** The project's sessions across its agents, as one list. */
  readonly sessions: ProjectSessions;
  /** The project's client tokens. */
  readonly tokens: Tokens;

  constructor(id: string, transport: Transport) {
    super(transport, `/projects/${segment("projectId", id)}`);
    this.id = id;
    this.templates = new Templates(transport, this.at("templates"));
    this.models = new Models(transport, this.at("models"));
    this.modelProviders = new ModelProviders(transport, this.at("model-providers"));
    this.sandboxProviders = new SandboxProviders(transport, this.at("sandbox-providers"));
    this.agents = new ProjectAgents(transport, this.at("agents"));
    this.sessions = new ProjectSessions(transport, this.at("sessions"));
    this.tokens = new Tokens(transport, this.at("tokens"));
  }

  /** What the project's agents used, deleted ones included. */
  async usage({ agents, ...query }: ProjectUsageQuery = {}, o?: RequestOptions): Promise<UsageRows> {
    if (agents?.length === 0) {
      throw inputError("agents", "name at least one agent, or leave agents out for every agent of the project");
    }
    return await this.transport.request({
      method: "GET",
      path: this.at("usage"),
      query: { ...query, agent: agents },
      options: o,
    });
  }
}

/** A session handle of the server SDK: local, it sends no request when made and holds no data of the session. */
export class SessionHandle extends ClientSessionHandle<AuthorOption> {
  /** The session's raw events: the agent's log with the session filter set. */
  readonly events: SessionEvents;

  constructor(id: string, transport: Transport) {
    super(id, transport);
    this.events = new Events(transport, this.path);
  }
}

/**
 * The server SDK, for a backend that holds the deployment credential. It follows the resource tree: what lives in a
 * project is reached from project(id), what lives in an agent from agent(id), what lives in a session from session(id).
 */
export class Paddock {
  readonly projects: Projects;
  readonly #transport: Transport;

  constructor(options: PaddockOptions = {}) {
    const baseUrl = options.baseUrl || env("PADDOCK_BASE_URL");
    if (!baseUrl) throw inputError("baseUrl", "Paddock needs a base URL: pass baseUrl or set PADDOCK_BASE_URL");
    this.#transport = new Transport({
      client: `js-server/${__PADDOCK_VERSION__}`,
      credential: readCredential(options.credential),
      renew: options.renew,
      baseUrl,
      maxRetries: options.maxRetries,
      timeoutMs: options.timeoutMs,
      fetch: options.fetch,
      WebSocket: options.WebSocket,
    });
    this.projects = new Projects(this.#transport, "/projects");
  }

  /** A handle on a project; making one sends no request. */
  project(projectId: string): ProjectHandle {
    return new ProjectHandle(projectId, this.#transport);
  }

  /** A handle on an agent, by its id alone; making one sends no request. */
  agent(agentId: string): AgentHandle {
    return new AgentHandle(agentId, this.#transport);
  }

  /** A handle on a session, by its id alone; making one sends no request. */
  session(sessionId: string): SessionHandle {
    return new SessionHandle(sessionId, this.#transport);
  }
}
