// SPDX-License-Identifier: Apache-2.0

import { sha256 } from "@noble/hashes/sha2.js";
import { inputError } from "./errors";

const alphabet = "0123456789abcdefghjkmnpqrstvwxyz";

function encode(n: bigint): string {
  let out = "";
  for (let i = 0; i < 26; i++) {
    out = alphabet.charAt(Number(n & 31n)) + out;
    n >>= 5n;
  }
  return out;
}

export function randomBytes(n: number): Uint8Array {
  const bytes = new Uint8Array(n);
  crypto.getRandomValues(bytes);
  return bytes;
}

/** A random UUID (RFC 9562 version 4). */
export function randomUuid(): string {
  const hex = Array.from(randomBytes(16), (x, i) =>
    (i === 6 ? (x & 0x0f) | 0x40 : i === 8 ? (x & 0x3f) | 0x80 : x).toString(16).padStart(2, "0"),
  ).join("");
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

function newId(prefix: string): string {
  const random = randomBytes(10);
  let n = BigInt(Date.now()) & 0xffffffffffffn;
  for (const [i, x] of random.entries()) {
    let byte = BigInt(x);
    if (i === 0) byte = (byte & 0x0fn) | 0x70n;
    if (i === 2) byte = (byte & 0x3fn) | 0x80n;
    n = (n << 8n) | byte;
  }
  return `${prefix}_${encode(n)}`;
}

/** A new agent id, agt_ and a time-ordered 26-character suffix, for an agent whose id an app wants to know first. */
export function newAgentId(): string {
  return newId("agt");
}

/** A new message id, msg_ and a time-ordered 26-character suffix, for a send or a stop whose message an app wants to know first. */
export function newMessageId(): string {
  return newId("msg");
}

const domain = new TextEncoder().encode("paddock.message-id.v1");

/**
 * The msg_ id derived from seed, 1 to 1024 characters of valid Unicode, the same in every SDK: the
 * first 16 bytes of SHA-256("paddock.message-id.v1", 0x00, seed in UTF-8) as 26 characters of base32
 * (design/spec/264 section 8.2). A resend with the same seed hits the same message.
 */
export function messageIdFrom(seed: string): string {
  const length = [...seed].length;
  if (length < 1 || length > 1024) throw inputError("seed", "seed must be 1 to 1024 characters");
  if (/\p{Cs}/u.test(seed)) throw inputError("seed", "seed must be valid Unicode");
  const text = new TextEncoder().encode(seed);
  const input = new Uint8Array(domain.length + 1 + text.length);
  input.set(domain);
  input.set(text, domain.length + 1);
  let n = 0n;
  for (const byte of sha256(input).subarray(0, 16)) n = (n << 8n) | BigInt(byte);
  return `msg_${encode(n)}`;
}
