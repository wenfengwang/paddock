// SPDX-License-Identifier: Apache-2.0

import { FakeServer } from "@paddockai/wire/testing";
import { Paddock, PaddockError } from "../src/index.js";

export function setup(): { fake: FakeServer; paddock: Paddock } {
  const fake = new FakeServer();
  const paddock = new Paddock({ credential: "pdk_test", baseUrl: fake.baseUrl, fetch: fake.fetch });
  return { fake, paddock };
}

export async function caught(p: Promise<unknown>): Promise<PaddockError> {
  try {
    await p;
  } catch (e) {
    if (PaddockError.is(e)) return e;
    throw e;
  }
  throw new Error("expected a PaddockError");
}
