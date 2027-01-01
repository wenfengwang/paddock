// SPDX-License-Identifier: Apache-2.0

import { PaddockConnectionError, PaddockError } from "@paddockai/client";

export type ActionError = PaddockError | PaddockConnectionError | Error;

export function asActionError(e: unknown): ActionError {
  if (PaddockError.is(e) || PaddockConnectionError.is(e)) return e;
  if (typeof e === "object" && e !== null && typeof (e as Error).message === "string") return e as Error;
  return new Error(String(e), { cause: e });
}
