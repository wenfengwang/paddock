// SPDX-License-Identifier: AGPL-3.0-only

// Type-checks every TypeScript code sample (```ts and ```tsx) of the documentation site
// against the built declarations of @paddockai/server, @paddockai/client, @paddockai/primitives, and @paddockai/react,
// with the TypeScript of the sdk/js workspace (docs/AGENTS.md). A sample titled inbox/<name>.ts is an inbox function as
// it is in an agent's directory, without annotations: its default export is checked as a Handler, and the rest without
// strict. Run it with node from any directory, after `pnpm install` and `pnpm build` in sdk/js.
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, relative } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const docs = join(here, "..");
const tsc = join(docs, "..", "sdk", "js", "node_modules", ".bin", "tsc");
for (const file of ["server/dist/index", "client/dist/index", "primitives/dist/sources", "react/dist/index"]) {
  const dts = join(docs, "..", "sdk", "js", "packages", `${file}.d.ts`);
  if (!existsSync(dts)) throw new Error(`${relative(docs, dts)} is missing; run pnpm build in sdk/js first`);
}

function pages(dir) {
  const out = [];
  for (const name of readdirSync(dir)) {
    const path = join(dir, name);
    if (statSync(path).isDirectory()) {
      if (name !== "test" && name !== "snippets" && name !== "node_modules" && !name.startsWith(".")) out.push(...pages(path));
    } else if (name.endsWith(".mdx")) out.push(path);
  }
  return out;
}

function extract(path) {
  const out = [];
  const lines = readFileSync(path, "utf8").split("\n");
  let cur = null;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (!cur) {
      const m = /^(\s*)```(\w+)\s*(\S*)/.exec(line);
      if (m) cur = { indent: m[1], lang: m[2], title: m[3], line: i + 2, body: [] };
      continue;
    }
    if (line.trim() === "```") {
      if (cur.lang === "ts" || cur.lang === "tsx") out.push({ ...cur, code: cur.body.join("\n") });
      cur = null;
      continue;
    }
    cur.body.push(line.startsWith(cur.indent) ? line.slice(cur.indent.length) : line);
  }
  return out;
}

function asHandler(code) {
  const typed = code.replace(
    /^export default (?=(async )?\()/m,
    'const handler: import("@paddockai/primitives/sources").Handler = ',
  );
  return typed === code ? code : `${typed}\nexport default handler;`;
}

const work = mkdtempSync(join(tmpdir(), "paddock-docs-ts-"));
const files = new Map(); // generated file -> { page, line, offset }
let count = 0;
mkdirSync(join(work, "inbox"));
try {
  for (const page of pages(docs)) {
    for (const s of extract(page)) {
      const inbox = s.title.startsWith("inbox/");
      if (!inbox && !/^import /m.test(s.code)) {
        console.error(`${relative(docs, page)}:${s.line}: a sample is a complete file with its imports`);
        process.exitCode = 1;
        continue;
      }
      const name = `s${count++}.${s.lang}`;
      writeFileSync(join(work, inbox ? "inbox" : "", name), (inbox ? asHandler(s.code) : s.code) + "\nexport {};\n");
      files.set(name, { page: relative(docs, page), line: s.line, offset: 0 });
    }
  }
  if (count < 20) throw new Error(`found ${count} TypeScript samples; the extractor is broken`);
  check(work, { include: ["*.ts", "*.tsx", join(here, "react-native.d.ts")] });
  check(join(work, "inbox"), { include: ["*.ts"], compilerOptions: { strict: false } });
  if (!process.exitCode) console.log(`type-checked ${count} TypeScript samples`);
} finally {
  rmSync(work, { recursive: true, force: true });
}

function check(dir, config) {
  writeFileSync(join(dir, "tsconfig.json"), JSON.stringify({ extends: join(here, "tsconfig.json"), ...config }));
  try {
    execFileSync(tsc, ["-p", join(dir, "tsconfig.json"), "--pretty", "false"], { encoding: "utf8" });
  } catch (e) {
    const report = String(e.stdout ?? e.message)
      .split("\n")
      .map((l) => {
        const m = /^(?:.*[\\/])?(s\d+\.tsx?)\((\d+),(\d+)\): (.*)$/.exec(l);
        if (!m || !files.has(m[1])) return l;
        const f = files.get(m[1]);
        return `${f.page}:${f.line + Number(m[2]) - 1 - f.offset}:${m[3]}: ${m[4]}`;
      })
      .filter((l) => l.trim() !== "")
      .join("\n");
    console.error(report);
    process.exitCode = 1;
  }
}
