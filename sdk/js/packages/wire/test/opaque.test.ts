// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";

const types = readFileSync(new URL("../src/gen/openapi.ts", import.meta.url), "utf8");

function docOf(name: string): string {
  const lines = types.split("\n");
  const at = lines.findIndex((l) => new RegExp(`^\\s*${name}: `).test(l));
  if (at < 0 || !lines[at - 1]?.trim().endsWith("*/")) throw new Error(`no doc comment on ${name}`);
  let start = at - 1;
  while (start > 0 && !lines[start]!.includes("/**")) start--;
  return lines
    .slice(start, at)
    .map((l) => l.replace(/^\s*\/?\*+\/?\s?/, "").replace(/\s*\*\/$/, ""))
    .join(" ")
    .replace("@description ", "")
    .replace(/\s+/g, " ")
    .trim();
}

describe("the opaque strings of the generated types", () => {
  it("Cursor says what it is for, that it is opaque, and that only a Position compares", () => {
    const doc = docOf("Cursor");
    expect(doc).toMatch(
      /^Cursor marks a place to continue from: the next page of a list, the earlier turns of a thread's history, or where a watch resumes\./,
    );
    expect(doc).toContain("It is opaque");
    expect(doc).toContain("only a Position compares, and only within one session");
  });

  it("has no other cursor type", () => {
    for (const name of ["ViewCursor", "TurnCursor", "AgentCursor"]) expect(types).not.toContain(`${name}:`);
  });

  it("Position says it is opaque and compares only within one session", () => {
    const doc = docOf("Position");
    expect(doc).toMatch(/^Position is where /);
    expect(doc).toContain("opaque but comparable: within one session");
    expect(doc).toContain("Never compare positions of different sessions");
  });
});
