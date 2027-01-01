// SPDX-License-Identifier: Apache-2.0

/** An abort controller that aborts with its parent too. AbortSignal.any does the same, but Hermes does not have it. */
export class Scope {
  readonly #controller = new AbortController();
  /** Lets go of the parent, whose signal may live much longer. */
  readonly end: () => void;

  constructor(parent?: AbortSignal) {
    const follow = () => this.abort(parent?.reason);
    this.end = () => parent?.removeEventListener("abort", follow);
    if (parent?.aborted) follow();
    else parent?.addEventListener("abort", follow, { once: true });
  }

  get signal(): AbortSignal {
    return this.#controller.signal;
  }

  abort(reason?: unknown): void {
    this.end();
    this.#controller.abort(reason);
  }
}
