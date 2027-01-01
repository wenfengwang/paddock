// SPDX-License-Identifier: Apache-2.0

import type { ErrorCode, ErrorDetails } from "./types";

const errorBrand = Symbol.for("paddock.PaddockError");
const connectionBrand = Symbol.for("paddock.PaddockConnectionError");
const timeoutBrand = Symbol.for("paddock.PaddockTimeoutError");

function branded(e: unknown, brand: symbol): boolean {
  return typeof e === "object" && e !== null && (e as Record<symbol, unknown>)[brand] === true;
}

/**
 * A response outside 2xx, with the error body of design/spec/264 section 2.7, or a caller's input error the SDK
 * finds before sending anything (requestId null). Check for it with PaddockError.is(e), which works across copies
 * of the SDK, not with instanceof.
 */
export class PaddockError extends Error {
  /** The HTTP status. */
  readonly status: number;
  /** The error's category, such as conflict; an SDK accepts codes it does not know. */
  readonly code: ErrorCode | (string & {});
  /** The specific condition within the code, such as model_in_use for conflict; null for a code that has none. */
  readonly reason: string | null;
  readonly details: ErrorDetails;
  /** The response's Request-Id; null for an input error the SDK found itself. */
  readonly requestId: string | null;
  /** The response's Retry-After in milliseconds; null without one. */
  readonly retryAfterMs: number | null;
  /**
   * Whether the SDK retries this error automatically. A retryable error still reaches the caller
   * from tokens.create, exec.run and exec.stream, which are sent once, and after maxRetries attempts;
   * the caller may retry it then.
   */
  readonly retryable: boolean;

  constructor(init: {
    status: number;
    code: string;
    message: string;
    reason?: string | null | undefined;
    details?: ErrorDetails | undefined;
    requestId?: string | null | undefined;
    retryAfterMs?: number | null | undefined;
    retryable?: boolean | undefined;
  }) {
    super(init.message);
    this.name = "PaddockError";
    this.status = init.status;
    this.code = init.code;
    this.reason = init.reason ?? null;
    this.details = init.details ?? {};
    this.requestId = init.requestId ?? null;
    this.retryAfterMs = init.retryAfterMs ?? null;
    this.retryable = init.retryable ?? false;
    Object.defineProperty(this, errorBrand, { value: true });
  }

  /** Whether e is a PaddockError, from this copy of the SDK or another. */
  static is(e: unknown): e is PaddockError {
    return branded(e, errorBrand);
  }
}

/** No response arrived: the connection failed or was dropped. */
export class PaddockConnectionError extends Error {
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, options);
    this.name = "PaddockConnectionError";
    Object.defineProperty(this, connectionBrand, { value: true });
  }

  /** Whether e is a PaddockConnectionError, a PaddockTimeoutError included, from this copy of the SDK or another. */
  static is(e: unknown): e is PaddockConnectionError {
    return branded(e, connectionBrand);
  }
}

/** No response arrived within one attempt's timeoutMs, or the connection of an exec.stream went silent. */
export class PaddockTimeoutError extends PaddockConnectionError {
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, options);
    this.name = "PaddockTimeoutError";
    Object.defineProperty(this, timeoutBrand, { value: true });
  }

  /** Whether e is a PaddockTimeoutError, from this copy of the SDK or another. */
  static override is(e: unknown): e is PaddockTimeoutError {
    return branded(e, timeoutBrand);
  }
}

export function inputError(field: string, message: string): PaddockError {
  return new PaddockError({ status: 400, code: "invalid_request", message, details: { field } });
}

const statusCodes: Record<number, string> = {
  400: "invalid_request",
  401: "unauthenticated",
  403: "forbidden",
  404: "not_found",
  409: "conflict",
  413: "payload_too_large",
  416: "range_not_satisfiable",
  422: "unsupported",
  429: "rate_limited",
  503: "unavailable",
};

function object(v: unknown): Record<string, unknown> | null {
  return typeof v === "object" && v !== null && !Array.isArray(v) ? (v as Record<string, unknown>) : null;
}

export function errorFromBody(
  body: unknown,
  status: number,
  requestId: string | null,
  retryAfterMs: number | null,
): PaddockError {
  const error = object(object(body)?.error);
  if (error && typeof error.code === "string") {
    return new PaddockError({
      status,
      code: error.code,
      message: typeof error.message === "string" ? error.message : error.code,
      reason: typeof error.reason === "string" ? error.reason : null,
      details: (object(error.details) ?? {}) as ErrorDetails,
      requestId,
      retryAfterMs,
      retryable: error.retryable === true,
    });
  }
  return new PaddockError({
    status,
    code: statusCodes[status] ?? (status >= 500 ? "internal" : "invalid_request"),
    message: `HTTP ${status}`,
    requestId,
    retryAfterMs,
    retryable: status >= 500,
  });
}

export function parseRetryAfter(value: string | null, now: number = Date.now()): number | null {
  if (value === null || value.trim() === "") return null;
  const seconds = Number(value);
  if (Number.isFinite(seconds)) return seconds >= 0 ? seconds * 1000 : null;
  const at = Date.parse(value);
  return Number.isNaN(at) ? null : Math.max(0, at - now);
}

export async function errorFromResponse(res: Response): Promise<PaddockError> {
  let body: unknown = null;
  try {
    const text = await res.text();
    body = text ? JSON.parse(text) : null;
  } catch {
    body = null;
  }
  return errorFromBody(
    body,
    res.status,
    res.headers.get("Request-Id"),
    parseRetryAfter(res.headers.get("Retry-After")),
  );
}
