// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import { errorReply, fakeAgent } from "@paddockai/wire/testing";
import type { Agent, AgentSandbox } from "../src/index.js";
import { caught, setup } from "./helpers.js";

const agent = fakeAgent;

describe("prj.agents", () => {
  it("posts the template as given, bare name, name@N or none, without resolving it", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/projects/{projectId}/agents", () => ({ body: agent() }));
    const agents = paddock.project("prj_1").agents;
    await agents.create({ template: "triage", metadata: { team: "a" } });
    await agents.create({ template: "triage@3", idleSleepSeconds: 0 });
    await agents.create({});
    await agents.create({ template: null });
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual(Array(4).fill("POST /projects/prj_1/agents"));
    expect(fake.requests.map((r) => r.body)).toEqual([
      { template: "triage", metadata: { team: "a" } },
      { template: "triage@3", idleSleepSeconds: 0 },
      {},
      { template: null },
    ]);
  });

  it("takes a config with only the fields it sets", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/projects/{projectId}/agents", () => ({ body: agent() }));
    await paddock.project("prj_1").agents.create({ config: { model: "claude-opus-5-5" } });
    expect(fake.requests[0]!.body).toEqual({ config: { model: "claude-opus-5-5" } });
  });

  it("takes each list by entry name, every entry as its set or setEnabled takes it", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/projects/{projectId}/agents", () => ({ body: agent() }));
    const config = {
      mcpServers: { github: { kind: "http" as const, url: "https://mcp.github.test" }, docs: { enabled: false } },
      plugins: { lint: { source: "acme/lint" } },
      skills: { review: { files: { "SKILL.md": "# Review" } } },
      marketplaces: { acme: { source: "acme/plugins" } },
    };
    await paddock.project("prj_1").agents.create({ template: "t@1", config });
    expect(fake.requests[0]!.body).toEqual({ template: "t@1", config });
    const never = () => {
      // @ts-expect-error a create's lists are by name, not arrays
      void paddock.project("prj_1").agents.create({ config: { mcpServers: [{ name: "github", enabled: false }] } });
    };
    expect(typeof never).toBe("function");
  });

  it("lists the project's agents with a page size", async () => {
    const { fake, paddock } = setup();
    fake.collection("/projects/{projectId}/agents", () => [agent()]);
    await paddock.project("prj_1").agents.list({ limit: 10 });
    expect(fake.requests[0]!.query).toEqual({ limit: "10" });
  });
});

describe("paddock.agent(id)", () => {
  it("maps get, update, delete and recreateSandbox to their routes", async () => {
    const { fake, paddock } = setup();
    fake.on("GET", "/agents/{agentId}", () => ({ body: agent() }));
    fake.on("PATCH", "/agents/{agentId}", () => ({ body: agent({ idleSleepSeconds: 900 }) }));
    fake.on("DELETE", "/agents/{agentId}", () => ({ status: 204 }));
    fake.on("POST", "/agents/{agentId}/sandbox/recreate", () => ({ status: 202 }));
    const agt = paddock.agent("agt_1");
    expect(await agt.get()).toEqual(agent());
    const updated = await agt.update({
      metadata: { team: null },
      sandboxProvider: "sbp_1",
      idleSleepSeconds: 900,
      selfEdit: false,
    });
    expect(updated.idleSleepSeconds).toBe(900);
    await expect(agt.recreateSandbox()).resolves.toBeUndefined();
    await expect(agt.delete()).resolves.toBeUndefined();
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual([
      "GET /agents/agt_1",
      "PATCH /agents/agt_1",
      "POST /agents/agt_1/sandbox/recreate",
      "DELETE /agents/agt_1",
    ]);
    expect(fake.requests[1]!.body).toEqual({
      metadata: { team: null },
      sandboxProvider: "sbp_1",
      idleSleepSeconds: 900,
      selfEdit: false,
    });
    for (const r of fake.requests.slice(1)) expect(r.headers["idempotency-key"]).toBeTruthy();
  });

  it("sends idleSleepSeconds null to remove the agent's own", async () => {
    const { fake, paddock } = setup();
    fake.on("PATCH", "/agents/{agentId}", () => ({ body: agent() }));
    await paddock.agent("agt_1").update({ idleSleepSeconds: null });
    expect(fake.requests[0]!.body).toEqual({ idleSleepSeconds: null });
  });

  it("exposes the recreate conflict not_lost", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/agents/{agentId}/sandbox/recreate", () => errorReply(409, "conflict", { reason: "not_lost" }));
    const err = await caught(paddock.agent("agt_1").recreateSandbox());
    expect(err).toMatchObject({ status: 409, code: "conflict", reason: "not_lost" });
    expect(fake.requests).toHaveLength(1);
  });

  it("types the agent's version and settings", () => {
    expectTypeOf<Agent["commit"]>().toEqualTypeOf<string>();
    expectTypeOf<Agent["selfEdit"]>().toEqualTypeOf<boolean>();
    expectTypeOf<Agent["template"]>().toEqualTypeOf<{ name: string; version: number; latest: number } | null>();
    expectTypeOf<Agent["sandbox"]>().toEqualTypeOf<AgentSandbox>();
    expectTypeOf<Agent["idleSleepSeconds"]>().toEqualTypeOf<number | null>();
  });
});
