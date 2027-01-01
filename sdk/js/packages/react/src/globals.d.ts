// SPDX-License-Identifier: Apache-2.0

declare function setTimeout(callback: () => void, ms?: number): unknown;
declare function clearTimeout(handle: unknown): void;

declare class AbortController {
  readonly signal: NonNullable<import("@paddockai/client").RequestOptions["signal"]>;
  abort(): void;
}
