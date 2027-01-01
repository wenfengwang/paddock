// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, expectTypeOf, it, vi } from "vitest";
import { FakeServer, errorReply, fakeAgent } from "@paddockai/wire/testing";
import { Paddock, PaddockTimeoutError } from "../src/index.js";
import type { AgentCommit, AgentCommitDetail, Commits, CreateCommitRequest } from "../src/index.js";
import { caught, setup } from "./helpers.js";

const commits = "/agents/{agentId}/commits";
const live: AgentCommit = {
  id: "63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34",
  message: "Answer in Spanish",
  createdAt: "2026-12-26T09:00:00.000Z",
  author: { kind: "developer", sessionId: null },
  files: ["AGENTS.md", "inbox/old.ts"],
  status: "live",
};
const replaced: AgentCommit = {
  ...live,
  id: "d133041e8a7b4c2f9d6e5a1b3c4d5e6f7a8b9c0d",
  message: "Add a launch flag",
  author: { kind: "agent", sessionId: "ses_1" },
  files: ["paddock.yaml"],
  status: "replaced",
};

afterEach(() => {
  vi.useRealTimers();
});

describe("agt.commits", () => {
  it("commits files: null deletes one and an empty string leaves it empty", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", commits, () => ({ body: live }));
    const commit = await paddock.agent("agt_1").commits.create({
      message: "Answer in Spanish",
      files: { "AGENTS.md": "Answer in Spanish.\n", "inbox/old.ts": null, "notes.md": "" },
      parent: "d133041",
    });
    expect(commit).toEqual(live);
    expect(fake.requests[0]).toMatchObject({ method: "POST", path: "/agents/agt_1/commits" });
    expect(fake.requests[0]!.body).toEqual({
      message: "Answer in Spanish",
      files: { "AGENTS.md": "Answer in Spanish.\n", "inbox/old.ts": null, "notes.md": "" },
      parent: "d133041",
    });
  });

  it("asks for a message and files, and takes a revert only as revert", () => {
    expectTypeOf<Commits["create"]>().parameter(0).toEqualTypeOf<CreateCommitRequest>();
    expectTypeOf<{ files: Record<string, string> }>().not.toExtend<CreateCommitRequest>();
    expectTypeOf<{ message: string }>().not.toExtend<CreateCommitRequest>();
    expectTypeOf<CreateCommitRequest>().not.toHaveProperty("revert");
  });

  it("reverts a commit, with a message and a parent when given", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", commits, () => ({ body: live }));
    const agt = paddock.agent("agt_1");
    expect(await agt.commits.revert("d133041")).toEqual(live);
    await agt.commits.revert("d133041", { message: "Back to the old prompt", parent: live.id });
    expect(fake.requests.map((r) => r.body)).toEqual([
      { revert: "d133041" },
      { revert: "d133041", message: "Back to the old prompt", parent: live.id },
    ]);
  });

  it("lists every commit and reads one with its diff", async () => {
    const { fake, paddock } = setup();
    const detail: AgentCommitDetail = { ...replaced, diff: "--- a/paddock.yaml\n", diffTruncated: false };
    fake.collection(commits, () => [live, replaced]);
    fake.on("GET", `${commits}/{commit}`, () => ({ body: detail }));
    const agt = paddock.agent("agt_1");
    const ids: string[] = [];
    for await (const commit of agt.commits.list({ limit: 1 })) ids.push(commit.id);
    expect(ids).toEqual([live.id, replaced.id]);
    expect(await agt.commits.get("d133041")).toEqual(detail);
    expect(fake.requests.at(-1)!.path).toBe("/agents/agt_1/commits/d133041");
  });

  it("throws a refused commit with the text the agent would read", async () => {
    const { fake, paddock } = setup();
    const refused =
      'Rejected: inbox github: inbox/github.ts:3:32 Expected ")" but found "{"\n' +
      "Nothing changed. What was running keeps running.";
    fake.on("POST", commits, () => errorReply(400, "invalid_request", { message: refused }));
    fake.script("POST", commits, errorReply(409, "conflict", { reason: "behind" }));
    const agt = paddock.agent("agt_1");
    const files = { "inbox/github.ts": "export default (" };
    const behind = await caught(agt.commits.create({ message: "Take issues", files, parent: "d133041" }));
    expect(behind).toMatchObject({ status: 409, code: "conflict", reason: "behind" });
    const err = await caught(agt.commits.create({ message: "Take issues", files }));
    expect(err).toMatchObject({ status: 400, code: "invalid_request", reason: null, retryable: false });
    expect(err.message).toBe(refused);
    expect(fake.requests).toHaveLength(2);
  });

  it("retries a commit whose sandbox did not come up, with one Idempotency-Key", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", commits, () => ({ body: live }));
    fake.script(
      "POST",
      commits,
      errorReply(503, "unavailable", { reason: "sandbox", retryable: true, retryAfter: "0" }),
    );
    await paddock
      .agent("agt_1")
      .commits.create(
        { message: "Take issues", files: { "inbox/github.ts": "export default () => {};\n" } },
        { idempotencyKey: "deploy-42", author: { id: "usr_1" } },
      );
    expect(fake.requests.map((r) => r.headers["idempotency-key"])).toEqual(["deploy-42", "deploy-42"]);
    expect(JSON.parse(fake.requests[0]!.headers["paddock-author"]!)).toEqual({ id: "usr_1", name: null });
  });

  it("gives an attempt the time to load an inbox function", async () => {
    vi.useFakeTimers();
    const fake = new FakeServer();
    fake.on("POST", commits, () => ({ hang: true }));
    const paddock = new Paddock({ credential: "k", baseUrl: fake.baseUrl, fetch: fake.fetch, maxRetries: 0 });
    let settled: unknown;
    const p = paddock
      .agent("agt_1")
      .commits.revert("d133041")
      .catch((e: unknown) => (settled = e));
    await vi.advanceTimersByTimeAsync(599_999);
    expect(settled).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    await p;
    expect(PaddockTimeoutError.is(settled)).toBe(true);
  });
});

describe("agt.definition", () => {
  it("lists the files and reads one's bytes by its path in the directory", async () => {
    const { fake, paddock } = setup();
    const bytes = new Uint8Array([0xef, 0xbb, 0xbf, 0x23, 0x0a, 0xff]);
    fake.on("GET", "/agents/{agentId}/definition/skills/review it/SKILL.md", () => new Response(bytes));
    fake.collection("/agents/{agentId}/definition", () => [{ path: "skills/review it/SKILL.md", size: 6 }]);
    const { definition } = paddock.agent("agt_1");
    for await (const file of definition.list()) expect(await definition.read(file.path)).toEqual(bytes);
    expect(fake.requests.length).toBe(2);
  });

  it("refuses a path that leaves the directory before sending it", async () => {
    const { fake, paddock } = setup();
    const err = await caught(paddock.agent("agt_1").definition.read("../commits"));
    expect(err).toMatchObject({ status: 400, code: "invalid_request", details: { field: "path" }, requestId: null });
    expect(fake.requests).toEqual([]);
  });
});

describe("agt.update", () => {
  it("turns the agent's own commits off", async () => {
    const { fake, paddock } = setup();
    fake.on("PATCH", "/agents/{agentId}", () => ({ body: fakeAgent({ selfEdit: false }) }));
    const agent = await paddock.agent("agt_1").update({ selfEdit: false });
    expect(agent.selfEdit).toBe(false);
    expect(fake.requests[0]!.body).toEqual({ selfEdit: false });
  });
});
