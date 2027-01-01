// SPDX-License-Identifier: Apache-2.0

import { readFileSync, readdirSync } from "node:fs";

const packages = new URL("../packages/", import.meta.url);
const published = readdirSync(packages, { withFileTypes: true })
  .filter((entry) => entry.isDirectory())
  .map((entry) => entry.name)
  .filter((dir) => !JSON.parse(readFileSync(new URL(`${dir}/package.json`, packages), "utf8")).private)
  .sort();
console.log(published.join(" "));
