// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, onTestFinished } from "vitest";
import type { Marker } from "@paddockai/client";
import type { InboxEvent } from "@paddockai/server";
import { agent, caught, client, eventually, mint, paddock, server, until } from "./helpers";
import { followCommit } from "./react-app";

const text = (bytes: Uint8Array) => new TextDecoder().decode(bytes);

async function bare() {
  const p = paddock();
  const made = await p.project(server().project).agents.create({});
  onTestFinished(async () => await p.agent(made.id).delete());
  return { p, made, a: p.agent(made.id) };
}

describe("an agent's commits", () => {
  it("commits files, deletes one with null, and refuses a parent that is not live", async () => {
    const { made, a } = await bare();
    expect(text(await a.definition.read("paddock.yaml"))).toBe("instructions: AGENTS.md\n");
    expect(await a.definition.read("AGENTS.md")).toHaveLength(0);

    const first = await a.commits.create({
      message: "Answer in Spanish",
      files: { "AGENTS.md": "Answer in Spanish.\n", "notes/empty.md": "" },
      parent: made.commit,
    });
    expect(first).toEqual({
      id: expect.stringMatching(/^[0-9a-f]{40}$/),
      message: "Answer in Spanish",
      createdAt: expect.any(String),
      author: { kind: "developer", sessionId: null },
      files: ["AGENTS.md", "notes/empty.md"],
      status: "live",
    });
    expect((await a.get()).commit).toBe(first.id);
    expect(text(await a.definition.read("AGENTS.md"))).toBe("Answer in Spanish.\n");
    expect(await a.definition.read("notes/empty.md")).toHaveLength(0);
    expect(await a.definition.list({ limit: 2 }).all()).toEqual([
      { path: "AGENTS.md", size: 19 },
      { path: "notes/empty.md", size: 0 },
      { path: "paddock.yaml", size: 24 },
    ]);
    const stale = a.commits.create({ message: "Too late", files: { "AGENTS.md": "x\n" }, parent: made.commit });
    expect(await caught(stale)).toMatchObject({ status: 409, code: "conflict", reason: "behind" });

    const second = await a.commits.create({ message: "Take the notes out", files: { "notes/empty.md": null } });
    expect(second.files).toEqual(["notes/empty.md"]);
    expect((await caught(a.definition.read("notes/empty.md"))).status).toBe(404);
    expect((await a.commits.list({ limit: 2 }).all()).map((c) => [c.id, c.status, c.author.kind])).toEqual([
      [second.id, "live", "developer"],
      [first.id, "replaced", "developer"],
      [made.commit, "replaced", "paddock"],
    ]);
  });

  it("shows a commit with its diff by a short id, and reverts it unless a later one changed the same place", async () => {
    const { a } = await bare();
    const polite = await a.commits.create({ message: "Be polite", files: { "AGENTS.md": "Be polite.\n" } });
    const kind = await a.commits.create({ message: "Be kind", files: { "AGENTS.md": "Be kind.\n" } });
    expect(await a.commits.get(kind.id.slice(0, 7))).toMatchObject({
      ...kind,
      diff: expect.stringContaining("\n-Be polite.\n+Be kind.\n"),
      diffTruncated: false,
    });
    expect((await caught(a.commits.get("0000000"))).status).toBe(404);
    expect(await caught(a.commits.revert(polite.id))).toMatchObject({ status: 409, reason: "revert" });
    const undone = await a.commits.revert(kind.id.slice(0, 7), { message: "Polite is enough" });
    expect(undone).toMatchObject({ message: "Polite is enough", files: ["AGENTS.md"], status: "live" });
    expect((await a.commits.revert(undone.id)).message).toBe(
      `Revert "Polite is enough"\n\nThis reverts commit ${undone.id}.`,
    );
    expect(text(await a.definition.read("AGENTS.md"))).toBe("Be kind.\n");
  });

  it("answers a commit that fails a check with the text the agent would read, and records who made one", async () => {
    const { made, a } = await bare();
    const refused = await caught(
      a.commits.create({
        message: "Break it",
        files: {
          "paddock.yaml": "instructions: AGENTS.md\nconfig:\n  modle: x\n",
          "inbox/gh.ts": "export default 1;\n",
        },
      }),
    );
    expect(refused).toMatchObject({ status: 400, code: "invalid_request" });
    expect(refused.message).toMatch(/^Rejected: paddock\.yaml has no field "config\.modle"\. Fields: model, /);
    expect(refused.message).toMatch(/\nNothing changed\. What was running keeps running\.$/);
    expect((await a.get()).commit).toBe(made.commit);

    const named = await a.commits.create(
      { message: "By Ada", files: { "AGENTS.md": "Ask Ada.\n" } },
      { author: { id: "usr_ada", name: "Ada" } },
    );
    const accepted = await a.events.list({ types: ["agent.commit.accepted"] }).all();
    expect(accepted.at(-1)).toMatchObject({
      actor: { kind: "user", id: "usr_ada", name: "Ada" },
      data: { commit: named.id, previous: made.commit, author: { kind: "developer", sessionId: null } },
    });
  });
});

const deploys = `export default async (req, agent) => {
  const { id, status } = await req.json();
  if (status === "unknown") throw new Error("no such app");
  if (status === "failed") await agent.session("deploy-" + id).send("The deploy " + id + " failed.", { id });
  return Response.json({ id }, { status: 202 });
};
`;

const weekly = `import { schedule } from "@paddockai/primitives/sources";

export default schedule({ cron: "0 17 * * 5", timezone: "Europe/Berlin" }, () => {});
`;

describe("an agent's inbox", () => {
  it("lists a webhook and a schedule, shows what the events came to, and runs events again", async () => {
    const { p, a } = await bare();
    expect(await a.inbox.list().all()).toEqual([]);
    const yaml = "harness: claude-code\ninstructions: AGENTS.md\n";
    const added = await a.commits.create({
      message: "Take the news of deploys",
      files: {
        "paddock.yaml": `${yaml}inbox:\n  deploys: inbox/deploys.ts\n  weekly: inbox/weekly.ts\n`,
        "inbox/deploys.ts": deploys,
        "inbox/weekly.ts": weekly,
      },
    });
    const [hook, schedule] = await a.inbox.list({ limit: 1 }).all();
    const fresh = { status: "open", commit: added.id, queuedEvents: 0, failedEvents: 0, error: null };
    expect(hook).toEqual({ ...fresh, name: "deploys", file: "inbox/deploys.ts", url: hook!.url, nextRunAt: null });
    expect(hook!.url).toMatch(new RegExp(`^${server().baseUrl}/v1/inbox/[A-Za-z0-9_-]{22,}$`));
    expect(schedule).toMatchObject({ ...fresh, name: "weekly", url: null });
    expect(new Date(schedule!.nextRunAt!).getUTCDay()).toBe(5);

    const post = async (body: unknown) => await fetch(hook!.url!, { method: "POST", body: JSON.stringify(body) });
    expect((await post({ id: "7", status: "failed" })).ok).toBe(true);
    expect((await post({ id: "8", status: "unknown" })).status).toBe(200);
    const ended = (want: Pick<InboxEvent, "number" | "status" | "runs">[]) =>
      eventually(
        () => a.inbox.events("deploys", { limit: 1 }).all(),
        (events) =>
          JSON.stringify(events.map(({ number, status, runs }) => ({ number, status, runs }))) === JSON.stringify(want),
      );
    const [failed, done] = await ended([
      { number: 2, status: "failed", runs: 1 },
      { number: 1, status: "done", runs: 1 },
    ]);
    expect(done).toMatchObject({ commit: added.id, httpStatus: 202, error: null, sessionIds: [expect.any(String)] });
    expect(failed).toMatchObject({ commit: added.id, httpStatus: null, error: "Error: no such app", sessionIds: [] });
    expect(await p.session(done!.sessionIds[0]!).get()).toMatchObject({ externalId: "deploy-7" });
    expect((await a.inbox.events("deploys", { status: "failed" })).data.map((e) => e.number)).toEqual([2]);
    expect((await a.inbox.list()).data[0]).toMatchObject({ failedEvents: 1, queuedEvents: 0 });

    expect((await a.inbox.rerun("deploys")).map((e) => e.number)).toEqual([2]);
    expect((await a.inbox.rerun("deploys", { event: 1 })).map((e) => e.number)).toEqual([1]);
    await ended([
      { number: 2, status: "failed", runs: 2 },
      { number: 1, status: "done", runs: 2 },
    ]);
    expect((await caught(a.inbox.rerun("deploys", { event: 9 }))).status).toBe(404);
    expect((await caught(a.inbox.rerun("nothing"))).status).toBe(404);
    expect((await caught(a.inbox.events("nothing"))).status).toBe(404);
    const told = await eventually(
      () => p.session(done!.sessionIds[0]!).history(),
      (h) => h.turns.some((t) => t.endedAt !== null),
    );
    expect(told.turns.flatMap((t) => t.items).filter((i) => i.message?.kind === "user.text")).toEqual([
      expect.objectContaining({
        message: expect.objectContaining({
          text: "[inbox deploys, event 000001: ~/.paddock/status/inbox/deploys/000001.json]\nThe deploy 7 failed.",
        }),
      }),
    ]);

    const fixed = await a.commits.create({
      message: "Take an app nobody knows",
      files: { "inbox/deploys.ts": deploys.replace('throw new Error("no such app")', "return") },
    });
    const [again] = await ended([
      { number: 2, status: "done", runs: 3 },
      { number: 1, status: "done", runs: 2 },
    ]);
    expect(again).toMatchObject({ commit: fixed.id, error: null, httpStatus: null });

    await a.commits.create({ message: "No more news", files: { "paddock.yaml": yaml, "inbox/deploys.ts": null } });
    expect(await a.inbox.list().all()).toEqual([]);
    expect((await post({ id: "9", status: "failed" })).status).toBe(404);
  });
});

describe("a commit in the conversation", () => {
  it("is one marker in the client's watch and view, on the agent's watch, and in the React timeline", async () => {
    const p = paddock();
    const id = await agent(p);
    const a = p.agent(id);
    const { session } = await a.sessions.create({ message: { text: "hello" } });
    const c = client(p, id, []);
    const change = (n: number) => a.commits.create({ message: `Change ${n}`, files: { "AGENTS.md": `${n}\n` } });
    const of = (commit: string) => (m: Marker) => m.type === "agent.commit.accepted" && m.data.commit === commit;
    await eventually(
      () => c.session(session.id).history(),
      (h) => h.turns.some((t) => t.endedAt !== null),
    );

    const watch = c.session(session.id).watch();
    const agentWatch = c.agent(id).watch();
    onTestFinished(() => (watch.close(), agentWatch.close()));
    await until(watch, (u) => u.kind === "synced");
    await until(agentWatch, (u) => u.kind === "synced");
    const first = await change(1);
    const frames = await until(watch, (u) => u.kind === "marker" && of(first.id)(u.marker));
    const seen = frames.at(-1)!;
    expect(seen).toMatchObject({
      marker: {
        turnId: null,
        position: expect.any(String),
        data: {
          commit: first.id,
          message: "Change 1",
          author: { kind: "developer", sessionId: null },
          files: ["AGENTS.md"],
        },
      },
    });
    const onAgent = await until(agentWatch, (u) => u.kind === "marker" && of(first.id)(u.marker));
    expect(onAgent.at(-1)).toMatchObject({ marker: { position: null } });

    let second = "";
    const shown = await followCommit(
      {
        baseUrl: server().baseUrl,
        token: () => mint(p, id, { author: { id: "usr_react" }, grants: [], session: session.id }),
      },
      session.id,
      async () => (second = (await change(2)).id),
    );
    expect(shown.filter(of(first.id))).toHaveLength(1);
    expect(shown.filter(of(second))).toHaveLength(1);
    const view = await c.session(session.id).view();
    const commits = view.markers.flatMap((m) => (m.type === "agent.commit.accepted" ? [m.data.commit] : []));
    expect(commits).toEqual([first.id, second]);
  });
});
