// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { errorReply, fakeSecret } from "@paddockai/wire/testing";
import type { SecretInfo } from "../src/index.js";
import { caught, setup } from "./helpers.js";

const info = fakeSecret;

describe("agt.secrets", () => {
  it("sets a secret without hosts and sends no hosts field", async () => {
    const { fake, paddock } = setup();
    fake.on("PUT", "/agents/{agentId}/secrets/{name}", () => ({ body: info }));
    expect(await paddock.agent("agt_1").secrets.set("TOKEN", { value: "v" })).toEqual(info);
    expect(fake.requests[0]).toMatchObject({ method: "PUT", path: "/agents/agt_1/secrets/TOKEN" });
    expect(fake.requests[0]!.body).toEqual({ value: "v" });
    expect(fake.requests[0]!.body).not.toHaveProperty("hosts");
  });

  it("sends the hosts it is given", async () => {
    const { fake, paddock } = setup();
    fake.on("PUT", "/agents/{agentId}/secrets/{name}", () => ({
      body: { ...info, hosts: [{ host: "api.github.com" }] },
    }));
    const set = await paddock.agent("agt_1").secrets.set("TOKEN", { value: "v", hosts: [{ host: "api.github.com" }] });
    expect(set.hosts).toEqual([{ host: "api.github.com" }]);
    expect(fake.requests[0]!.body).toEqual({ value: "v", hosts: [{ host: "api.github.com" }] });
  });

  it("lists secrets with their hosts", async () => {
    const { fake, paddock } = setup();
    const bound: SecretInfo = { ...info, name: "GH", hosts: [{ host: "github.com", auth: "basic", username: "x" }] };
    fake.collection("/agents/{agentId}/secrets", () => [info, bound]);
    const page = await paddock.agent("agt_1").secrets.list();
    expect(page.data).toEqual([info, bound]);
  });

  it("deletes a secret, and says when there is none", async () => {
    const { fake, paddock } = setup();
    fake.on("DELETE", "/agents/{agentId}/secrets/{name}", (r) =>
      r.path.endsWith("/GH") ? { status: 204 } : errorReply(404, "not_found"),
    );
    await paddock.agent("agt_1").secrets.delete("GH");
    expect(fake.requests[0]).toMatchObject({ method: "DELETE", path: "/agents/agt_1/secrets/GH" });
    expect(await caught(paddock.agent("agt_1").secrets.delete("NONE"))).toMatchObject({ status: 404 });
  });
});
