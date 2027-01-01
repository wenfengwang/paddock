// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import {
  fakeAgent,
  fakeClientToken,
  fakeModelProvider,
  fakeProject,
  fakeReceipt,
  fakeSecret,
  fakeTemplate,
} from "@paddockai/wire/testing";
import { paddock, server, template, unique, mint } from "./helpers";

type Shape = string | { [key: string]: Shape } | Shape[];

function shape(v: unknown): Shape {
  if (v === null) return "null";
  if (Array.isArray(v)) return v.length === 0 ? [] : [shape(v[0])];
  if (typeof v === "object") {
    return Object.fromEntries(
      Object.entries(v as Record<string, unknown>)
        .sort(([a], [b]) => a.localeCompare(b))
        .map(([k, x]) => [k, shape(x)]),
    );
  }
  return typeof v;
}

function agree(fake: unknown, real: unknown, path = "$"): void {
  const f = shape(fake);
  const r = shape(real);
  if (f === "null" || r === "null") return;
  if (Array.isArray(f) || Array.isArray(r)) {
    expect(Array.isArray(f) && Array.isArray(r), `${path} is an array in both`).toBe(true);
    if ((f as Shape[]).length && (r as Shape[]).length)
      agree((fake as unknown[])[0], (real as unknown[])[0], `${path}[0]`);
    return;
  }
  if (typeof f === "object" || typeof r === "object") {
    const fo = fake as Record<string, unknown>;
    const ro = real as Record<string, unknown>;
    if (path.endsWith(".metadata") || path.endsWith("Options") || path.endsWith(".config")) return;
    expect(Object.keys(fo).sort(), `the keys of ${path}`).toEqual(Object.keys(ro).sort());
    for (const k of Object.keys(fo)) agree(fo[k], ro[k], `${path}.${k}`);
    return;
  }
  expect(f, `the type of ${path}`).toBe(r);
}

describe("the unit tests' fakes agree with paddock server", () => {
  it("for each management resource", async () => {
    const p = paddock();
    const prj = server().project;
    agree(fakeProject(), await p.project(prj).get());
    const ref = await template(p, prj, unique("fake"));
    agree(fakeTemplate, await p.project(prj).templates.get(ref.split("@")[0]!));
    const agt = await p.project(prj).agents.create({ template: ref });
    agree(fakeAgent(), agt);
    agree(fakeAgent(), await p.agent(agt.id).get());
    const mp = server().modelProvider;
    const name = unique("fake").replace(/-/g, "");
    agree(
      fakeModelProvider,
      await p.project(prj).modelProviders.create({
        name,
        protocols: ["anthropic"],
        baseUrl: mp.baseUrl,
        apiKey: mp.apiKey,
        models: ["m1"],
      }),
    );
    agree(fakeSecret, await p.agent(agt.id).secrets.set("TOKEN", { value: "v" }));
    agree(fakeClientToken, await mint(p, agt.id, { author: { id: "u1" }, grants: ["sessions:send"] }));
    const created = await p.agent(agt.id).sessions.create({});
    agree(fakeReceipt, await p.session(created.session.id).send({ text: "hello" }));
    await p.agent(agt.id).delete();
    await p.project(prj).modelProviders.delete(name);
  });
});
