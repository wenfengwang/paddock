// SPDX-License-Identifier: Apache-2.0

import {
  AgentHandle,
  SessionHandle,
  Transport,
  apiBase,
  inputError,
  type ClientToken,
  type TokenScope,
  type TransportConfig,
  type WebSocketConstructor,
} from "@paddockai/wire";
import { TokenCache } from "./tokens";

declare const __PADDOCK_VERSION__: string;

/** Options of the client SDK. */
export interface PaddockClientOptions {
  /**
   * Gets a client token for a scope from the app's backend, which decides its grants. The SDK asks for the scope of
   * each call: client.session(id)'s calls have { sessionId }; client.agent(id)'s calls and its session handles have
   * { agentIds: [id] }. The SDK keeps one token per scope, fetches it once for concurrent calls, and fetches a new one
   * before its expiresAt, by a quarter of its lifetime and at most 60 seconds, and after a 401 from the API. Calls
   * throw the callback's error as it is. To end a watch, throw a PaddockError with retryable: false, including on
   * refresh. A watch retries other callback errors with backoff.
   */
  token: (scope: TokenScope) => Promise<ClientToken>;
  /** The API's origin, such as https://api.paddockai.dev, without /v1; the SDK adds the API version. */
  baseUrl: string;
  /** Retries of a retryable error, a connection error or a timed-out attempt; default 2. */
  maxRetries?: number;
  /** The timeout of each attempt; default 60 seconds. */
  timeoutMs?: number;
  /** A fetch to use instead of the global one. */
  fetch?: typeof fetch;
  /** A WebSocket constructor to use instead of the global one. */
  WebSocket?: WebSocketConstructor;
}

/**
 * The client SDK, for a browser or an app: the subset of the server SDK's tree a client token can call, on agents and
 * sessions. One client serves any number of agents and sessions.
 */
export class PaddockClient {
  readonly #options: PaddockClientOptions;
  readonly #tokens: TokenCache;

  constructor(options: PaddockClientOptions) {
    if (!options.baseUrl) throw inputError("baseUrl", "PaddockClient needs baseUrl, the API's origin");
    apiBase(options.baseUrl);
    this.#options = options;
    this.#tokens = new TokenCache(options.token);
  }

  #scoped(scope: TokenScope): Transport {
    const o = this.#options;
    const config: TransportConfig = {
      client: `js-client/${__PADDOCK_VERSION__}`,
      credential: async () => (await this.#tokens.get(scope)).token,
      renew: (stale) => this.#tokens.drop(scope, stale),
      baseUrl: o.baseUrl,
      maxRetries: o.maxRetries,
      timeoutMs: o.timeoutMs,
      fetch: o.fetch,
      WebSocket: o.WebSocket,
    };
    return new Transport(config);
  }

  /** A handle on an agent; making one sends no request and gets no token. */
  agent(agentId: string): ClientAgentHandle {
    return new ClientAgentHandle(agentId, this.#scoped({ agentIds: [agentId] }));
  }

  /** A handle on a session whose calls take a token narrowed to it; making one sends no request and gets no token. */
  session(sessionId: string): SessionHandle {
    return new SessionHandle(sessionId, this.#scoped({ sessionId }));
  }
}

/** An agent handle of the client, whose session handles reuse the agent's token. */
export class ClientAgentHandle extends AgentHandle {
  /** A handle on a session of the agent whose calls take the agent's token; making one sends no request. */
  session(sessionId: string): SessionHandle {
    return new SessionHandle(sessionId, this.transport);
  }
}
