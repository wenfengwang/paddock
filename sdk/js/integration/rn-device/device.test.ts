// SPDX-License-Identifier: Apache-2.0

import { spawnSync } from "node:child_process";
import { mkdirSync, writeFileSync } from "node:fs";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { connect, createServer as createTcpServer, type Socket } from "node:net";
import { join } from "node:path";
import { expect, it } from "vitest";
import { paddock, server, template, unique } from "../test/helpers";
import { pattern, seeded } from "./app/src/bytes";

const appId = "ai.paddock.rndevice";
const hostPort = 8781;
const launchAttempts = 3;
const planTimeoutMs = 120_000;
const stallTimeoutMs = 300_000;

interface Driver {
  alias: string;
  launch(): void;
}

function run(cmd: string, args: string[]): void {
  const res = spawnSync(cmd, args, { encoding: "utf8", timeout: 120_000 });
  if (res.status !== 0) throw new Error(`${cmd} ${args.join(" ")} failed (${res.error ?? res.status}):\n${res.stderr}`);
}

const adb = process.env.ANDROID_HOME ? join(process.env.ANDROID_HOME, "platform-tools", "adb") : "adb";

const drivers: Record<string, Driver> = {
  android: {
    alias: "10.0.2.2",
    launch() {
      run(adb, ["shell", "am", "force-stop", appId]);
      run(adb, ["shell", "am", "start", "-W", "-n", `${appId}/.MainActivity`]);
    },
  },
  ios: {
    alias: "localhost",
    launch() {
      spawnSync("xcrun", ["simctl", "terminate", "booted", appId]);
      run("xcrun", ["simctl", "launch", "booted", appId]);
    },
  },
};

interface Report {
  name: string;
  ok: boolean;
  ms: number;
  error?: string;
}

interface Launch {
  id: string;
  planned: boolean;
  reports: Report[];
  names: string[] | null;
  progressAt: number;
}

function listen(s: Server | ReturnType<typeof createTcpServer>, port: number): Promise<number> {
  return new Promise((resolve, reject) => {
    s.once("error", reject);
    s.listen(port, "127.0.0.1", () => {
      const addr = s.address();
      resolve(typeof addr === "object" && addr ? addr.port : 0);
    });
  });
}

function body(req: IncomingMessage): Promise<Record<string, unknown>> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => resolve(chunks.length ? (JSON.parse(Buffer.concat(chunks).toString("utf8")) as never) : {}));
    req.on("error", reject);
  });
}

function json(res: ServerResponse, status: number, value: unknown): void {
  res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(value));
}

async function waitFor(ok: () => boolean, timeoutMs: number): Promise<boolean> {
  const deadline = Date.now() + timeoutMs;
  while (!ok()) {
    if (Date.now() > deadline) return false;
    await new Promise((r) => setTimeout(r, 250));
  }
  return true;
}

it("runs the device suite in the app on an emulator or a simulator", async () => {
  const platform = process.env.PADDOCK_RN_PLATFORM ?? "";
  const driver = drivers[platform];
  if (!driver) throw new Error(`PADDOCK_RN_PLATFORM is ${JSON.stringify(platform)}, not android or ios`);
  const out = process.env.PADDOCK_RN_OUT ?? join(process.cwd(), "rn-device-out");
  mkdirSync(out, { recursive: true });

  const { baseUrl, credential, project } = server();
  const upstreamPort = Number(new URL(baseUrl).port);
  const p = paddock();
  const ref = await template(p, project, unique("rn-device"));
  const seededAgent = p.agent((await p.project(project).agents.create({ template: ref })).id);
  await seededAgent.files.write(seeded.big.path, pattern(seeded.big.seed, seeded.big.size));
  await seededAgent.files.write(seeded.text.path, seeded.text.content);
  const { name, seed, size } = seeded.attachment;
  const sent = await seededAgent.sessions.create({
    message: { text: "seed", attachments: [{ name, data: pattern(seed, size) }] },
  });

  const sockets = new Map<Socket, Socket>();
  const proxied: { method: string; path: string }[] = [];
  const proxy = createTcpServer((client) => {
    const upstream = connect(upstreamPort, "127.0.0.1");
    sockets.set(client, upstream);
    const close = () => {
      sockets.delete(client);
      client.destroy();
      upstream.destroy();
    };
    client.on("data", (chunk: Buffer) => {
      for (const m of chunk.toString("latin1").matchAll(/(?:^|\r\n)([A-Z]+) (\S+) HTTP\/1\.[01]\r\n/g)) {
        proxied.push({ method: m[1] ?? "", path: m[2] ?? "" });
      }
    });
    client.pipe(upstream).pipe(client);
    for (const s of [client, upstream]) {
      s.on("error", close);
      s.on("close", close);
    }
  });
  const proxyPort = await listen(proxy, 0);
  const closed = createTcpServer();
  const closedPort = await listen(closed, 0);
  await new Promise((r) => closed.close(r));

  let launch: Launch = { id: "", planned: false, reports: [], names: null, progressAt: Date.now() };
  const lines: string[] = [];
  const log = (line: string) => {
    lines.push(`${new Date().toISOString()} ${line}`);
    console.log(`[${platform}] ${line}`);
  };
  const origin = (port: number) => `http://${driver.alias}:${port}`;
  const control = createServer((req, res) => {
    const url = new URL(req.url ?? "/", "http://host");
    void (async () => {
      const route = `${req.method} ${url.pathname}`;
      const fixture = /^GET \/fixtures\/(\d+)\/(\d+)$/.exec(route);
      if (fixture) {
        const data = pattern(Number(fixture[1]), Number(fixture[2]));
        res.writeHead(200, { "Content-Type": url.searchParams.get("type") ?? "application/octet-stream" }).end(data);
        return;
      }
      if (route === "GET /plan") {
        launch.planned = true;
        launch.progressAt = Date.now();
        log(`the app (${url.searchParams.get("platform")}) asked for the plan of ${launch.id}`);
        json(res, 200, {
          runId: launch.id,
          baseUrl: origin(upstreamPort),
          proxyUrl: origin(proxyPort),
          closedUrl: origin(closedPort),
          fixturesUrl: `${origin(hostPort)}/fixtures`,
          credential,
          projectId: project,
          template: ref,
          seeded: { agentId: seededAgent.id, sessionId: sent.session.id, messageId: sent.messageId },
        });
        return;
      }
      if (route === "POST /proxy/drop") {
        const dropped = sockets.size;
        for (const [client, upstream] of sockets) {
          client.resetAndDestroy();
          upstream.destroy();
        }
        log(`cut ${dropped} proxied connection(s)`);
        json(res, 200, { dropped });
        return;
      }
      if (route === "GET /proxy/requests") {
        json(res, 200, proxied);
        return;
      }
      const msg = await body(req);
      if (msg.runId !== launch.id) {
        json(res, 409, { error: `run ${String(msg.runId)} is not the current run ${launch.id}` });
        return;
      }
      launch.progressAt = Date.now();
      if (route === "POST /report") {
        const r = msg as unknown as Report;
        launch.reports.push(r);
        log(`${r.ok ? "PASS" : "FAIL"} ${r.name} (${r.ms} ms)${r.error ? `\n${r.error}` : ""}`);
      } else if (route === "POST /done") {
        launch.names = msg.names as string[];
        log(`the app finished ${launch.names.length} cases`);
      } else if (route === "POST /log") {
        log(`app: ${String(msg.line)}`);
      } else {
        json(res, 404, { error: route });
        return;
      }
      json(res, 200, null);
    })().catch((e: unknown) => json(res, 500, { error: String(e) }));
  });
  await listen(control, hostPort);

  try {
    for (let attempt = 1; attempt <= launchAttempts; attempt++) {
      launch = { id: unique("run"), planned: false, reports: [], names: null, progressAt: Date.now() };
      log(`launching ${appId}, attempt ${attempt} of ${launchAttempts}, run ${launch.id}`);
      driver.launch();
      if (await waitFor(() => launch.planned, planTimeoutMs)) break;
      log(`the app did not ask for the plan in ${planTimeoutMs} ms`);
    }
    if (launch.planned) {
      await waitFor(() => launch.names !== null || Date.now() - launch.progressAt > stallTimeoutMs, Infinity);
    }
  } finally {
    writeFileSync(
      join(out, "results.json"),
      JSON.stringify({ platform, run: launch.id, names: launch.names, reports: launch.reports }, null, 2),
    );
    writeFileSync(join(out, "host.log"), lines.join("\n") + "\n");
    for (const [client, upstream] of sockets) {
      client.destroy();
      upstream.destroy();
    }
    await Promise.all([proxy, control].map((s) => new Promise((r) => s.close(r))));
  }

  expect(launch.planned, `the app never asked for the plan in ${launchAttempts} launches`).toBe(true);
  expect(launch.names, `the app stopped reporting for ${stallTimeoutMs} ms`).not.toBeNull();
  const reported = new Set(launch.reports.map((r) => r.name));
  expect((launch.names ?? []).filter((n) => !reported.has(n))).toEqual([]);
  expect(launch.reports.filter((r) => !r.ok).map((r) => `${r.name}: ${r.error}`)).toEqual([]);
});
