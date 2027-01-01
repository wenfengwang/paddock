// SPDX-License-Identifier: Apache-2.0

import type { ConnectionUpdate, PaddockClient } from "@paddockai/client";
import { Emitter, type Timer } from "./emitter";
import { asActionError, type ActionError } from "./errors";
import type { Connection } from "./types";

type Lifecycle = { kind: "synced" } | ConnectionUpdate | { kind: "end"; reason: string };

interface Watch<U> extends AsyncIterable<U> {
  readonly cursor: string | null;
  readonly cursorRefused?: boolean;
  close(): void;
  reconnect(): void;
}

export const closeDelayMs = 1000;

export abstract class SharedStore extends Emitter {
  readonly id: string;
  connection: Connection = "connecting";
  retryInMs: number | null = null;
  watchError: ActionError | null = null;
  protected readonly client: PaddockClient;
  #users = 0;
  #closing: Timer;

  constructor(id: string, client: PaddockClient) {
    super();
    this.id = id;
    this.client = client;
  }

  protected abstract open(): void;
  protected abstract close(): void;

  acquire(): () => void {
    this.#users++;
    clearTimeout(this.#closing);
    this.open();
    return () => {
      if (--this.#users === 0) this.#closing = setTimeout(() => this.close(), closeDelayMs);
    };
  }
}

export abstract class WatchedStore<U extends { kind: string }> extends SharedStore {
  protected snapshotted = false;
  protected generation = 0;
  protected triedAt = 0;
  #catchingUp = false;
  #sub: Watch<U> | null = null;
  #from: { since?: string } = {};
  #timer: Timer;
  #held: U[] = [];

  protected abstract watch(from: { since?: string }): Watch<U>;
  protected abstract apply(update: U): void;
  protected abstract reset(): void;
  protected keep(): boolean {
    return false;
  }

  readonly reconnect = (): void => {
    if (this.connection !== "error") return this.#sub?.reconnect();
    this.connection = "connecting";
    this.open();
    this.flush();
  };

  protected snapshot(): void {
    this.generation++;
    this.snapshotted = true;
    this.#catchingUp = true;
    this.#held = [];
  }

  protected changed(): void {
    this.#timer ??= setTimeout(() => this.#tell(), 0);
  }

  protected flush(): void {
    for (const update of this.#held.splice(0)) this.apply(update);
    this.#tell();
  }

  #tell(): void {
    clearTimeout(this.#timer);
    this.#timer = undefined;
    this.emit();
  }

  protected open(): void {
    if (this.#sub || this.connection === "error" || this.connection === "deleted") return;
    const sub = this.watch(this.#from);
    const resumed = this.#from.since !== undefined;
    this.#from = {};
    this.#sub = sub;
    this.watchError = null;
    this.#catchingUp = resumed;
    this.connection = resumed ? "reconnecting" : "connecting";
    void this.#follow(sub, resumed);
  }

  async #follow(sub: Watch<U>, resumed: boolean): Promise<void> {
    try {
      for await (const update of sub) {
        if (this.#sub !== sub) return;
        this.#dispatch(update);
      }
    } catch (e) {
      if (this.#sub !== sub) return;
      if (!resumed || !sub.cursorRefused) return this.#end("error", asActionError(e));
      this.#sub = null;
      this.discard();
      this.open();
    }
  }

  #dispatch(update: U): void {
    const u = update as unknown as Lifecycle;
    if (u.kind === "synced") {
      this.connection = "live";
      this.retryInMs = null;
      this.#catchingUp = false;
      this.flush();
    } else if (u.kind === "connection") {
      this.watchError = u.error;
      if (u.state === "open") this.#catchingUp = true;
      else this.triedAt = Date.now();
      if (u.state !== "reconnecting") return;
      if (this.snapshotted) this.connection = "reconnecting";
      this.retryInMs = u.retryInMs;
      this.flush();
    } else if (u.kind === "end") {
      if (u.reason === "deleted") this.#end("deleted", null);
    } else if (this.#catchingUp && update.kind !== "snapshot") this.#held.push(update);
    else this.apply(update);
  }

  #end(connection: "deleted" | "error", error: ActionError | null): void {
    this.connection = connection;
    this.watchError = error;
    this.retryInMs = null;
    this.#catchingUp = false;
    this.#sub = null;
    this.flush();
  }

  protected close(): void {
    if (this.connection === "deleted") return;
    const cursor = this.#sub?.cursor;
    this.#sub?.close();
    this.#sub = null;
    this.retryInMs = null;
    this.watchError = null;
    this.#catchingUp = false;
    this.flush();
    if (this.snapshotted && cursor && this.connection !== "error" && this.keep()) this.#from = { since: cursor };
    else this.discard();
  }

  discard(): void {
    if (this.#sub || this.connection === "deleted") return;
    this.#from = {};
    this.generation++;
    this.snapshotted = false;
    this.#catchingUp = false;
    this.connection = "connecting";
    this.reset();
    this.emit();
  }
}
