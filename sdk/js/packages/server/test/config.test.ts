// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import type { FakeServer } from "@paddockai/wire/testing";
import type { AuthorOption, ConfigEntries, ConfigHandle, ConfigLayers, WriteOptions } from "../src/index.js";
import { setup } from "./helpers.js";

const layers = { agent: {}, session: null, merged: {} } as unknown as ConfigLayers;

function routes(fake: FakeServer, base: string): void {
  for (const method of ["GET", "PATCH"]) fake.on(method, `${base}/config`, () => ({ body: layers }));
}

async function exercise(config: ConfigHandle<WriteOptions>, o?: WriteOptions & { resetSessions?: boolean }) {
  await config.get();
  await config.update({ model: "claude-opus-5-5", env: null }, o);
  await config.mcpServers.set("github", { kind: "http", url: "https://mcp.github.test" }, o);
  await config.mcpServers.remove("github", o);
  await config.mcpServers.setEnabled("github", false, o);
  await config.plugins.set("lint", { source: "acme/lint" }, o);
  await config.plugins.remove("lint", o);
  await config.plugins.setEnabled("lint", true, o);
  await config.skills.set("review", { files: { "SKILL.md": "# Review" } }, o);
  await config.skills.remove("review", o);
  await config.skills.setEnabled("review", false, o);
  await config.marketplaces.set("acme", { source: "acme/plugins" }, o);
  await config.marketplaces.remove("acme", o);
}

const bodies = [
  undefined,
  { model: "claude-opus-5-5", env: null },
  { mcpServers: { github: { kind: "http", url: "https://mcp.github.test" } } },
  { mcpServers: { github: null } },
  { mcpServers: { github: { enabled: false } } },
  { plugins: { lint: { source: "acme/lint" } } },
  { plugins: { lint: null } },
  { plugins: { lint: { enabled: true } } },
  { skills: { review: { files: { "SKILL.md": "# Review" } } } },
  { skills: { review: null } },
  { skills: { review: { enabled: false } } },
  { marketplaces: { acme: { source: "acme/plugins" } } },
  { marketplaces: { acme: null } },
];

function checkSent(fake: FakeServer, base: string): void {
  const [get, patch] = [`GET ${base}/config`, `PATCH ${base}/config`];
  expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual([get, ...Array<string>(12).fill(patch)]);
  expect(fake.requests.map((r) => r.body)).toEqual(bodies);
}

describe("agt.config and ses.config", () => {
  it("makes each agent method a change by name of the one route, with resetSessions only when true", async () => {
    const { fake, paddock } = setup();
    routes(fake, "/agents/{agentId}");
    const agt = paddock.agent("agt_1");
    await exercise(agt.config as unknown as ConfigHandle<WriteOptions>);
    checkSent(fake, "/agents/agt_1");
    expect(fake.requests.every((r) => !("resetSessions" in r.query))).toBe(true);
    for (const r of fake.requests.slice(1)) expect(r.headers["idempotency-key"]).toBeTruthy();

    fake.requests.length = 0;
    await exercise(agt.config as unknown as ConfigHandle<WriteOptions>, { resetSessions: true });
    expect(fake.requests.slice(1).map((r) => r.query)).toEqual(Array(12).fill({ resetSessions: "true" }));
    fake.requests.length = 0;
    await agt.config.update({ model: "m" }, { resetSessions: false });
    expect(fake.requests[0]!.query).toEqual({});
  });

  it("makes each session method a change by name of the one route, with no resetSessions", async () => {
    const { fake, paddock } = setup();
    routes(fake, "/sessions/{sessionId}");
    const ses = paddock.session("ses_1");
    await exercise(ses.config, { resetSessions: true } as WriteOptions);
    checkSent(fake, "/sessions/ses_1");
    expect(fake.requests.every((r) => Object.keys(r.query).length === 0)).toBe(true);
  });

  it("sends the author of a removal in the Paddock-Author header", async () => {
    const { fake, paddock } = setup();
    routes(fake, "/sessions/{sessionId}");
    await paddock.session("ses_1").config.plugins.remove("lint", { author: { id: "u1" } });
    expect(fake.requests[0]!.headers["paddock-author"]).toBe('{"id":"u1","name":null}');
    expect(fake.requests[0]!.body).toEqual({ plugins: { lint: null } });
  });

  it("types marketplaces without setEnabled and session writes without resetSessions", () => {
    const { paddock } = setup();
    const agt = paddock.agent("agt_1");
    const ses = paddock.session("ses_1");
    expectTypeOf(agt.config.marketplaces).not.toHaveProperty("setEnabled");
    expectTypeOf(ses.config.marketplaces).not.toHaveProperty("setEnabled");
    expectTypeOf(agt.config.mcpServers).toHaveProperty("setEnabled");
    expectTypeOf(ses.config.marketplaces).toEqualTypeOf<
      ConfigEntries<{ source: string }, WriteOptions & AuthorOption>
    >();
    const never = () => {
      // @ts-expect-error marketplaces have no switch
      void agt.config.marketplaces.setEnabled("acme", true);
      // @ts-expect-error a write of a session's own config takes no resetSessions
      void ses.config.update({ model: "m" }, { resetSessions: true });
      // @ts-expect-error an entry write of a session's own config takes no resetSessions
      void ses.config.mcpServers.remove("github", { resetSessions: true });
      void agt.config.mcpServers.remove("github", { resetSessions: true });
    };
    expect(typeof never).toBe("function");
  });

  it("types the entry inputs' required fields and the MCP server union on kind", () => {
    const { paddock } = setup();
    const config = paddock.agent("agt_1").config;
    const never = () => {
      // @ts-expect-error a stdio server requires command
      void config.mcpServers.set("github", { kind: "stdio" });
      // @ts-expect-error an http server requires url
      void config.mcpServers.set("docs", { kind: "http" });
      // @ts-expect-error a stdio server has no url
      void config.mcpServers.set("github", { kind: "stdio", command: "npx", url: "https://x.test" });
      // @ts-expect-error a skill requires files
      void config.skills.set("review", {});
      // @ts-expect-error a plugin requires source, null for the harness's default
      void config.plugins.set("lint", {});
      void config.plugins.set("lint", { source: null });
      void config.mcpServers.set("github", { kind: "stdio", command: "npx", args: ["-y"] });
    };
    expect(typeof never).toBe("function");
  });
});
