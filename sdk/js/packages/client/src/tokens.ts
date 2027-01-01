// SPDX-License-Identifier: Apache-2.0

import type { ClientToken, TokenScope } from "@paddockai/wire";

const maxRefreshMarginMs = 60_000;

interface Entry {
  token: ClientToken | null;
  refreshAt: number;
  pending: Promise<ClientToken> | null;
}

function key(scope: TokenScope): string {
  if ("sessionId" in scope) return `session:${scope.sessionId}`;
  return `agents:${[...scope.agentIds].sort().join(",")}`;
}

function refreshAt(token: ClientToken): number {
  const now = Date.now();
  const expiresAt = Date.parse(token.expiresAt);
  return expiresAt - Math.min(maxRefreshMarginMs, Math.max(0, expiresAt - now) / 4);
}

export class TokenCache {
  readonly #fetch: (scope: TokenScope) => Promise<ClientToken>;
  readonly #entries = new Map<string, Entry>();

  constructor(fetch: (scope: TokenScope) => Promise<ClientToken>) {
    this.#fetch = fetch;
  }

  get(scope: TokenScope): Promise<ClientToken> {
    const k = key(scope);
    let entry = this.#entries.get(k);
    if (!entry) {
      entry = { token: null, refreshAt: 0, pending: null };
      this.#entries.set(k, entry);
    }
    if (entry.token && Date.now() < entry.refreshAt) return Promise.resolve(entry.token);
    if (entry.pending) return entry.pending;
    const e = entry;
    const pending = (async () => this.#fetch({ ...scope }))().then(
      (token) => {
        if (e.pending === pending) {
          e.pending = null;
          e.token = token;
          e.refreshAt = refreshAt(token);
        }
        return token;
      },
      (err: unknown) => {
        if (e.pending === pending) e.pending = null;
        throw err;
      },
    );
    e.pending = pending;
    e.token = null;
    return pending;
  }

  drop(scope: TokenScope, stale: string): void {
    const entry = this.#entries.get(key(scope));
    if (!entry) return;
    if (entry.token?.token !== stale) return;
    entry.token = null;
  }
}
