// SPDX-License-Identifier: Apache-2.0

import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, readdirSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const [version, ...tarballs] = process.argv.slice(2);
if (!version || tarballs.length === 0) {
  console.error("usage: node check-packed.mjs <version> <tarball>...");
  process.exit(2);
}

const unpublished = ["@paddockai/wire"];
const importPattern = /(?:from|require\(|import\()\s*["']@paddockai\/wire["'/]/;
const problems = [];

function files(dir) {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    return statSync(path).isDirectory() ? files(path) : [path];
  });
}

for (const tarball of tarballs) {
  const dir = mkdtempSync(join(tmpdir(), "paddock-pack-"));
  try {
    execFileSync("tar", ["-xzf", tarball, "-C", dir]);
    const root = join(dir, "package");
    const manifest = JSON.parse(readFileSync(join(root, "package.json"), "utf8"));
    const fail = (message) => problems.push(`${manifest.name}: ${message}`);
    if (manifest.version !== version) fail(`version ${manifest.version}, want ${version}`);
    if (manifest.private) fail("is private");
    const runtime = { ...manifest.dependencies, ...manifest.peerDependencies, ...manifest.optionalDependencies };
    for (const [name, range] of Object.entries(runtime)) {
      if (unpublished.includes(name)) fail(`depends at runtime on ${name}`);
      if (String(range).startsWith("workspace:")) fail(`depends on ${name}@${range}`);
      if (name.startsWith("@paddockai/") && range !== version) fail(`depends on ${name}@${range}, want ${version}`);
    }
    for (const file of files(root)) {
      if (/\.(?:c?js|mjs|d\.c?ts)$/.test(file) && importPattern.test(readFileSync(file, "utf8"))) {
        fail(`${file.slice(root.length + 1)} imports an unpublished package`);
      }
    }
    console.log(`${manifest.name}@${manifest.version} runtime dependencies: ${JSON.stringify(runtime)}`);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

if (problems.length > 0) {
  for (const problem of problems) console.error(problem);
  process.exit(1);
}
