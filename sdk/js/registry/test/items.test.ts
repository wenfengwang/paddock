// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs";
import { join } from "node:path";
import { expect, it } from "vitest";

interface Item {
  name: string;
  files: { path: string; target: string }[];
  dependencies?: string[];
  registryDependencies?: string[];
}

const root = join(import.meta.dirname, "..");
const { items } = JSON.parse(readFileSync(join(root, "registry.json"), "utf8")) as { items: Item[] };

const ofEveryApp = /^(\.|react$|next\/|@\/lib\/utils$)/;

it.each(items)("$name lists all that it imports, so that it installs on its own", (item) => {
  const own = item.files.map((f) => `@/${f.target.replace(/\.tsx?$/, "")}`);
  const imported = item.files
    .flatMap((f) => [...readFileSync(join(root, f.path), "utf8").matchAll(/from "([^"]+)"/g)].map((m) => m[1]!))
    .filter((name) => !ofEveryApp.test(name) && !own.includes(name))
    .map((name) => name.replace("@/components/paddock/", "@paddockai/").replace("@/components/ui/", ""));
  expect([...(item.dependencies ?? []), ...(item.registryDependencies ?? [])]).toEqual(
    expect.arrayContaining(imported),
  );
});
