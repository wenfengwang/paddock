// SPDX-License-Identifier: Apache-2.0

import type { PaddockClient } from "@paddockai/client";
import { AgentStore } from "./agent-store";
import { Drafts } from "./drafts";
import { SessionStore } from "./session-store";
import { SessionsStore, type SessionsOptions } from "./sessions-store";
import type { SharedStore } from "./watched-store";

export class Registry {
  readonly client: PaddockClient;
  readonly #drafts: Map<string, Drafts>;
  readonly #stores = new Map<string, SharedStore>();
  readonly #retained = new Set<SessionStore>();

  constructor(client: PaddockClient, drafts: Map<string, Drafts>) {
    this.client = client;
    this.#drafts = drafts;
  }

  session(id: string): SessionStore {
    return this.#store(`session ${id}`, () => {
      const drafts = this.#drafts.get(id) ?? new Drafts();
      this.#drafts.set(id, drafts);
      return new SessionStore(id, this.client, drafts, this.#retained);
    });
  }

  sessions(agentId: string, { order = "createdAt" }: SessionsOptions): SessionsStore {
    return this.#store(`${order} ${agentId}`, () => new SessionsStore(agentId, this.client, order));
  }

  agent(id: string): AgentStore {
    return this.#store(`agent ${id}`, () => new AgentStore(id, this.client));
  }

  #store<T extends SharedStore>(key: string, make: () => T): T {
    const store = (this.#stores.get(key) as T | undefined) ?? make();
    this.#stores.set(key, store);
    return store;
  }
}
