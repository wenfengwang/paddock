// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import { errorReply, fakeProject } from "@paddockai/wire/testing";
import type { Paddock, Project } from "../src/index.js";
import { caught, setup } from "./helpers.js";

const project = fakeProject;

describe("paddock.projects", () => {
  it("has only create and list; the project handle has get, update and delete", () => {
    expectTypeOf<keyof Paddock["projects"]>().toEqualTypeOf<"create" | "list">();
    const { paddock } = setup();
    expect(Object.getOwnPropertyNames(Object.getPrototypeOf(paddock.projects)).sort()).toEqual([
      "constructor",
      "create",
      "list",
    ]);
    const prj = paddock.project("prj_1");
    expect([typeof prj.get, typeof prj.update, typeof prj.delete]).toEqual(["function", "function", "function"]);
  });

  it("retries a create whose response was dropped with the same key, and makes one project", async () => {
    const { fake, paddock } = setup();
    const byKey = new Map<string, Project>();
    let calls = 0;
    fake.on("POST", "/projects", (req) => {
      calls++;
      const key = req.headers["idempotency-key"]!;
      let p = byKey.get(key);
      if (!p) {
        p = project(`prj_${byKey.size + 1}`, (req.body as { name: string }).name);
        byKey.set(key, p);
      }
      return calls === 1 ? { network: true } : { body: p };
    });
    const created = await paddock.projects.create({ name: "demo" });
    expect(created).toEqual(project("prj_1", "demo"));
    expect(byKey.size).toBe(1);
    const keys = fake.requests.map((r) => r.headers["idempotency-key"]);
    expect(keys).toHaveLength(2);
    expect(keys[0]).toBeTruthy();
    expect(keys[1]).toBe(keys[0]);
  });

  it("sends an Idempotency-Key on update and the caller's own key when given", async () => {
    const { fake, paddock } = setup();
    fake.on("PATCH", "/projects/{projectId}", (req, p) => ({
      body: project(p.projectId!, (req.body as { name: string }).name),
    }));
    const renamed = await paddock.project("prj_1").update({ name: "renamed" }, { idempotencyKey: "k1" });
    expect(renamed.name).toBe("renamed");
    expect(fake.requests[0]).toMatchObject({ method: "PATCH", path: "/projects/prj_1", body: { name: "renamed" } });
    expect(fake.requests[0]!.headers["idempotency-key"]).toBe("k1");
  });

  it("lists and gets projects", async () => {
    const { fake, paddock } = setup();
    const page = await paddock.projects.list({ limit: 1 });
    expect(page.data).toHaveLength(1);
    const got = await paddock.project(page.data[0]!.id).get();
    expect(got.id).toBe(page.data[0]!.id);
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual(["GET /projects", `GET /projects/${got.id}`]);
  });

  it("sends a delete whose first attempt got no answer again with the same key", async () => {
    const { fake, paddock } = setup();
    fake.on("DELETE", "/projects/{projectId}", () => ({ status: 204 }));
    fake.script("DELETE", "/projects/{projectId}", { network: true });
    await expect(paddock.project("prj_1").delete()).resolves.toBeUndefined();
    expect(fake.requests.map((r) => r.method)).toEqual(["DELETE", "DELETE"]);
    const keys = fake.requests.map((r) => r.headers["idempotency-key"]);
    expect(keys[0]).toBeTruthy();
    expect(keys[1]).toBe(keys[0]);
  });

  it("throws a 404 on a delete", async () => {
    const { fake, paddock } = setup();
    fake.on("DELETE", "/projects/{projectId}", () => errorReply(404, "not_found"));
    expect((await caught(paddock.project("prj_1").delete())).status).toBe(404);
  });

  it("exposes project_not_empty and its contents", async () => {
    const { fake, paddock } = setup();
    fake.on("DELETE", "/projects/{projectId}", () =>
      errorReply(409, "conflict", { reason: "project_not_empty", details: { contents: ["agents", "templates"] } }),
    );
    const err = await caught(paddock.project("prj_1").delete());
    expect(err).toMatchObject({ status: 409, code: "conflict", reason: "project_not_empty" });
    expect(err.details.contents).toEqual(["agents", "templates"]);
  });
});
