// SPDX-License-Identifier: Apache-2.0

import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

const src = join(import.meta.dirname, "..", "src");

describe("@paddockai/react runs without a DOM", () => {
  const files = readdirSync(src).filter((f) => f.endsWith(".ts"));

  it.each(files)("%s uses no browser-only API and imports no renderer", (file) => {
    const code = readFileSync(join(src, file), "utf8");
    for (const name of [
      "window",
      "document",
      "requestAnimationFrame",
      "ResizeObserver",
      "structuredClone",
      "TextDecoderStream",
      "queueMicrotask",
      "localStorage",
    ]) {
      expect(code).not.toMatch(new RegExp(`\\b${name}\\b`));
    }
    expect(code).not.toMatch(/from "react-dom|from "react-native/);
  });

  it("compiles with no DOM library", () => {
    const tsconfig = JSON.parse(readFileSync(join(src, "..", "tsconfig.json"), "utf8")) as {
      compilerOptions: { lib: string[]; types: string[] };
    };
    expect(tsconfig.compilerOptions.lib).toEqual(["ES2022"]);
    expect(tsconfig.compilerOptions.types).toEqual([]);
  });
});
