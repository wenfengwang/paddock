// SPDX-License-Identifier: Apache-2.0

import type { ConnectionUpdate, PaddockClient, SessionList, SessionOrder, SessionsFollow } from "@paddockai/client";
import { asActionError, type ActionError } from "./errors";
import type { Connection } from "./types";
import { SharedStore } from "./watched-store";

export interface SessionsOptions {
  order?: SessionOrder;
}

const pageSize = 50;
const none: SessionList = { kind: "list", sessions: [], hasMore: false };

export class SessionsStore extends SharedStore {
  readonly #order: SessionOrder;
  #follow: SessionsFollow | null = null;
  #list = none;
  #reading: "loading" | "loadingMore" | null = "loading";
  #waiting: (() => void)[] = [];

  constructor(agentId: string, client: PaddockClient, order: SessionOrder) {
    super(agentId, client);
    this.#order = order;
  }

  get view() {
    const { connection, retryInMs, watchError: error, reconnect } = this;
    const { sessions, hasMore } = this.#list;
    const loading = this.#reading === "loading";
    const loadingMore = this.#reading === "loadingMore";
    const loadMore = this.#loadMore;
    return { connection, retryInMs, error, reconnect, sessions, hasMore, loading, loadingMore, loadMore };
  }

  readonly #loadMore = (): Promise<void> =>
    new Promise((resolve) => {
      const open = this.#follow !== null || this.connection === "error";
      if (!open || !(this.#list.hasMore || this.#reading === "loading")) return resolve();
      if (this.#waiting.push(resolve) > 1) return;
      const first = this.#list === none;
      void this.#read(first ? "loading" : "loadingMore", (first ? pageSize : this.#list.sessions.length) + pageSize);
    });

  readonly reconnect = (): void => {
    if (this.#follow) this.#follow.reconnect();
    else if (this.connection === "error") void this.#read("loading", Math.max(pageSize, this.#list.sessions.length));
  };

  protected open(): void {
    if (!this.#follow && this.connection !== "error") void this.#read("loading", pageSize);
  }

  protected close(): void {
    if (this.connection === "deleted") return;
    this.#follow?.close();
    this.#follow = null;
    this.#show(none, "connecting");
  }

  /** Follows the newest sessions in place of the ones followed so far, which stay on the screen until these are there. */
  async #read(reading: "loading" | "loadingMore", limit: number): Promise<void> {
    this.#follow?.close();
    this.#follow = null;
    let follow: SessionsFollow | null = null;
    try {
      follow = this.client.agent(this.id).sessions.follow({ order: this.#order, limit });
      this.#follow = follow;
      this.#reading = reading;
      if (this.connection === "error") this.connection = "connecting";
      this.retryInMs = null;
      this.watchError = null;
      this.emit();
      for await (const update of follow) {
        if (this.#follow !== follow) return;
        if (update.kind === "list") this.#show(update, "live");
        else if (update.kind === "end") this.#show({ ...this.#list, hasMore: false }, "deleted");
        else this.#note(update);
      }
    } catch (e) {
      if (this.#follow !== follow) return;
      this.#follow = null;
      this.#show(this.#list, "error", asActionError(e));
    }
  }

  #note({ state, retryInMs, error }: ConnectionUpdate): void {
    const shown = this.#list !== none;
    if (state === "connecting" || (state === "open" && !shown)) return;
    if (shown) this.connection = state === "open" ? "live" : state;
    this.retryInMs = retryInMs;
    this.watchError = error;
    this.emit();
  }

  #show(list: SessionList, connection: Connection, error: ActionError | null = null): void {
    this.#list = list;
    this.#reading = connection === "connecting" ? "loading" : null;
    this.connection = connection;
    this.retryInMs = null;
    this.watchError = error;
    this.emit();
    for (const resolve of this.#waiting.splice(0)) resolve();
  }
}
