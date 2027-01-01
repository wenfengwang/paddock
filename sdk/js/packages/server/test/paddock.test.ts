// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from "vitest";
import { FakeServer, fakeAgent } from "@paddockai/wire/testing";
import { AgentHandle } from "../src/agents.js";
import { ProjectHandle, SessionHandle } from "../src/paddock.js";
import { Paddock, PaddockError } from "../src/index.js";

describe("Paddock", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("sends PADDOCK_CREDENTIAL when no credential is given, and a given one over it", async () => {
    vi.stubEnv("PADDOCK_CREDENTIAL", "pdk_env");
    const fake = new FakeServer();
    fake.on("GET", "/agents/{agentId}", () => ({ body: fakeAgent() }));
    await new Paddock({ baseUrl: fake.baseUrl, fetch: fake.fetch }).agent("agt_1").get();
    await new Paddock({ credential: "pdk_given", baseUrl: fake.baseUrl, fetch: fake.fetch }).agent("agt_1").get();
    expect(fake.requests.map((r) => r.headers.authorization)).toEqual(["Bearer pdk_env", "Bearer pdk_given"]);
    expect(fake.requests[0]!.headers["paddock-client"]).toMatch(/^js-server\/\d+\.\d+\.\d+/);
  });

  it("makes handles without a request and without reading the credential", () => {
    const fake = new FakeServer();
    const credential = vi.fn(() => "pdk_test");
    const paddock = new Paddock({ credential, baseUrl: fake.baseUrl, fetch: fake.fetch });
    const prj = paddock.project("prj_1");
    const agt = paddock.agent("agt_1");
    const ses = paddock.session("ses_1");
    expect(prj).toBeInstanceOf(ProjectHandle);
    expect(agt).toBeInstanceOf(AgentHandle);
    expect(ses).toBeInstanceOf(SessionHandle);
    expect([prj.id, agt.id, ses.id]).toEqual(["prj_1", "agt_1", "ses_1"]);
    expect(paddock.projects).toBeDefined();
    expect(fake.requests).toEqual([]);
    expect(credential).not.toHaveBeenCalled();
  });

  it("throws PaddockError without a base URL", () => {
    vi.stubEnv("PADDOCK_BASE_URL", "");
    expect(() => new Paddock({ credential: "pdk_test" })).toThrow(/PADDOCK_BASE_URL/);
    vi.stubEnv("PADDOCK_BASE_URL", "http://env.test");
    expect(() => new Paddock({ credential: "pdk_test" })).not.toThrow();
  });

  it("throws PaddockError for a base URL ending in /v1", () => {
    expect(() => new Paddock({ credential: "pdk_test", baseUrl: "http://paddock.test/v1" })).toThrow(/ends in \/v1/);
    vi.stubEnv("PADDOCK_BASE_URL", "http://env.test/v1/");
    expect(() => new Paddock({ credential: "pdk_test" })).toThrow(/ends in \/v1/);
  });

  it("throws PaddockError for a base URL that is not an absolute http or https URL", () => {
    for (const baseUrl of [
      "paddock.test",
      "/paddock",
      "//paddock.test",
      "ftp://paddock.test",
      "http://",
      "http://user:pw@paddock.test",
      "http://paddock.test?x=1",
      "http://paddock.test/#top",
      "http://paddock.test?",
      "http://paddock.test/#",
      "http://@x",
      "http://x ",
      "http://x\t/y",
      "http://x\\y",
      "http://x/a b",
    ]) {
      expect(() => new Paddock({ credential: "pdk_test", baseUrl }), baseUrl).toThrow(
        /not an absolute http or https URL/,
      );
    }
    expect(() => new Paddock({ credential: "pdk_test", baseUrl: "https://example.test/paddock/" })).not.toThrow();
  });

  it("throws PaddockError for an empty id", () => {
    const paddock = new Paddock({ credential: "pdk_test", baseUrl: "http://paddock.test" });
    for (const make of [() => paddock.project(""), () => paddock.agent(""), () => paddock.session("")]) {
      let err: unknown;
      try {
        make();
      } catch (e) {
        err = e;
      }
      expect(PaddockError.is(err)).toBe(true);
      expect(err).toMatchObject({ status: 400, code: "invalid_request", requestId: null });
    }
  });
});
