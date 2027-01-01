// SPDX-License-Identifier: Apache-2.0

import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

const root = join(import.meta.dirname, "..");
const manifest = (dir: string) =>
  JSON.parse(readFileSync(join(dir, "package.json"), "utf8")) as {
    version: string;
    peerDependencies: Record<string, string>;
    dependencies?: Record<string, string>;
  };

describe("@paddockai/react-dom", () => {
  it("peer-depends on the same @paddockai/react and on react, with no runtime dependencies", () => {
    const pkg = manifest(root);
    expect(pkg.peerDependencies).toEqual({ "@paddockai/react": "workspace:*", react: ">=18" });
    expect(pkg.dependencies).toBeUndefined();
    expect(pkg.version).toBe(manifest(join(root, "..", "react")).version);
  });

  it("imports neither react-dom nor any stylesheet", () => {
    for (const file of readdirSync(join(root, "src"))) {
      const code = readFileSync(join(root, "src", file), "utf8");
      expect(code).not.toMatch(/from "react-dom|\.css"/);
    }
  });
});
