// SPDX-License-Identifier: Apache-2.0

import type { RequestOptions } from "./options";
import type { QueryValue, Transport } from "./transport";
import type { Cursor } from "./types";

/** Where a list starts. */
export interface ListParams {
  /** Items per page: default 50, at most 200. */
  limit?: number;
  /** The nextCursor of a page of the same list. */
  cursor?: Cursor;
}

/** One page of a list; nextCursor is null on the last. */
export interface Page<T> {
  data: T[];
  nextCursor: Cursor | null;
}

/**
 * A list. Awaited, it is its first page; iterated with for await, every item of every page; pages() iterates page by
 * page; all() reads every page and returns every item in one array. The first page is read once, when it is first
 * needed, and shared by all four.
 */
export class List<T, P extends { nextCursor: Cursor | null } = Page<T>> implements PromiseLike<P>, AsyncIterable<T> {
  #first: Promise<P> | undefined;
  readonly #read: (cursor: Cursor | undefined) => Promise<P>;
  readonly #cursor: Cursor | undefined;
  readonly #items: (page: P) => T[];

  constructor(read: (cursor: Cursor | undefined) => Promise<P>, cursor: Cursor | undefined, items: (page: P) => T[]) {
    this.#read = read;
    this.#cursor = cursor;
    this.#items = items;
  }

  #firstPage(): Promise<P> {
    this.#first ??= this.#read(this.#cursor);
    return this.#first;
  }

  then<R1 = P, R2 = never>(
    onfulfilled?: ((value: P) => R1 | PromiseLike<R1>) | null,
    onrejected?: ((reason: unknown) => R2 | PromiseLike<R2>) | null,
  ): Promise<R1 | R2> {
    return this.#firstPage().then(onfulfilled, onrejected);
  }

  async *pages(): AsyncIterable<P> {
    let page = await this.#firstPage();
    for (;;) {
      yield page;
      if (page.nextCursor === null) return;
      page = await this.#read(page.nextCursor);
    }
  }

  async all(): Promise<T[]> {
    const items: T[] = [];
    for await (const page of this.pages()) items.push(...this.#items(page));
    return items;
  }

  async *[Symbol.asyncIterator](): AsyncIterator<T> {
    for await (const page of this.pages()) yield* this.#items(page);
  }
}

export function list<T, P extends { nextCursor: Cursor | null } = Page<T>>(
  t: Transport,
  path: string,
  { cursor, ...query }: ListParams & Record<string, QueryValue> = {},
  options?: RequestOptions,
  { start = {}, items = "data" }: { start?: Record<string, QueryValue>; items?: string } = {},
): List<T, P> {
  return new List<T, P>(
    (next) =>
      t.request<P>({
        method: "GET",
        path,
        query: next === cursor ? { ...query, ...start, cursor } : { ...query, cursor: next },
        options,
      }),
    cursor,
    (page) => (page as unknown as Record<string, T[]>)[items] as T[],
  );
}
