// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { Paddock, type Event } from "@paddockai/server";
import {
  agent,
  bundle,
  caught,
  client,
  droppingOnce,
  eventually,
  paddock,
  server,
  template,
  unique,
  until,
  mint,
} from "./helpers";

async function modelProvider(p: Paddock, projectId: string, name: string, models = ["m1", "m2"]) {
  const mp = server().modelProvider;
  return await p.project(projectId).modelProviders.create({
    name,
    protocols: ["anthropic"],
    baseUrl: mp.baseUrl,
    apiKey: mp.apiKey,
    models,
  });
}

describe("projects", () => {
  it("creates, reads, lists and renames a project", async () => {
    const p = paddock();
    const created = await p.projects.create({ name: unique("prj") });
    expect(await p.project(created.id).get()).toEqual(created);
    expect((await p.projects.list().all()).map((x) => x.id)).toContain(created.id);
    const renamed = await p.project(created.id).update({ name: "renamed" });
    expect(renamed).toMatchObject({ id: created.id, name: "renamed" });
    expect((await caught(p.projects.create({ name: "" }))).details).toMatchObject({ field: "name" });
    await p.project(created.id).delete();
  });

  it("deletes only an empty project, naming each kind it holds, and leaves the key working", async () => {
    const p = paddock();
    const prj = await p.projects.create({ name: unique("full") });
    const h = p.project(prj.id);
    const ref = await template(p, prj.id, "kept");
    const agt = await h.agents.create({ template: ref });
    await modelProvider(p, prj.id, "byok");
    const full = await caught(p.project(prj.id).delete());
    expect(full).toMatchObject({ status: 409, code: "conflict", reason: "project_not_empty" });
    expect([...(full.details.contents as string[])].sort()).toEqual(["agents", "modelProviders", "templates"].sort());
    await p.agent(agt.id).delete();
    await h.templates.delete("kept");
    await h.modelProviders.delete("byok");
    await p.project(prj.id).delete();
    expect((await caught(p.project(prj.id).get())).status).toBe(404);
    expect((await caught(h.templates.createVersion("late", { bundle: bundle("late") }))).status).toBe(404);
    expect((await p.project(server().project).get()).id).toBe(server().project);
  });

  it("orders a create racing a delete: either the delete is 409 or the create is 404", async () => {
    const p = paddock();
    for (let i = 0; i < 5; i++) {
      const prj = await p.projects.create({ name: unique("race") });
      const [del, add] = await Promise.allSettled([
        p.project(prj.id).delete(),
        p.project(prj.id).templates.createVersion("t", { bundle: bundle("t") }),
      ]);
      if (del.status === "fulfilled") {
        expect(add.status).toBe("rejected");
        expect((add as PromiseRejectedResult).reason).toMatchObject({ status: 404 });
      } else {
        expect(del.reason).toMatchObject({ status: 409, reason: "project_not_empty" });
        await p.project(prj.id).templates.delete("t");
        await p.project(prj.id).delete();
      }
    }
  });
});

describe("credentials", () => {
  it("refuses a credential the plugin does not accept with 401, and a client token on the deployment-credential routes with 403", async () => {
    const bad = paddock({ credential: "not-the-deployment-secret", maxRetries: 0 });
    expect((await caught(bad.project(server().project).get())).status).toBe(401);
    const p = paddock();
    const id = await agent(p);
    const token = await mint(p, id, { author: { id: "u1" }, grants: ["sessions:send"] });
    const asToken = paddock({ credential: token.token, maxRetries: 0 });
    const h = asToken.project(server().project);
    const a = asToken.agent(id);
    const calls: Array<() => PromiseLike<unknown>> = [
      () => asToken.projects.list(),
      () => h.templates.list(),
      () => h.modelProviders.list(),
      () => h.sandboxProviders.list(),
      () => a.secrets.list(),
      () => a.config.get(),
      () => h.tokens.create({ agents: [id], author: { id: "u1" }, grants: [] }),
      () => a.events.list(),
    ];
    for (const call of calls) {
      expect((await caught(Promise.resolve().then(call))).status).toBe(403);
    }
    const stream = a.events.stream();
    expect(await until(stream, () => false, 30_000).catch((e: unknown) => e)).toMatchObject({ status: 403 });
  });
});

describe("sandbox providers", () => {
  it("lists the deployment's instance first, read-only", async () => {
    const h = paddock().project(server().project);
    const [first] = await h.sandboxProviders.list().all();
    expect(first).toMatchObject({ id: "local", kind: "local", scope: "deployment", default: true, createdAt: null });
    expect(await h.sandboxProviders.get("local")).toEqual(first);
    expect((await caught(h.sandboxProviders.delete("local"))).status).toBe(403);
    expect((await caught(h.sandboxProviders.update("local", { kind: "local" } as never))).status).toBe(403);
  });

  it("refuses a remote instance that a paddock server on loopback cannot serve, and stores nothing", async () => {
    const p = paddock();
    const h = p.project(server().project);
    const before = (await h.sandboxProviders.list().all()).length;
    const refused = await caught(
      h.sandboxProviders.create({
        name: unique("e2b"),
        kind: "e2b",
        config: { apiKey: "e2b_secret_1", image: "base" },
      }),
    );
    expect(refused).toMatchObject({ status: 400, code: "invalid_request", details: { field: "gateway.public_addr" } });
    expect(JSON.stringify(refused)).not.toContain("e2b_secret_1");
    const missing = await caught(
      h.sandboxProviders.create({ name: unique("ib"), kind: "instabox", config: { apiKey: "ib" } } as never),
    );
    expect(missing).toMatchObject({ status: 400, details: { field: "config.image" } });
    expect((await h.sandboxProviders.list().all()).length).toBe(before);
  });
});

describe("model providers", () => {
  it("creates a provider with a key preview, and refuses deleting one a template or an agent uses", async () => {
    const p = paddock();
    const prj = server().project;
    const h = p.project(prj);
    const byTpl = unique("bytpl").replace(/-/g, "");
    const created = await modelProvider(p, prj, byTpl);
    expect(created).toMatchObject({ name: byTpl, protocols: ["anthropic"], status: "ok", lastError: null });
    expect(created.keyPreview).not.toBe(server().modelProvider.apiKey);
    expect(JSON.stringify(created)).not.toContain(server().modelProvider.apiKey);
    expect(created.models.map((m) => m.id)).toEqual(["m1", "m2"]);
    const ref = await template(p, prj, unique("uses"), { model: `${byTpl}/m1` });
    const byTemplate = await caught(h.modelProviders.delete(byTpl));
    expect(byTemplate).toMatchObject({
      status: 409,
      reason: "model_in_use",
      retryable: false,
      details: { template: ref },
    });
    expect((await caught(h.modelProviders.update(byTpl, { models: ["m2"] }))).reason).toBe("model_in_use");

    const byAgent = unique("byagent").replace(/-/g, "");
    await modelProvider(p, prj, byAgent);
    const id = await agent(p);
    await p.agent(id).config.update({ model: `${byAgent}/m1` });
    expect(await caught(h.modelProviders.delete(byAgent))).toMatchObject({
      status: 409,
      reason: "model_in_use",
      details: { agentId: id },
    });
    await p.agent(id).delete();
    await h.modelProviders.delete(byAgent);
  });
});

describe("templates", () => {
  it("deletes a template without its agents, and never reuses a deleted version's number", async () => {
    const p = paddock();
    const prj = server().project;
    const h = p.project(prj);
    const name = unique("tpl");
    await template(p, prj, name);
    const v2 = await template(p, prj, name);
    expect(v2).toBe(`${name}@2`);
    const agt = await h.agents.create({ template: `${name}@1` });
    expect(agt.template).toEqual({ name, version: 1, latest: 2 });
    await h.templates.deleteVersion(name, 2);
    expect(await template(p, prj, name)).toBe(`${name}@3`);
    expect((await p.agent(agt.id).get()).template).toEqual({ name, version: 1, latest: 3 });
    await h.templates.delete(name);
    expect((await caught(h.templates.get(name))).status).toBe(404);
    expect((await p.agent(agt.id).get()).template).toEqual({ name, version: 1, latest: 1 });
  });
});

describe("agents", () => {
  it("has a live version, and changes itself unless the developer says no", async () => {
    const p = paddock();
    const h = p.project(server().project);
    const free = await h.agents.create({});
    expect(free).toMatchObject({ template: null, selfEdit: true });
    expect(free.commit).toMatch(/^[0-9a-f]{40}$/);
    const fixed = await h.agents.create({ selfEdit: false });
    expect(fixed.selfEdit).toBe(false);
    expect((await p.agent(fixed.id).update({ selfEdit: true })).selfEdit).toBe(true);
    expect((await p.agent(fixed.id).get()).selfEdit).toBe(true);
    expect(await caught(p.agent(fixed.id).update({ selfEdit: null as never }))).toMatchObject({
      status: 400,
      details: { field: "selfEdit" },
    });
  });

  it("reads the sandbox, and takes idleSleepSeconds at the create and by an update over the instance's", async () => {
    const p = paddock();
    const h = p.project(server().project);
    const ref = await template(p, server().project, unique("idle"));
    const plain = await h.agents.create({ template: ref });
    expect(plain.idleSleepSeconds).toBeNull();
    expect(plain).toMatchObject({
      sandboxProvider: "local",
      sandbox: { state: "sleeping", provider: "local", scope: "deployment", holds: null },
    });
    const instanceDefault = plain.sandbox.idleSleepSeconds;

    const own = await h.agents.create({ template: ref, idleSleepSeconds: 900 });
    expect(own.idleSleepSeconds).toBe(900);
    expect(own.sandbox.idleSleepSeconds).toBe(900);
    const updated = await p.agent(own.id).update({ idleSleepSeconds: 1200 });
    expect(updated).toMatchObject({ idleSleepSeconds: 1200, sandbox: { idleSleepSeconds: 1200 } });
    expect((await p.agent(own.id).get()).sandbox.idleSleepSeconds).toBe(1200);
    const reset = await p.agent(own.id).update({ idleSleepSeconds: null });
    expect(reset).toMatchObject({ idleSleepSeconds: null, sandbox: { idleSleepSeconds: instanceDefault } });
    expect((await p.agent(own.id).update({ idleSleepSeconds: 0 })).sandbox.idleSleepSeconds).toBe(0);
    for (const bad of [299, 86401, -1]) {
      expect(await caught(p.agent(own.id).update({ idleSleepSeconds: bad }))).toMatchObject({
        status: 400,
        details: { field: "idleSleepSeconds" },
      });
      expect((await caught(h.agents.create({ template: ref, idleSleepSeconds: bad }))).status).toBe(400);
    }
  });

  it("requires a value for every secret the template lists", async () => {
    const p = paddock();
    const prj = server().project;
    const ref = await template(p, prj, unique("sec"), { extra: "secrets:\n  - name: API_TOKEN\n    description: d\n" });
    const missing = await caught(p.project(prj).agents.create({ template: ref }));
    expect(missing).toMatchObject({ status: 400 });
    expect(missing.details.missing).toEqual(["API_TOKEN"]);
    await p.project(prj).agents.create({ template: ref, secrets: { API_TOKEN: { value: "t1" } } });
  });
});

describe("secrets", () => {
  it("sets, lists and deletes secrets with no value in any read, and injects plain ones", async () => {
    const p = paddock();
    const prj = server().project;
    const ref = await template(p, prj, unique("sec"), { extra: "secrets:\n  - name: LISTED\n    description: d\n" });
    const agt = await p.project(prj).agents.create({ template: ref, secrets: { LISTED: { value: "listed-value" } } });
    const a = p.agent(agt.id);
    const set = await a.secrets.set("EXTRA", { value: "extra-value-123" });
    expect(set).toMatchObject({ name: "EXTRA", hosts: null });
    const listed = await a.secrets.list().all();
    expect(listed.map((s) => s.name)).toEqual(["EXTRA", "LISTED"]);
    expect(JSON.stringify(listed)).not.toMatch(/listed-value|extra-value-123/);
    const out = await a.exec.run({ command: ["sh", "-c", 'printf %s "$EXTRA"'] });
    expect(out.stdout).toBe("extra-value-123");
    expect(JSON.stringify(await a.get())).not.toContain("extra-value-123");
    const ses = await a.sessions.create({ message: { text: "hello" } });
    const live = await eventually(
      async () => (await p.session(ses.session.id).view({ turns: 1 })).live,
      (l) => l?.facts.env != null && "EXTRA" in l.facts.env,
    );
    expect(live!.facts.env!.EXTRA).toBeNull();
    expect(live!.facts.env!.LISTED).toBeNull();
    expect(JSON.stringify(live)).not.toMatch(/listed-value|extra-value-123/);
    await a.secrets.delete("EXTRA");
    await a.secrets.delete("LISTED");
    expect(await a.secrets.list().all()).toEqual([]);
    expect(await caught(a.secrets.delete("LISTED"))).toMatchObject({ status: 404 });
  });
});

describe("config", () => {
  const stdio = { kind: "stdio" as const, command: "mcp-a" };

  async function setup() {
    const p = paddock();
    const id = await agent(p);
    const created = await p.agent(id).sessions.create({});
    return { p, a: p.agent(id), s: p.session(created.session.id), id };
  }

  it("commits each write of the agent's config, and keeps a session's enabled-only entry on the agent's entry", async () => {
    const { a, s } = await setup();
    const changes = async () =>
      (await s.view()).markers
        .map((m) => m.type)
        .filter((type) => type === "agent.commit.accepted" || type === "session.config.updated");
    const before = (await changes()).length;
    await a.config.mcpServers.set("tools", stdio);
    await a.config.update({ model: "claude-opus-5-5" });
    await s.config.update({ effort: "low" });
    const made = await eventually(changes, (kinds) => kinds.length >= before + 3);
    expect(made.slice(before)).toEqual(["agent.commit.accepted", "agent.commit.accepted", "session.config.updated"]);

    const off = await s.config.mcpServers.setEnabled("tools", false);
    expect(off.session?.mcpServers).toEqual([{ name: "tools", enabled: false }]);
    expect(off.merged.mcpServers).toEqual([
      expect.objectContaining({ name: "tools", command: "mcp-a", enabled: false }),
    ]);
    await a.config.mcpServers.set("tools", { ...stdio, command: "mcp-b" });
    expect((await s.config.get()).merged.mcpServers).toEqual([
      expect.objectContaining({ name: "tools", command: "mcp-b", enabled: false }),
    ]);
    await s.config.mcpServers.remove("tools");
    expect((await s.config.get()).merged.mcpServers).toEqual([
      expect.objectContaining({ name: "tools", enabled: true }),
    ]);
    await s.config.mcpServers.setEnabled("tools", false);
    await a.config.mcpServers.remove("tools");
    expect((await s.config.get()).merged.mcpServers).toEqual([]);
  });

  it("resetSessions clears the sessions' own values and entries, and a plain write keeps them", async () => {
    const { a, s } = await setup();
    await a.config.mcpServers.set("tools", stdio);
    await s.config.mcpServers.setEnabled("tools", false);
    await a.config.mcpServers.set("tools", { ...stdio, command: "mcp-b" });
    expect((await s.config.get()).session?.mcpServers).toEqual([{ name: "tools", enabled: false }]);
    await a.config.mcpServers.set("tools", { ...stdio, command: "mcp-c" }, { resetSessions: true });
    const cleared = await s.config.get();
    expect(cleared.session?.mcpServers ?? []).toEqual([]);
    expect(cleared.merged.mcpServers).toEqual([
      expect.objectContaining({ name: "tools", command: "mcp-c", enabled: true }),
    ]);
    await s.config.update({ model: "claude-haiku-5-5" });
    await a.config.update({ effort: "high" });
    expect((await s.config.get()).merged.model).toBe("claude-haiku-5-5");
    await a.config.update({ model: "claude-opus-5-5" });
    expect((await s.config.get()).merged.model).toBe("claude-haiku-5-5");
    await a.config.update({ model: "claude-sonnet-5-5" }, { resetSessions: true });
    const layers = await s.config.get();
    expect(layers.session?.model).toBeNull();
    expect(layers.merged.model).toBe("claude-sonnet-5-5");
  });
});

describe("tokens and grants", () => {
  it("mints a token with its grants and author, and refuses files and terminal on a narrowed one and an old grant name", async () => {
    const p = paddock();
    const id = await agent(p);
    const ses = await p.agent(id).sessions.create({});
    const token = await mint(p, id, {
      author: { id: "usr_1", name: "Ann" },
      grants: ["sessions:send", "files:read"],
      ttlSeconds: 600,
    });
    expect(token).toMatchObject({
      projectId: server().project,
      agents: [id],
      session: null,
      grants: ["sessions:send", "files:read"],
    });
    expect(token.author).toMatchObject({ kind: "user", id: "usr_1" });
    expect(Date.parse(token.expiresAt) - Date.now()).toBeLessThanOrEqual(600_000);
    for (const grant of ["files:read", "files:write", "terminal"] as const) {
      const refused = await caught(mint(p, id, { author: { id: "u" }, grants: [grant], session: ses.session.id }));
      expect(refused).toMatchObject({ status: 400, details: { field: "grants" } });
    }
    for (const old of ["send", "exec"]) {
      const refused = await caught(mint(p, id, { author: { id: "u" }, grants: [old as "terminal"] }));
      expect(refused).toMatchObject({ status: 400, details: { field: "grants" } });
    }
  });
});

describe("what the server refuses", () => {
  it("names the field that is wrong", async () => {
    const p = paddock();
    const id = await agent(p);
    const { agents, templates, tokens } = p.project(server().project);
    const { files, sessions, terminals } = p.agent(id);
    const browser = client(p, id, ["terminal"]).agent(id);
    const author = { id: "u1" };
    const send = (...names: string[]) =>
      sessions.create({ message: { text: "", attachments: names.map((name) => ({ name, data: new Uint8Array(1) })) } });
    const cases: Array<[field: string, call: () => Promise<unknown>]> = [
      // @ts-expect-error a token covers agents or a session
      ["agents", () => tokens.create({ author, grants: [] })],
      ["agents", () => tokens.create({ agents: [], author, grants: [] })],
      // @ts-expect-error and not both
      ["agents", () => tokens.create({ agents: [id], session: "ses_1", author, grants: [] })],
      ["version", () => templates.getVersion("triage", 0)],
      ["hosts", () => p.agent(id).secrets.set("TOKEN", { value: "v", hosts: [] })],
      ["secrets.TOKEN.hosts", () => agents.create({ secrets: { TOKEN: { value: "v", hosts: [] } } })],
      ["path", () => files.read("")],
      ["path", () => files.write("src/", "x")],
      ["path", () => files.delete("a\0b")],
      ["path", async () => await files.list({ path: "a".repeat(4097) })],
      ["path", () => files.watch({ path: "src//a" })[Symbol.asyncIterator]().next()],
      ["terminalId", () => terminals.open("bad id")],
      ["terminalId", () => browser.terminals.attach("a".repeat(65))[Symbol.asyncIterator]().next()],
      ["name", () => send("a/b")],
      ["attachments", () => send("a", "a")],
    ];
    for (const [field, call] of cases) {
      const refused = await caught(call());
      expect(refused.requestId).not.toBeNull();
      expect(refused).toMatchObject({ status: 400, code: "invalid_request", details: { field } });
    }
  });
});

describe("the Paddock-Author header", () => {
  const ada = { id: "usr_ada", name: "Ada" };

  it("records the author of a create with a file and of a DELETE as the user actor of their events", async () => {
    const p = paddock();
    const id = await agent(p);
    const created = await p
      .agent(id)
      .sessions.create(
        { message: { text: "look", attachments: [{ name: "a.txt", data: new TextEncoder().encode("hi") }] } },
        { author: ada },
      );
    const sid = created.session.id;
    await p.session(sid).delete({ author: ada });
    const log = await eventually(
      () =>
        p
          .agent(id)
          .events.list({ types: ["session.lifecycle.created", "session.lifecycle.deleted"] })
          .all(),
      (evs: Event[]) => evs.filter((e) => e.sessionId === sid).length === 2,
    );
    for (const e of log.filter((e) => e.sessionId === sid)) {
      expect(e.actor).toMatchObject({ kind: "user", id: "usr_ada", name: "Ada" });
    }
  });

  it("refuses a malformed header and the header on a client token's request with 400", async () => {
    const p = paddock();
    const id = await agent(p);
    const { baseUrl, credential } = server();
    const post = (bearer: string, author: string) =>
      fetch(`${baseUrl}/v1/agents/${id}/sessions`, {
        method: "POST",
        headers: { Authorization: `Bearer ${bearer}`, "Content-Type": "application/json", "Paddock-Author": author },
        body: "{}",
      });
    for (const bad of ["usr_ada", '{"kind":"user","id":"usr_ada"}', '{"id":""}', '{"name":"Ada"}']) {
      const r = await post(credential, bad);
      expect(r.status).toBe(400);
      expect(await r.json()).toMatchObject({ error: { details: { field: "Paddock-Author" } } });
    }
    const token = await mint(p, id, { author: { id: "u" }, grants: ["sessions:manage"] });
    const r = await post(token.token, JSON.stringify(ada));
    expect(r.status).toBe(400);
    expect(await r.json()).toMatchObject({ error: { details: { field: "Paddock-Author" } } });
  });
});

describe("raw events", () => {
  it("lists the log, filters a session on stored and live events, and streams stored then live with one synced", async () => {
    const p = paddock();
    const id = await agent(p);
    const created = await p.agent(id).sessions.create({ message: { text: "hello" } });
    const other = await p.agent(id).sessions.create({ message: { text: "elsewhere" } });
    const sessionId = created.session.id;
    for (const sid of [sessionId, other.session.id]) {
      await eventually(
        () =>
          p
            .session(sid)
            .events.list({ types: ["session.turn.ended"] })
            .all(),
        (evs: Event[]) => evs.length === 1,
        120_000,
      );
    }
    const log = await p.agent(id).events.list().all();
    const seqs = log.map((e) => e.seq ?? 0);
    expect(seqs).toEqual([...seqs].sort((x, y) => x - y));
    expect(log.some((e) => e.sessionId === other.session.id)).toBe(true);
    const filtered = await p.session(sessionId).events.list().all();
    expect(filtered.length).toBeGreaterThan(0);
    expect(filtered.every((e) => e.sessionId === null || e.sessionId === sessionId)).toBe(true);
    expect(filtered.some((e) => e.sessionId === sessionId)).toBe(true);

    const stream = p.agent(id).events.stream({ session: sessionId });
    const frames: string[] = [];
    const replayed: Event[] = [];
    let syncedAt = -1;
    let echoed = false;
    const after: Event[] = [];
    for await (const f of stream) {
      frames.push(f.kind);
      if (f.kind === "synced") {
        syncedAt = f.seq;
        await p.session(other.session.id).send({ text: "not mine" });
        await p.session(sessionId).send({ text: "again" });
      }
      if (f.kind !== "event" && f.kind !== "live") continue;
      expect([null, sessionId]).toContain(f.event.sessionId);
      if (syncedAt < 0) {
        replayed.push(f.event);
        continue;
      }
      if (f.kind === "event") expect(f.event.seq).toBeGreaterThan(syncedAt);
      after.push(f.event);
      if (JSON.stringify(f.event.data).includes("echo: again")) echoed = true;
      if (f.kind === "event" && f.event.type === "session.turn.ended") break;
    }
    stream.close();
    expect(frames.filter((k) => k === "synced")).toHaveLength(1);
    const listedUpTo = filtered.at(-1)!.seq!;
    expect(replayed.map((e) => e.seq).filter((seq) => seq! <= listedUpTo)).toEqual(filtered.map((e) => e.seq));
    expect(echoed, JSON.stringify(after.map((e) => [e.type, e.data]))).toBe(true);
  });

  it("resumes a dropped stream from Last-Event-ID, missing and repeating nothing", async () => {
    const drop = droppingOnce(/\/stream$/, /event: event\n/);
    const p = paddock({ fetch: drop.fetch });
    const id = await agent(p);
    const created = await p.agent(id).sessions.create({});
    const sessionId = created.session.id;
    const stream = p.session(sessionId).events.stream();
    const stored: number[] = [];
    let synced = 0;
    for await (const f of stream) {
      if (f.kind === "synced" && ++synced === 1) await p.session(sessionId).send({ text: "hello" });
      if (f.kind !== "event") continue;
      stored.push(f.event.seq!);
      if (f.event.type === "session.turn.ended") break;
    }
    stream.close();
    expect(drop.dropped()).toBe(true);
    expect(drop.requests.length).toBeGreaterThanOrEqual(2);
    expect(drop.requests[0]!.lastEventId).toBeNull();
    const resumedFrom = Number(drop.requests[1]!.lastEventId);
    expect(stored).toContain(resumedFrom);
    expect(new Set(stored).size).toBe(stored.length);
    expect(stored).toEqual([...stored].sort((x, y) => x - y));
    const log = await p.session(sessionId).events.list().all();
    expect(stored).toEqual(log.map((e) => e.seq).filter((seq) => seq! <= stored.at(-1)!));
  });
});
