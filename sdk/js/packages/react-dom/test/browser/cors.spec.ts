// SPDX-License-Identifier: Apache-2.0

import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { join } from "node:path";
import { buildSync } from "esbuild";
import { expect, test } from "@playwright/test";

const exposed = "Request-Id, Retry-After, Idempotent-Replayed, Content-Range, Content-Disposition, Accept-Ranges";

function listen(server: Server): Promise<string> {
  return new Promise((resolve) =>
    server.listen(0, "127.0.0.1", () => resolve(`http://127.0.0.1:${(server.address() as AddressInfo).port}`)),
  );
}

function api(expose: string): Server {
  return createServer((req, res) => {
    res.setHeader("Access-Control-Allow-Origin", "*");
    res.setHeader("Access-Control-Expose-Headers", expose);
    if (req.method === "OPTIONS") {
      res.setHeader("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS");
      res.setHeader(
        "Access-Control-Allow-Headers",
        "Authorization, Content-Type, Idempotency-Key, Paddock-Client, Range, Last-Event-ID",
      );
      res.writeHead(204).end();
      return;
    }
    res.writeHead(429, { "Content-Type": "application/json", "Retry-After": "7", "Request-Id": "req_test" });
    res.end(JSON.stringify({ error: { code: "rate_limited", message: "slow down", retryable: true } }));
  });
}

const bundle = buildSync({
  entryPoints: [join(import.meta.dirname, "client-app.ts")],
  absWorkingDir: join(import.meta.dirname, "..", ".."),
  bundle: true,
  write: false,
  format: "iife",
  target: "es2022",
}).outputFiles[0]!.text;

const servers: Server[] = [];
let origin = "";

test.beforeAll(async () => {
  const app = createServer((_req, res) => {
    res.writeHead(200, { "Content-Type": "text/html" }).end("<!doctype html><html><body></body></html>");
  });
  servers.push(app);
  origin = await listen(app);
});

test.afterAll(() => {
  for (const s of servers) s.close();
});

async function readRetryAfter(page: import("@playwright/test").Page, expose: string) {
  const server = api(expose);
  servers.push(server);
  const baseUrl = await listen(server);
  await page.goto(origin);
  await page.addScriptTag({ content: bundle });
  return page.evaluate((url) => window.readRetryAfter(url), baseUrl);
}

test("a cross-origin 429 gives the SDK its Retry-After", async ({ page }) => {
  expect(await readRetryAfter(page, exposed)).toEqual({ status: 429, code: "rate_limited", retryAfterMs: 7000 });
});

test("a browser hides a Retry-After the API does not expose", async ({ page }) => {
  const without = exposed.replace("Retry-After, ", "");
  expect(await readRetryAfter(page, without)).toEqual({ status: 429, code: "rate_limited", retryAfterMs: null });
});
