// SPDX-License-Identifier: Apache-2.0

import type { Entry } from "./types";

export interface Placed {
  position: string | null;
}

interface Row extends Placed {
  entry: Entry;
  place: string;
}

export function byPosition(a: Placed, b: Placed): number {
  if (a.position === b.position) return 0;
  if (a.position === null) return 1;
  if (b.position === null) return -1;
  return a.position < b.position ? -1 : 1;
}

export function inWindow(start: string | null, { position }: Placed): boolean {
  return start === null || (position !== null && position >= start);
}

export class Rows {
  changes = 0;
  readonly #rows = new Map<string, Row>();
  readonly #places = new Map<string, Row[]>();

  put(kind: Entry["kind"], id: string, position: string | null, place: string): void {
    const was = this.#rows.get(id);
    if (was?.place === place && was.position === position) return;
    if (was) this.#at(was.place).splice(this.#at(was.place).indexOf(was), 1);
    const row = { entry: { kind, id }, position, place };
    const rows = this.#at(place);
    let i = rows.length;
    while (i > 0 && byPosition(rows[i - 1] as Row, row) > 0) i--;
    rows.splice(i, 0, row);
    this.#rows.set(id, row);
    this.changes++;
  }

  entries(place: string, start: string | null = null): Entry[] {
    return this.#at(place)
      .filter((row) => inWindow(start, row))
      .map((row) => row.entry);
  }

  clear(): void {
    this.#rows.clear();
    this.#places.clear();
    this.changes++;
  }

  #at(place: string): Row[] {
    let rows = this.#places.get(place);
    if (!rows) this.#places.set(place, (rows = []));
    return rows;
  }
}
