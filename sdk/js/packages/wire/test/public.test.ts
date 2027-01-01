// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";

const read = (path: string) => readFileSync(new URL(path, import.meta.url), "utf8");

describe("the public types", () => {
  it("name every schema of the contract, and none of the generator's internals", () => {
    const exported = [...read("../src/gen/openapi.ts").matchAll(/^export (?:type|interface) ([\w$]+)/gm)].map(
      (m) => m[1],
    );
    const contract = JSON.parse(read("../../../../../docs/api-reference/openapi.json")) as {
      components: { schemas: Record<string, unknown> };
    };
    expect(exported.sort()).toEqual(
      [...Object.keys(contract.components.schemas), "ResponseError", "UnknownKind"].sort(),
    );
  });
});
