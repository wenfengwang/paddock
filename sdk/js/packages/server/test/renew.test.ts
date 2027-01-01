// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, vi } from "vitest";
import { FakeServer, errorReply } from "@paddockai/wire/testing";
import { Paddock } from "../src/index.js";
import { caught } from "./helpers.js";

function rotating() {
  const fake = new FakeServer();
  let current = "cred_1";
  const renew = vi.fn((stale: string) => {
    if (stale === current) current = `cred_${Number(current.slice(5)) + 1}`;
  });
  const paddock = new Paddock({ credential: () => current, renew, baseUrl: fake.baseUrl, fetch: fake.fetch });
  const auth = () => fake.requests.map((r) => r.headers.authorization);
  return { fake, renew, paddock, auth };
}

describe("renew", () => {
  it("is called with the refused credential on a 401, then the call is retried with the credential read again", async () => {
    const { fake, renew, paddock, auth } = rotating();
    fake.script("GET", "/projects/{projectId}", errorReply(401, "unauthenticated"), { body: { id: "prj_1" } });
    await expect(paddock.project("prj_1").get()).resolves.toMatchObject({ id: "prj_1" });
    expect(renew.mock.calls).toEqual([["cred_1"]]);
    expect(auth()).toEqual(["Bearer cred_1", "Bearer cred_2"]);
  });

  it("is called once per request: a second 401 is thrown", async () => {
    const { fake, renew, paddock } = rotating();
    const refused = errorReply(401, "unauthenticated");
    fake.script("GET", "/projects/{projectId}", refused, refused);
    expect((await caught(paddock.project("prj_1").get())).status).toBe(401);
    expect(renew).toHaveBeenCalledTimes(1);
    expect(fake.requests).toHaveLength(2);
  });

  it("is not called when no credential was sent", async () => {
    const fake = new FakeServer();
    fake.script("GET", "/projects/{projectId}", errorReply(401, "unauthenticated"));
    const renew = vi.fn();
    const paddock = new Paddock({ credential: () => "", renew, baseUrl: fake.baseUrl, fetch: fake.fetch });
    expect((await caught(paddock.project("prj_1").get())).status).toBe(401);
    expect(renew).not.toHaveBeenCalled();
    expect(fake.requests).toHaveLength(1);
  });

  it("throws what renew throws", async () => {
    const fake = new FakeServer();
    fake.script("GET", "/projects/{projectId}", errorReply(401, "unauthenticated"));
    const paddock = new Paddock({
      credential: "cred_1",
      renew: () => {
        throw new Error("signed out");
      },
      baseUrl: fake.baseUrl,
      fetch: fake.fetch,
    });
    await expect(paddock.project("prj_1").get()).rejects.toThrow("signed out");
    expect(fake.requests).toHaveLength(1);
  });
});
