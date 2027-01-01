// SPDX-License-Identifier: Apache-2.0

import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import { createHash } from "node:crypto";
import {
  copyFileSync,
  cpSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { createServer as createHttpServer, type Server } from "node:http";
import { listen, PortLeases } from "../../scripts/test-ports";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import { fileURLToPath } from "node:url";
import { Paddock } from "@paddockai/server";

const registryDir = fileURLToPath(new URL("..", import.meta.url));
const sdkDir = join(registryDir, "..");
const repo = join(sdkDir, "../..");
const shadcn = "shadcn@4.24.1";
const packages = ["client", "server", "react", "react-dom"];

async function run(cmd: string, args: string[], opts: { cwd?: string; env?: NodeJS.ProcessEnv } = {}): Promise<string> {
  const child = spawn(cmd, args, { cwd: opts.cwd ?? repo, env: opts.env ?? process.env });
  let out = "";
  let err = "";
  child.stdout.on("data", (d: Buffer) => (out += d.toString()));
  child.stderr.on("data", (d: Buffer) => (err += d.toString()));
  const code = await new Promise<number | null>((resolve, reject) => {
    child.once("error", reject);
    child.once("close", resolve);
  });
  if (code !== 0) throw new Error(`${cmd} ${args.join(" ")} failed (${code}):\n${out}\n${err}`);
  return out;
}

function npmEnv(): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { npm_config_update_notifier: "false", npm_config_fund: "false" };
  for (const [k, v] of Object.entries(process.env)) {
    if (!k.toLowerCase().startsWith("npm_") && !k.startsWith("PNPM_")) env[k] = v;
  }
  return env;
}

function which(tool: string): string | null {
  for (const dir of (process.env.PATH ?? "").split(delimiter)) {
    const p = join(dir, tool);
    if (dir && existsSync(p)) return p;
  }
  return null;
}

async function waitFor(url: string, timeoutMs = 120_000): Promise<void> {
  const signal = AbortSignal.timeout(timeoutMs);
  let last: unknown;
  while (!signal.aborted) {
    try {
      const res = await fetch(url, { signal });
      await res.body?.cancel();
      if (res.ok) return;
      last = res.status;
    } catch (err) {
      last = err;
    }
    await new Promise((r) => setTimeout(r, 500));
  }
  throw new Error(`${url} not ready in ${timeoutMs} ms: ${String(last)}`);
}

async function startServer(
  work: string,
  ports: PortLeases,
): Promise<{ baseUrl: string; credential: string; project: string; stop(): void }> {
  const bin = join(work, "bin");
  const tools = join(work, "tools");
  for (const d of ["bin", "tools", "home", "config", "paddock"]) mkdirSync(join(work, d), { recursive: true });
  const buildEnv = { ...process.env, CGO_ENABLED: "0" };
  const go = process.env.GO ?? "go";
  await run(go, ["build", "-o", join(bin, "paddock"), "./cmd/paddock"], { env: buildEnv });
  await run(go, ["build", "-tags", "fakeharness", "-o", join(bin, "paddockd"), "./cmd/paddockd"], { env: buildEnv });
  for (const tool of [
    "sh",
    "bash",
    "ps",
    "cat",
    "env",
    "kill",
    "sleep",
    "ls",
    "mkdir",
    "mv",
    "rm",
    "tar",
    "xz",
    "gzip",
    "uname",
    "id",
    "git",
  ]) {
    const p = which(tool);
    if (p) symlinkSync(p, join(tools, tool));
  }
  const httpPort = await ports.reserve();
  const grpcPort = await ports.reserve();
  const pgPort = await ports.reserve();
  const env: NodeJS.ProcessEnv = {
    PATH: `${bin}${delimiter}${tools}`,
    HOME: join(work, "home"),
    XDG_CONFIG_HOME: join(work, "config"),
    PADDOCK_DAEMON_BIN: join(bin, "paddockd"),
  };
  for (const name of ["TMPDIR"]) {
    if (process.env[name]) env[name] = process.env[name];
  }
  const home = join(work, "paddock");
  await run(
    "scripts/server-config.sh",
    [join(home, "paddock-server.yaml"), String(httpPort), String(grpcPort), String(pgPort)],
    { env: { ...process.env, PADDOCK_ANTHROPIC_MODELS: "claude-sonnet-5-5, does-not-start" } },
  );
  await run(join(bin, "paddock"), ["server", "start", "--home", home], { env });
  const credentials = JSON.parse(readFileSync(join(work, "config/paddock/server/credentials"), "utf8")) as {
    credential: string;
    project: string;
  };
  return {
    baseUrl: `http://127.0.0.1:${httpPort}`,
    credential: credentials.credential,
    project: credentials.project,
    stop: () =>
      void spawnSync(join(bin, "paddock"), ["server", "stop", "--home", home, "--yes"], { env, stdio: "inherit" }),
  };
}

async function createAgent(work: string, paddock: Paddock, project: string): Promise<string> {
  const dir = join(work, "template");
  mkdirSync(dir);
  writeFileSync(join(dir, "AGENTS.md"), "Answer briefly.\n");
  writeFileSync(
    join(dir, "paddock.yaml"),
    "name: starter\nharness: claude-code\ninstructions: AGENTS.md\nconfig:\n  model: claude-sonnet-5-5\n",
  );
  const bundle = join(work, "template.tgz");
  await run("tar", ["-czf", bundle, "-C", dir, "AGENTS.md", "paddock.yaml"]);
  const created = await paddock
    .project(project)
    .templates.createVersion("starter", { bundle: new Uint8Array(readFileSync(bundle)) });
  return (await paddock.project(project).agents.create({ template: `starter@${created.version.version}` })).id;
}

interface Packed {
  manifest: Record<string, unknown> & { name: string; version: string };
  file: string;
}

async function pack(work: string): Promise<Packed[]> {
  const out = join(work, "tarballs");
  mkdirSync(out);
  const packed: Packed[] = [];
  for (const p of packages) {
    const before = new Set(readdirSync(out));
    await run("pnpm", ["pack", "--pack-destination", out], { cwd: join(sdkDir, "packages", p) });
    const name = readdirSync(out).find((f) => !before.has(f));
    if (!name) throw new Error(`pnpm pack wrote no tarball for ${p}`);
    const file = join(out, name);
    const manifest = JSON.parse(await run("tar", ["-xzOf", file, "package/package.json"])) as Packed["manifest"];
    packed.push({ manifest, file });
  }
  return packed;
}

async function serveRegistries(packed: Packed[], registryJson: string): Promise<{ server: Server; base: string }> {
  const server = createHttpServer((req, res) => {
    const path = decodeURIComponent(new URL(req.url ?? "/", base).pathname);
    if (path.startsWith("/r/")) {
      const file = join(registryJson, path.slice(3));
      if (!existsSync(file)) return void res.writeHead(404).end();
      return void res.writeHead(200, { "content-type": "application/json" }).end(readFileSync(file));
    }
    if (path.startsWith("/npm/tarballs/")) {
      const p = packed.find((x) => path.endsWith(`/${x.file.split("/").pop()}`));
      if (!p) return void res.writeHead(404).end();
      return void res.writeHead(200, { "content-type": "application/octet-stream" }).end(readFileSync(p.file));
    }
    const p = packed.find((x) => path === `/npm/${x.manifest.name}`);
    if (!p) return void res.writeHead(404).end(JSON.stringify({ error: "not found" }));
    const data = readFileSync(p.file);
    const version = {
      ...p.manifest,
      _id: `${p.manifest.name}@${p.manifest.version}`,
      dist: {
        tarball: `${base}/npm/tarballs/${p.file.split("/").pop()}`,
        shasum: createHash("sha1").update(data).digest("hex"),
        integrity: `sha512-${createHash("sha512").update(data).digest("base64")}`,
      },
    };
    res.writeHead(200, { "content-type": "application/json" }).end(
      JSON.stringify({
        name: p.manifest.name,
        "dist-tags": { latest: p.manifest.version },
        versions: { [p.manifest.version]: version },
      }),
    );
  });
  const base = `http://127.0.0.1:${await listen(server)}`;
  return { server, base };
}

async function createApp(work: string, registryUrl: string): Promise<string> {
  await run("npx", ["-y", shadcn, "init", "--defaults", "--name", "app"], { cwd: work, env: npmEnv() });
  const app = join(work, "app");
  writeFileSync(join(app, ".npmrc"), `@paddockai:registry=${registryUrl}/npm/\n`);
  const components = JSON.parse(readFileSync(join(app, "components.json"), "utf8")) as Record<string, unknown>;
  components.registries = { "@paddockai": `${registryUrl}/r/{name}.json` };
  writeFileSync(join(app, "components.json"), JSON.stringify(components, null, 2));
  await run("npx", [shadcn, "add", "@paddockai/starter", "--yes"], { cwd: app, env: npmEnv() });
  cpSync(join(registryDir, "e2e/app"), join(app, "app"), { recursive: true });
  return app;
}

function fillEnv(app: string, values: Record<string, string>): void {
  copyFileSync(join(app, ".env.example"), join(app, ".env"));
  const lines = readFileSync(join(app, ".env"), "utf8")
    .split("\n")
    .map((line) => {
      const key = line.split("=")[0] ?? "";
      return key in values ? `${key}=${values[key]}` : line;
    });
  writeFileSync(join(app, ".env"), lines.join("\n"));
}

export default async function setup(): Promise<() => Promise<void>> {
  const work = mkdtempSync(join(tmpdir(), "paddock-registry-e2e-"));
  const stops: (() => void | Promise<void>)[] = [];
  const teardown = async () => {
    for (const stop of stops.reverse()) await stop();
    if (!process.env.PADDOCK_REGISTRY_E2E_KEEP) rmSync(work, { recursive: true, force: true });
  };
  try {
    const ports = new PortLeases();
    stops.push(() => ports.close());
    const server = await startServer(join(work, "server"), ports);
    stops.push(server.stop);
    const paddock = new Paddock({ baseUrl: server.baseUrl, credential: server.credential });
    const agentId = await createAgent(work, paddock, server.project);

    await run(join(registryDir, "node_modules/.bin/shadcn"), ["build", "registry.json", "-o", "dist/r"], {
      cwd: registryDir,
    });
    const registry = await serveRegistries(await pack(work), join(registryDir, "dist/r"));
    stops.push(() => new Promise<void>((resolve) => registry.server.close(() => resolve())));

    const app = await createApp(work, registry.base);
    const connection = {
      PADDOCK_CREDENTIAL: server.credential,
      PADDOCK_PROJECT: server.project,
      PADDOCK_AGENT_ID: agentId,
      PADDOCK_BASE_URL: server.baseUrl,
    };
    fillEnv(app, connection);
    await run("npm", ["run", "typecheck"], { cwd: app, env: npmEnv() });
    await run("npm", ["run", "build"], { cwd: app, env: npmEnv() });

    const appPort = await ports.reserve();
    const next: ChildProcess = spawn("npx", ["next", "start", "-p", String(appPort), "-H", "127.0.0.1"], {
      cwd: app,
      env: npmEnv(),
      stdio: "inherit",
      detached: true,
    });
    stops.push(() => {
      if (next.pid) process.kill(-next.pid, "SIGTERM");
    });
    const url = `http://127.0.0.1:${appPort}`;
    await waitFor(`${url}/agent/new`);
    Object.assign(process.env, connection, { PADDOCK_STARTER_URL: url });
  } catch (e) {
    await teardown();
    throw e;
  }
  return teardown;
}
