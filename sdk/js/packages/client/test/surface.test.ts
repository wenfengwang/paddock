// SPDX-License-Identifier: Apache-2.0

import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, expectTypeOf, it, vi } from "vitest";
import type { ClientToken, TokenScope } from "@paddockai/wire";
import { FakeServer } from "@paddockai/wire/testing";
import * as client from "../src/index.js";
import { PaddockClient, type AgentHandle, type SessionHandle } from "../src/index.js";

describe("the client's handles", () => {
  it("have exactly the client subset of sdk-design section 2.0", () => {
    expectTypeOf<AgentHandle>().toHaveProperty("get");
    expectTypeOf<AgentHandle>().toHaveProperty("watch");
    expectTypeOf<AgentHandle>().toHaveProperty("models");
    for (const m of ["create", "list", "watch", "follow"] as const)
      expectTypeOf<AgentHandle["sessions"]>().toHaveProperty(m);
    for (const m of ["list", "read", "readStream", "write", "delete", "watch"] as const) {
      expectTypeOf<AgentHandle["files"]>().toHaveProperty(m);
    }
    for (const m of ["open", "list", "get", "close", "attach"] as const) {
      expectTypeOf<AgentHandle["terminals"]>().toHaveProperty(m);
    }
    expectTypeOf<AgentHandle>().not.toHaveProperty("exec");
    expectTypeOf<AgentHandle>().not.toHaveProperty("update");
    expectTypeOf<AgentHandle>().not.toHaveProperty("delete");
    expectTypeOf<AgentHandle>().not.toHaveProperty("recreateSandbox");
    expectTypeOf<AgentHandle>().not.toHaveProperty("commits");
    expectTypeOf<AgentHandle>().not.toHaveProperty("definition");
    expectTypeOf<AgentHandle>().not.toHaveProperty("inbox");
    expectTypeOf<AgentHandle>().not.toHaveProperty("secrets");
    expectTypeOf<AgentHandle>().not.toHaveProperty("config");
    expectTypeOf<AgentHandle>().not.toHaveProperty("tokens");
    expectTypeOf<AgentHandle>().not.toHaveProperty("events");

    for (const m of ["get", "view", "update", "delete", "send", "stop", "compact", "answer", "history"] as const) {
      expectTypeOf<SessionHandle>().toHaveProperty(m);
    }
    for (const m of [
      "getTurn",
      "getThread",
      "getTask",
      "threads",
      "tasks",
      "watch",
      "readAttachment",
      "config",
    ] as const) {
      expectTypeOf<SessionHandle>().toHaveProperty(m);
    }
    expectTypeOf<SessionHandle>().not.toHaveProperty("events");
    expectTypeOf<SessionHandle>().not.toHaveProperty("live");
    type Opts<F extends (...a: never[]) => unknown> = NonNullable<Parameters<F>[number]>;
    expectTypeOf<Opts<SessionHandle["send"]>>().not.toHaveProperty("author");
    expectTypeOf<Opts<SessionHandle["update"]>>().not.toHaveProperty("author");
    expectTypeOf<Opts<SessionHandle["delete"]>>().not.toHaveProperty("author");
    expectTypeOf<Opts<SessionHandle["config"]["plugins"]["remove"]>>().not.toHaveProperty("author");
    expectTypeOf<Opts<AgentHandle["sessions"]["create"]>>().not.toHaveProperty("author");
    expectTypeOf<Opts<AgentHandle["files"]["write"]>>().not.toHaveProperty("author");
    expectTypeOf<typeof client>().not.toHaveProperty("AuthorOption");
    expectTypeOf<PaddockClient>().not.toHaveProperty("projects");
    expectTypeOf<PaddockClient>().not.toHaveProperty("project");
  });

  it("exports no events and no tokens", () => {
    expect(Object.keys(client)).not.toContain("Events");
    expect(Object.keys(client)).not.toContain("SessionEvents");
    expect(Object.keys(client)).not.toContain("Tokens");
    expectTypeOf<typeof client>().not.toHaveProperty("Events");
    expectTypeOf<typeof client>().not.toHaveProperty("Tokens");
  });

  it("exports the handles, List and Exec as types only, and none of the generated internals", () => {
    for (const name of ["AgentHandle", "ClientAgentHandle", "SessionHandle", "List", "Exec"])
      expect(Object.keys(client)).not.toContain(name);
    expectTypeOf<typeof client>().not.toHaveProperty("AgentHandle");
    expectTypeOf<typeof client>().not.toHaveProperty("SessionHandle");
    expectTypeOf<typeof client>().not.toHaveProperty("List");
    expectTypeOf<typeof client>().not.toHaveProperty("Exec");
    // @ts-expect-error not exported
    expectTypeOf<client.paths>().toBeUnknown();
    // @ts-expect-error not exported
    expectTypeOf<client.components>().toBeUnknown();
    // @ts-expect-error not exported
    expectTypeOf<client.operations>().toBeUnknown();
    // @ts-expect-error not exported
    expectTypeOf<client.webhooks>().toBeUnknown();
    expectTypeOf<client.InboxEntry>().toHaveProperty("name");
  });

  it("asks for the session scope on a session handle and the agent scope on an agent handle", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/sessions/{sessionId}/view", () => ({ body: {} }));
    fake.on("GET", "/sessions/{sessionId}", () => ({ body: {} }));
    fake.on("DELETE", "/sessions/{sessionId}", () => ({ status: 204 }));
    const token = vi.fn(async (scope: TokenScope) => ({ token: JSON.stringify(scope) }) as ClientToken);
    const c = new PaddockClient({ token, baseUrl: fake.baseUrl, fetch: fake.fetch });
    await c.session("ses_1").view();
    await c.agent("agt_1").session("ses_1").get();
    await c.session("ses_2").delete();
    expect(token.mock.calls).toEqual([[{ sessionId: "ses_1" }], [{ agentIds: ["agt_1"] }], [{ sessionId: "ses_2" }]]);
  });

  it("has no project-level reads", () => {
    expectTypeOf<PaddockClient>().not.toHaveProperty("sessions");
    expectTypeOf<PaddockClient>().not.toHaveProperty("models");
    expectTypeOf<PaddockClient>().not.toHaveProperty("usage");
    expectTypeOf<TokenScope>().toEqualTypeOf<{ sessionId: string } | { agentIds: string[] }>();
  });
});

describe("an agent's model catalog", () => {
  it("asks for the agent's scope and reads the agent's route", async () => {
    const fake = new FakeServer();
    const model: client.Model = {
      name: "acme/custom",
      provider: "acme",
      scope: "project",
      contextWindow: null,
      maxInputTokens: null,
      maxOutputTokens: null,
      efforts: [],
      defaultEffort: null,
      speeds: null,
      harnesses: ["claude-code"],
    };
    fake.on("GET", "/agents/{agentId}/models", () => ({ body: { data: [model], nextCursor: null } }));
    const token = vi.fn(async (scope: TokenScope) => ({ token: JSON.stringify(scope) }) as ClientToken);
    const c = new PaddockClient({ token, baseUrl: fake.baseUrl, fetch: fake.fetch });
    const page = await c.agent("agt_1").models({ limit: 2 });
    expect(page.data).toEqual([model]);
    expect(token.mock.calls).toEqual([[{ agentIds: ["agt_1"] }]]);
    expect(fake.requests.map((r) => `${r.method} ${r.path}${r.search}`)).toEqual(["GET /agents/agt_1/models?limit=2"]);
  });
});

describe("an agent's harnesses", () => {
  it("asks for the agent's scope and reads the agent's route", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/harnesses", () => ({
      body: {
        harnesses: [
          {
            harness: "claude-code",
            commands: [{ name: "review", description: null, argumentHint: null, scope: "plugin" }],
            subagents: [{ name: "Explore", description: null }],
            checkedAt: "2026-12-09T10:00:00.000Z",
          },
          { harness: "codex", commands: null, subagents: null, checkedAt: null },
        ],
      },
    }));
    const token = vi.fn(async (scope: TokenScope) => ({ token: JSON.stringify(scope) }) as ClientToken);
    const c = new PaddockClient({ token, baseUrl: fake.baseUrl, fetch: fake.fetch });
    const got = await c.agent("agt_1").harnesses();
    expect(got.harnesses[0]?.subagents?.map((s) => s.name)).toEqual(["Explore"]);
    expect(got.harnesses[0]?.commands?.map((s) => s.name)).toEqual(["review"]);
    expect(got.harnesses[1]?.checkedAt).toBeNull();
    expect(token.mock.calls).toEqual([[{ agentIds: ["agt_1"] }]]);
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual(["GET /agents/agt_1/harnesses"]);
  });
});

describe("an agent's session list", () => {
  it("asks for the agent's scope and reads the agent's route", async () => {
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}/sessions", () => ({ body: { data: [], nextCursor: null } }));
    const token = vi.fn(async (scope: TokenScope) => ({ token: JSON.stringify(scope) }) as ClientToken);
    const c = new PaddockClient({ token, baseUrl: fake.baseUrl, fetch: fake.fetch });
    await c.agent("agt_1").sessions.list({ order: "lastActivityAt" });
    expect(token.mock.calls).toEqual([[{ agentIds: ["agt_1"] }]]);
    expect(fake.requests.map((r) => `${r.method} ${r.path}${r.search}`)).toEqual([
      "GET /agents/agt_1/sessions?order=lastActivityAt",
    ]);
  });
});

describe("the browser build", () => {
  it("imports nothing Node-only in the built ESM and CJS bundles", () => {
    const dist = new URL("../dist/", import.meta.url).pathname;
    const bundles = readdirSync(dist).filter((f) => f.endsWith(".js") || f.endsWith(".cjs"));
    expect(bundles.some((f) => f.endsWith(".js"))).toBe(true);
    expect(bundles.some((f) => f.endsWith(".cjs"))).toBe(true);
    const builtins =
      "node:[^\"']+|fs|path|os|child_process|crypto|stream|http|https|http2|net|tls|dns|buffer|events|url|util|zlib|worker_threads|perf_hooks|async_hooks|readline|vm";
    const nodeOnly = new RegExp(
      `(?:\\bfrom\\s*|\\bimport\\s*\\(\\s*|\\brequire\\s*\\(\\s*|\\bimport\\s+)["'](?:${builtins})(?:/[^"']*)?["']`,
    );
    const offenders = bundles.filter((f) => nodeOnly.test(readFileSync(join(dist, f), "utf8")));
    expect(offenders).toEqual([]);
  });
});
