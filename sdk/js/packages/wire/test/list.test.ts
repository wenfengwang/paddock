// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { PaddockError } from "../src/errors.js";
import { list, type Page } from "../src/list.js";
import { Transport } from "../src/transport.js";
import { type Project } from "../src/types.js";
import { FakeServer, fixtures } from "../testing/index.js";

function setup() {
  const fake = new FakeServer();
  const t = new Transport({
    client: "test",
    baseUrl: fake.baseUrl,
    credential: () => "pdk_test",
    fetch: fake.fetch,
    maxRetries: 0,
  });
  return { fake, t };
}

describe("List", () => {
  it("is its first page when awaited", async () => {
    const { fake, t } = setup();
    const page = await list<Project>(t, "/projects", { limit: 2 });
    expect(page).toEqual({ data: fixtures.projects.slice(0, 2), nextCursor: expect.any(String) });
    expect(fake.requests).toHaveLength(1);
  });

  it("walks the server's cursors with pages()", async () => {
    const { fake, t } = setup();
    const pages: Page<Project>[] = [];
    for await (const page of list<Project>(t, "/projects", { limit: 2 }).pages()) pages.push(page);
    expect(pages.map((p) => p.data.length)).toEqual([2, 2, 1]);
    expect(pages.at(-1)!.nextCursor).toBeNull();
    expect(pages.flatMap((p) => p.data)).toEqual(fixtures.projects);
    expect(fake.requests.map((r) => r.query)).toEqual([
      { limit: "2" },
      { limit: "2", cursor: pages[0]!.nextCursor },
      { limit: "2", cursor: pages[1]!.nextCursor },
    ]);
  });

  it("yields every item of every page with for await", async () => {
    const { t } = setup();
    const ids: string[] = [];
    for await (const p of list<Project>(t, "/projects", { limit: 3 })) ids.push(p.id);
    expect(ids).toEqual(fixtures.projects.map((p) => p.id));
  });

  it("reads the first page once for await and iteration", async () => {
    const { fake, t } = setup();
    const l = list<Project>(t, "/projects", { limit: 10 });
    await l;
    const all: Project[] = [];
    for await (const p of l) all.push(p);
    expect(all).toHaveLength(5);
    expect(fake.requests).toHaveLength(1);
  });

  it("returns every item of every page with all()", async () => {
    const { fake, t } = setup();
    expect(await list<Project>(t, "/projects", { limit: 2 }).all()).toEqual(fixtures.projects);
    expect(fake.requests).toHaveLength(3);
  });

  it("shares the first page between await and all()", async () => {
    const { fake, t } = setup();
    const l = list<Project>(t, "/projects", { limit: 2 });
    await l;
    expect(await l.all()).toEqual(fixtures.projects);
    expect(fake.requests).toHaveLength(3);
  });

  it("starts from a cursor", async () => {
    const { t } = setup();
    const first = await list<Project>(t, "/projects", { limit: 4 });
    const rest = await list<Project>(t, "/projects", { limit: 4, cursor: first.nextCursor! });
    expect(rest).toEqual({ data: fixtures.projects.slice(4), nextCursor: null });
  });

  it("throws PaddockError for a cursor of another list", async () => {
    const { fake, t } = setup();
    fake.collection("/projects/{projectId}/agents", () => []);
    const first = await list<Project>(t, "/projects", { limit: 1 });
    const err = await list(t, "/projects/prj_1/agents", { cursor: first.nextCursor! }).then(
      () => null,
      (e: unknown) => e,
    );
    expect(PaddockError.is(err)).toBe(true);
    expect(err).toMatchObject({ status: 400, code: "invalid_request", details: { field: "cursor" } });
  });
});
