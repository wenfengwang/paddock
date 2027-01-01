// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import { errorReply, fakeModelProvider } from "@paddockai/wire/testing";
import type {
  CreateSandboxProviderRequest,
  KnownSandboxProvider,
  Model,
  ModelProvider,
  SandboxProvider,
} from "../src/index.js";
import { caught, setup } from "./helpers.js";

const at = "2026-12-08T10:00:00.000Z";

function sandboxProviderServer() {
  const { fake, paddock } = setup();
  const store = new Map<string, SandboxProvider>();
  const read = (id: string, req: CreateSandboxProviderRequest): SandboxProvider => {
    switch (req.kind) {
      case "e2b":
        return {
          id,
          name: req.name,
          scope: "project",
          default: false,
          kind: "e2b",
          config: {
            domain: req.config.domain ?? "e2b.app",
            image: req.config.image,
            idleSleepSeconds: req.config.idleSleepSeconds ?? 600,
          },
          createdAt: at,
          orphans: [],
        };
      case "instabox":
        return {
          id,
          name: req.name,
          scope: "project",
          default: false,
          kind: "instabox",
          config: {
            endpoint: req.config.endpoint ?? "https://api.instabox.sh",
            image: req.config.image,
            idleSleepSeconds: req.config.idleSleepSeconds ?? 600,
          },
          createdAt: at,
          orphans: [],
        };
      case "ssh":
        return {
          id,
          name: req.name,
          scope: "project",
          default: false,
          kind: "ssh",
          config: {
            host: req.config.host,
            port: req.config.port ?? 22,
            user: req.config.user,
            hostKey: req.config.hostKey,
            idleSleepSeconds: req.config.idleSleepSeconds ?? 0,
          },
          createdAt: at,
          orphans: [],
        };
    }
  };
  fake.on("POST", "/projects/{projectId}/sandbox-providers", (req) => {
    const p = read(`sbp_${store.size + 1}`, req.body as CreateSandboxProviderRequest);
    store.set(p.id, p);
    return { body: p };
  });
  fake.collection("/projects/{projectId}/sandbox-providers", () => [...store.values()]);
  fake.on("GET", "/projects/{projectId}/sandbox-providers/{id}", (_req, p) => {
    const found = store.get(p.id!);
    return found ? { body: found } : errorReply(404, "not_found");
  });
  fake.on("PATCH", "/projects/{projectId}/sandbox-providers/{id}", (req, p) => {
    const found = store.get(p.id!) as KnownSandboxProvider;
    const body = req.body as { name?: string; kind: string; config: Record<string, unknown> };
    if (body.kind !== found.kind) return errorReply(400, "invalid_request", { details: { field: "kind" } });
    if (body.name !== undefined && [...store.values()].some((x) => x.id !== found.id && x.name === body.name)) {
      return errorReply(409, "conflict", { reason: "name_exists" });
    }
    const updated = { ...found, name: body.name ?? found.name, config: { ...found.config } } as KnownSandboxProvider;
    for (const [k, v] of Object.entries(body.config)) {
      if (k in updated.config) (updated.config as Record<string, unknown>)[k] = v;
    }
    store.set(found.id, updated);
    return { body: updated };
  });
  fake.on("DELETE", "/projects/{projectId}/sandbox-providers/{id}", (_req, p) => {
    store.delete(p.id!);
    return { status: 204 };
  });
  return { fake, paddock, prj: paddock.project("prj_1"), store };
}

describe("prj.sandboxProviders", () => {
  const inputs: CreateSandboxProviderRequest[] = [
    { name: "team-e2b", kind: "e2b", config: { apiKey: "e2b_secret", image: "paddock-base" } },
    { name: "team-instabox", kind: "instabox", config: { apiKey: "ibx_secret", image: "snap_1" } },
    {
      name: "build-box",
      kind: "ssh",
      config: { host: "box.example", user: "paddock", hostKey: "ssh-ed25519 AAAA", privateKey: "KEY" },
    },
  ];

  for (const input of inputs) {
    it(`round-trips the ${input.kind} kind`, async () => {
      const { fake, prj } = sandboxProviderServer();
      const created = await prj.sandboxProviders.create(input);
      expect(created).toMatchObject({ kind: input.kind, name: input.name });
      expect(JSON.stringify(created)).not.toMatch(/secret|KEY/);
      expect(fake.requests[0]).toMatchObject({
        method: "POST",
        path: "/projects/prj_1/sandbox-providers",
        body: input,
      });
      expect(fake.requests[0]!.headers["idempotency-key"]).toBeTruthy();
      expect(await prj.sandboxProviders.get(created.id)).toEqual(created);
      const page = await prj.sandboxProviders.list();
      expect(page.data).toEqual([created]);
      const updated = await prj.sandboxProviders.update(created.id, {
        kind: input.kind,
        config: { idleSleepSeconds: 900 },
      } as never);
      expect((updated as KnownSandboxProvider).config.idleSleepSeconds).toBe(900);
      expect(fake.requests.at(-1)).toMatchObject({ method: "PATCH", body: { kind: input.kind } });
      await prj.sandboxProviders.delete(created.id);
      expect(fake.requests.at(-1)).toMatchObject({
        method: "DELETE",
        path: `/projects/prj_1/sandbox-providers/${created.id}`,
      });
    });
  }

  it("renames an instance by update and surfaces name_exists", async () => {
    const { fake, prj } = sandboxProviderServer();
    const a = await prj.sandboxProviders.create(inputs[0]!);
    const b = await prj.sandboxProviders.create({ ...inputs[0]!, name: "other" });
    const renamed = await prj.sandboxProviders.update(b.id, { name: "renamed", kind: "e2b", config: {} });
    expect(renamed).toMatchObject({ id: b.id, name: "renamed", config: b.config });
    expect(fake.requests.at(-1)).toMatchObject({ method: "PATCH", body: { name: "renamed", kind: "e2b", config: {} } });
    expect((await prj.sandboxProviders.get(b.id)).name).toBe("renamed");
    const taken = await caught(prj.sandboxProviders.update(b.id, { name: a.name, kind: "e2b", config: {} }));
    expect(taken).toMatchObject({ status: 409, code: "conflict", reason: "name_exists", retryable: false });
  });

  it("does not retry sandbox_provider_in_use", async () => {
    const { fake, prj } = sandboxProviderServer();
    fake.on("DELETE", "/projects/{projectId}/sandbox-providers/{id}", () =>
      errorReply(409, "conflict", { reason: "sandbox_provider_in_use", details: { agentId: "agt_1" } }),
    );
    const err = await caught(prj.sandboxProviders.delete("sbp_1"));
    expect(err).toMatchObject({ code: "conflict", reason: "sandbox_provider_in_use", retryable: false });
    expect(err.details.agentId).toBe("agt_1");
    expect(fake.requests).toHaveLength(1);
  });

  it("has read types without secrets and create types that require them", () => {
    type Config<K extends KnownSandboxProvider["kind"]> = Extract<KnownSandboxProvider, { kind: K }>["config"];
    expectTypeOf<Config<"e2b">>().not.toHaveProperty("apiKey");
    expectTypeOf<Config<"instabox">>().not.toHaveProperty("apiKey");
    expectTypeOf<Config<"ssh">>().not.toHaveProperty("privateKey");
    expectTypeOf<Config<"instabox">>().toHaveProperty("image");

    // @ts-expect-error an instabox create requires image
    const noImage: CreateSandboxProviderRequest = { name: "n", kind: "instabox", config: { apiKey: "k" } };
    const noKey: CreateSandboxProviderRequest = {
      name: "n",
      kind: "ssh",
      // @ts-expect-error an ssh create requires privateKey
      config: { host: "h", user: "u", hostKey: "k" },
    };
    // @ts-expect-error a create requires name
    const noName: CreateSandboxProviderRequest = { kind: "e2b", config: { apiKey: "k", image: "t" } };
    expectTypeOf<KnownSandboxProvider["name"]>().toEqualTypeOf<string>();
    const { prj } = sandboxProviderServer();
    // @ts-expect-error an update requires kind
    const update = () => prj.sandboxProviders.update("sbp_1", { config: { image: "s2" } });
    const noModels = () =>
      // @ts-expect-error a model provider create requires models
      prj.modelProviders.create({ name: "acme", protocols: ["openai"], apiKey: "k" });
    expect([noImage, noKey, noName, update, noModels]).toHaveLength(5);
  });
});

describe("prj.modelProviders and prj.models", () => {
  const provider = fakeModelProvider;

  it("maps every method to its route", async () => {
    const { fake, paddock } = setup();
    const prj = paddock.project("prj_1");
    fake.on("POST", "/projects/{projectId}/model-providers", () => ({ body: provider }));
    fake.collection("/projects/{projectId}/model-providers", () => [provider]);
    fake.on("GET", "/projects/{projectId}/model-providers/{name}", () => ({ body: provider }));
    fake.on("PATCH", "/projects/{projectId}/model-providers/{name}", () => ({ body: provider }));
    fake.on("DELETE", "/projects/{projectId}/model-providers/{name}", () => ({ status: 204 }));
    fake.on("POST", "/projects/{projectId}/model-providers/{name}/test", () => ({
      body: {
        ok: true,
        models: ["acme-1"],
        protocols: [
          { protocol: "openai", ok: true, error: null },
          { protocol: "anthropic", ok: true, error: null },
        ],
      },
    }));
    await prj.modelProviders.create({
      name: "acme",
      protocols: ["openai", "anthropic"],
      baseUrl: "https://llm.acme.test",
      apiKey: "sk-secret",
      models: ["acme-1"],
    });
    expect((await prj.modelProviders.list()).data).toEqual([provider]);
    expect(await prj.modelProviders.get("acme")).toEqual(provider);
    await prj.modelProviders.update("acme", { models: ["acme-1", "acme-2"] });
    expect(await prj.modelProviders.test("acme", { testModel: "acme-1" })).toMatchObject({ ok: true });
    await prj.modelProviders.delete("acme");
    expect(fake.requests.map((r) => `${r.method} ${r.path}`)).toEqual([
      "POST /projects/prj_1/model-providers",
      "GET /projects/prj_1/model-providers",
      "GET /projects/prj_1/model-providers/acme",
      "PATCH /projects/prj_1/model-providers/acme",
      "POST /projects/prj_1/model-providers/acme/test",
      "DELETE /projects/prj_1/model-providers/acme",
    ]);
    expect(fake.requests[4]!.body).toEqual({ testModel: "acme-1" });
    expectTypeOf<ModelProvider>().not.toHaveProperty("apiKey");
  });

  it("exposes model_in_use with the template or the agent", async () => {
    const { fake, paddock } = setup();
    const prj = paddock.project("prj_1");
    fake.on("DELETE", "/projects/{projectId}/model-providers/{name}", () =>
      errorReply(409, "conflict", { reason: "model_in_use", details: { template: "triage@3" } }),
    );
    fake.on("PATCH", "/projects/{projectId}/model-providers/{name}", () =>
      errorReply(409, "conflict", { reason: "model_in_use", details: { agentId: "agt_1" } }),
    );
    const del = await caught(prj.modelProviders.delete("acme"));
    expect(del.reason).toBe("model_in_use");
    expect(del.details.template).toBe("triage@3");
    const upd = await caught(prj.modelProviders.update("acme", { models: [] }));
    expect(upd.reason).toBe("model_in_use");
    expect(upd.details.agentId).toBe("agt_1");
  });

  it("lists the model catalog", async () => {
    const { fake, paddock } = setup();
    const models: Model[] = [
      {
        name: "gpt-6.2-astra",
        provider: "openai",
        scope: "deployment",
        contextWindow: 1050000,
        maxInputTokens: 922000,
        maxOutputTokens: 128000,
        efforts: ["low", "medium", "high", "xhigh", "max"],
        defaultEffort: null,
        speeds: ["standard", "fast", "ultrafast"],
        harnesses: ["codex", "pi", "native"],
      },
      {
        name: "acme/custom",
        provider: "acme",
        scope: "project",
        contextWindow: null,
        maxInputTokens: null,
        maxOutputTokens: null,
        efforts: null,
        defaultEffort: null,
        speeds: null,
        harnesses: ["claude-code", "pi"],
      },
    ];
    fake.collection("/projects/{projectId}/models", () => models);
    const page = await paddock.project("prj_1").models.list();
    expect(page.data).toEqual(models);
    expectTypeOf<Model["efforts"]>().toEqualTypeOf<string[] | null>();
    expectTypeOf<Model["speeds"]>().toEqualTypeOf<string[] | null>();
    expect(fake.requests[0]!.query).toEqual({});
  });
});
