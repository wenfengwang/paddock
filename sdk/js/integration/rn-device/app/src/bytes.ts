// SPDX-License-Identifier: Apache-2.0

export function pattern(seed: number, size: number): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(size);
  let x = seed | 0 || 1;
  for (let i = 0; i < size; i++) {
    x ^= x << 13;
    x ^= x >>> 17;
    x ^= x << 5;
    out[i] = x & 0xff;
  }
  return out;
}

export function sameBytes(what: string, got: Uint8Array, want: Uint8Array): void {
  const n = Math.min(got.length, want.length);
  let at = -1;
  for (let i = 0; i < n; i++) {
    if (got[i] !== want[i]) {
      at = i;
      break;
    }
  }
  if (at < 0 && got.length === want.length) return;
  const where = at < 0 ? n : at;
  const peek = (b: Uint8Array) => Array.from(b.subarray(where, where + 16), (v) => v.toString(16).padStart(2, "0"));
  throw new Error(
    `${what}: ${got.length} bytes, want ${want.length}; first difference at ${where}: ${peek(got).join(" ")} want ${peek(want).join(" ")}`,
  );
}

export function concat(chunks: Uint8Array[]): Uint8Array {
  const out = new Uint8Array(chunks.reduce((n, c) => n + c.length, 0));
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.length;
  }
  return out;
}

export const seeded = {
  big: { path: "big.bin", seed: 21, size: 1_574_098 },
  text: { path: "text.txt", content: "line one\n数据 ✓\n" },
  attachment: { name: "seed.bin", seed: 31, size: 120_000 },
};
