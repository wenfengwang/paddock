// SPDX-License-Identifier: Apache-2.0

import { spawnSync } from "node:child_process";
import { cpSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer as createHttpsServer, type Server } from "node:https";
import { listen, PortLeases } from "../../scripts/test-ports";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import { fileURLToPath } from "node:url";
import type { TestProject } from "vitest/node";

export interface ServerInfo {
  baseUrl: string;
  credential: string;
  project: string;
  modelProvider: { baseUrl: string; apiKey: string; models: string[] };
}

declare module "vitest" {
  export interface ProvidedContext {
    server: ServerInfo;
  }
}

const repo = fileURLToPath(new URL("../../../..", import.meta.url));
const providerKey = "sk-integration-0123456789";
const providerModels = ["m1", "m2"];
const answer = [
  { type: "message_start", message: { usage: { input_tokens: 3, output_tokens: 1 } } },
  { type: "content_block_start", index: 0, content_block: { type: "text", text: "" } },
  { type: "content_block_delta", index: 0, delta: { type: "text_delta", text: "Done." } },
  { type: "content_block_stop", index: 0 },
  { type: "message_delta", delta: { stop_reason: "end_turn" }, usage: { output_tokens: 2 } },
  { type: "message_stop" },
]
  .map((event) => `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`)
  .join("");

let work: string | undefined;
let env: NodeJS.ProcessEnv | undefined;
let provider: Server | undefined;

function run(cmd: string, args: string[], opts: { cwd?: string; env?: NodeJS.ProcessEnv } = {}): string {
  const res = spawnSync(cmd, args, { cwd: opts.cwd ?? repo, env: opts.env ?? process.env, encoding: "utf8" });
  if (res.status !== 0) {
    throw new Error(`${cmd} ${args.join(" ")} failed (${res.error ?? res.status}):\n${res.stdout}\n${res.stderr}`);
  }
  return res.stdout;
}

function which(tool: string): string | null {
  for (const dir of (process.env.PATH ?? "").split(delimiter)) {
    const p = join(dir, tool);
    if (dir && existsSync(p)) return p;
  }
  return null;
}

async function startProvider(dir: string): Promise<{ baseUrl: string; roots: string }> {
  const key = join(dir, "provider.key");
  const cert = join(dir, "provider.crt");
  run("openssl", [
    "req",
    "-x509",
    "-newkey",
    "rsa:2048",
    "-nodes",
    "-days",
    "1",
    "-subj",
    "/CN=127.0.0.1",
    "-addext",
    "subjectAltName=IP:127.0.0.1",
    "-keyout",
    key,
    "-out",
    cert,
  ]);
  provider = createHttpsServer({ key: readFileSync(key), cert: readFileSync(cert) }, (req, res) => {
    res.setHeader("Content-Type", "application/json");
    if (req.headers["x-api-key"] !== providerKey) {
      res.writeHead(401).end(JSON.stringify({ error: { message: "invalid x-api-key" } }));
      return;
    }
    if (req.url === "/v1/messages") {
      res.setHeader("Content-Type", "text/event-stream");
      res.end(answer);
      return;
    }
    if (req.url?.startsWith("/v1/models")) {
      res.end(JSON.stringify({ data: providerModels.map((id) => ({ id })), has_more: false }));
      return;
    }
    res.writeHead(404).end("{}");
  });
  const port = await listen(provider);
  const system = ["/etc/ssl/cert.pem", "/etc/ssl/certs/ca-certificates.crt"].find((f) => existsSync(f));
  const roots = join(dir, "roots.pem");
  writeFileSync(roots, (system ? readFileSync(system, "utf8") : "") + readFileSync(cert, "utf8"));
  return { baseUrl: `https://127.0.0.1:${port}`, roots };
}

export async function setup(project: TestProject): Promise<void> {
  const ports = new PortLeases();
  try {
    await startServer(project, ports);
  } catch (err) {
    await teardown();
    throw err;
  } finally {
    ports.close();
  }
}

async function startServer(project: TestProject, ports: PortLeases): Promise<void> {
  work = mkdtempSync(join(tmpdir(), "paddock-js-integration-"));
  const bin = join(work, "bin");
  const tools = join(work, "tools");
  for (const d of ["bin", "tools", "home", "config", "paddock"]) mkdirSync(join(work, d));
  const buildEnv = { ...process.env, CGO_ENABLED: "0" };
  const go = process.env.GO ?? "go";
  run(go, ["build", "-o", join(bin, "paddock"), "./cmd/paddock"], { env: buildEnv });
  run(go, ["build", "-tags", "fakeharness", "-o", join(bin, "paddockd"), "./cmd/paddockd"], { env: buildEnv });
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
    "node",
  ]) {
    const p = which(tool);
    if (p) symlinkSync(p, join(tools, tool));
  }
  const { baseUrl: providerUrl, roots } = await startProvider(work);
  const httpPort = await ports.reserve();
  const grpcPort = await ports.reserve();
  const pgPort = await ports.reserve();
  env = {
    PATH: `${bin}${delimiter}${tools}`,
    HOME: join(work, "home"),
    XDG_CONFIG_HOME: join(work, "config"),
    PADDOCK_DAEMON_BIN: join(bin, "paddockd"),
    SSL_CERT_FILE: roots,
  };
  for (const name of ["TMPDIR"]) {
    if (process.env[name]) env[name] = process.env[name];
  }
  const home = join(work, "paddock");
  run("scripts/server-config.sh", [
    join(home, "paddock-server.yaml"),
    String(httpPort),
    String(grpcPort),
    String(pgPort),
  ]);
  run(join(bin, "paddock"), ["server", "start", "--home", home], { env });
  const credentials = JSON.parse(readFileSync(join(work, "config/paddock/server/credentials"), "utf8")) as {
    credential: string;
    project: string;
  };
  project.provide("server", {
    baseUrl: `http://127.0.0.1:${httpPort}`,
    credential: credentials.credential,
    project: credentials.project,
    modelProvider: { baseUrl: providerUrl, apiKey: providerKey, models: providerModels },
  });
}

export async function teardown(): Promise<void> {
  if (work && env) {
    const home = join(work, "paddock");
    spawnSync(join(work, "bin/paddock"), ["server", "stop", "--home", home, "--yes"], { env, stdio: "inherit" });
  }
  await new Promise<void>((resolve) => (provider ? provider.close(() => resolve()) : resolve()));
  if (work) {
    const keep = process.env.PADDOCK_INTEGRATION_KEEP;
    if (keep) cpSync(join(work, "paddock/logs"), keep, { recursive: true });
    rmSync(work, { recursive: true, force: true });
  }
}
