// SPDX-License-Identifier: Apache-2.0

import { expect, it } from "vitest";
import { userState, userStateClass } from "../src/components/paddock/format";

it("does not call failed what nobody can ask about, and may still run", () => {
  expect(userState({ state: "unknown" })).toBe("unknown");
  expect(userStateClass[userState({ state: "unknown" })]).toBe(userStateClass.stopped);
  for (const state of ["failed", "interrupted", "killed", "a state of a later version"])
    expect(userState({ state })).toBe("failed");
});
