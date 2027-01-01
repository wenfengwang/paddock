// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest";
import { FakeServer, errorReply, fakeTemplate, partText } from "@paddockai/wire/testing";
import type { RecordedPart } from "@paddockai/wire/testing";
import { Paddock, PaddockTimeoutError, type TemplateVersion } from "../src/index.js";
import { setup } from "./helpers.js";

const template = fakeTemplate;
const version: TemplateVersion = { ...template, secrets: [{ name: "GITHUB_TOKEN", description: null }] };

afterEach(() => {
  vi.useRealTimers();
});

describe("prj.templates", () => {
  it("uploads a bundle as multipart with an Idempotency-Key", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/projects/{projectId}/templates/{name}/versions", () => ({
      body: { version, created: true },
    }));
    const res = await paddock.project("prj_1").templates.createVersion("triage", {
      bundle: new Uint8Array([1, 2, 3]),
    });
    expect(res.created).toBe(true);
    const req = fake.requests[0]!;
    expect(req.headers["content-type"]).toMatch(/^multipart\/form-data; boundary=/);
    expect(req.headers["idempotency-key"]).toBeTruthy();
    expect((req.body as RecordedPart[]).map((part) => part.name)).toContain("bundle");
  });

  it("sends what the publisher says changed as a part of its own", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/projects/{projectId}/templates/{name}/versions", () => ({
      body: { version: { ...version, message: "Answer in Spanish" }, created: true },
    }));
    const { templates } = paddock.project("prj_1");
    await templates.createVersion("triage", { bundle: new Uint8Array([1]), message: "Answer in Spanish" });
    await templates.createVersion("triage", { bundle: new Uint8Array([1]) });
    const [said, unsaid] = fake.requests.map((r) => r.body as RecordedPart[]);
    expect(partText(said!, "message")).toBe("Answer in Spanish");
    expect(unsaid!.map((part) => part.name)).toEqual(["bundle"]);
  });

  it("gives each upload attempt 600 s", async () => {
    vi.useFakeTimers();
    const fake = new FakeServer();
    const asked = new Promise<void>((resolve) =>
      fake.on("POST", "/projects/{projectId}/templates/{name}/versions", () => {
        resolve();
        return { hang: true };
      }),
    );
    const paddock = new Paddock({ credential: "k", baseUrl: fake.baseUrl, fetch: fake.fetch, maxRetries: 0 });
    let settled: unknown = undefined;
    const p = paddock
      .project("prj_1")
      .templates.createVersion("triage", { bundle: new Blob(["x"]) })
      .catch((e: unknown) => (settled = e));
    await asked;
    await vi.advanceTimersByTimeAsync(599_999);
    expect(settled).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    await p;
    expect(PaddockTimeoutError.is(settled)).toBe(true);
    expect(String((settled as Error).message)).toContain("600000 ms");
  });

  it("maps the reads to their routes", async () => {
    const { fake, paddock } = setup();
    const files = [{ path: "paddock.yaml", size: 5 }];
    fake.collection("/projects/{projectId}/templates", () => [template]);
    fake.collection("/projects/{projectId}/templates/{name}/versions", () => [version]);
    fake.on("GET", "/projects/{projectId}/templates/{name}/versions/{version}", () => ({ body: version }));
    fake.collection("/projects/{projectId}/templates/{name}/versions/{version}/definition", () => files);
    fake.on(
      "GET",
      "/projects/{projectId}/templates/{name}/versions/{version}/definition/{path}",
      () => new Response("name:"),
    );
    const t = paddock.project("prj_1").templates;
    expect((await t.list()).data).toEqual([template]);
    expect((await t.listVersions("triage")).data).toEqual([version]);
    expect(await t.getVersion("triage", 7)).toEqual(version);
    expect((await t.listFiles("triage", 7)).data).toEqual(files);
    expect(new TextDecoder().decode(await t.readFile("triage", 7, "paddock.yaml"))).toBe("name:");
    expect(fake.requests.map((r) => r.path)).toEqual([
      "/projects/prj_1/templates",
      "/projects/prj_1/templates/triage/versions",
      "/projects/prj_1/templates/triage/versions/7",
      "/projects/prj_1/templates/triage/versions/7/definition",
      "/projects/prj_1/templates/triage/versions/7/definition/paddock.yaml",
    ]);
  });

  it("sends an unanswered delete again with the same key", async () => {
    const { fake, paddock } = setup();
    const t = paddock.project("prj_1").templates;
    fake.on("DELETE", "/projects/{projectId}/templates/{name}", () => ({ status: 204 }));
    fake.on("DELETE", "/projects/{projectId}/templates/{name}/versions/{version}", () => ({ status: 204 }));
    fake.script("DELETE", "/projects/{projectId}/templates/{name}", { network: true });
    fake.script(
      "DELETE",
      "/projects/{projectId}/templates/{name}/versions/{version}",
      errorReply(503, "unavailable", { reason: "disconnected" }),
    );
    await expect(t.delete("triage")).resolves.toBeUndefined();
    await expect(t.deleteVersion("triage", 2)).resolves.toBeUndefined();
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual([
      "DELETE /projects/prj_1/templates/triage",
      "DELETE /projects/prj_1/templates/triage",
      "DELETE /projects/prj_1/templates/triage/versions/2",
      "DELETE /projects/prj_1/templates/triage/versions/2",
    ]);
    const keys = fake.requests.map((r) => r.headers["idempotency-key"]);
    expect([keys[1], keys[3]]).toEqual([keys[0], keys[2]]);
    expect(new Set(keys).size).toBe(2);
  });
});
