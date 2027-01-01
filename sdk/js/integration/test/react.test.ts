// SPDX-License-Identifier: Apache-2.0

import { createHash } from "node:crypto";
import { describe, expect, it } from "vitest";
import { agent, paddock, server, mint } from "./helpers";
import { attach, chat } from "./react-app";

describe("@paddockai/react against paddock server", () => {
  it("creates a session from a new conversation, shows each reply in the timeline, and lists the session", async () => {
    const p = paddock();
    const id = await agent(p);
    const result = await chat(
      {
        baseUrl: server().baseUrl,
        token: (scope) =>
          mint(p, id, {
            author: { id: "usr_react" },
            grants: ["sessions:manage"],
            session: "sessionId" in scope ? scope.sessionId : null,
          }),
      },
      id,
    );
    expect(result.texts).toEqual(expect.arrayContaining(["echo: hello from react", "echo: and again"]));
    expect(result).toMatchObject({ connection: "live", agentConnection: "live", listed: true, pendingLeft: 0 });
    const page = await p.session(result.sessionId).history();
    expect(page.turns.length).toBe(2);
  });
});

describe("@paddockai/react attachments against paddock server", () => {
  it("sends an image with the first message, reads it back, resends a lost send, and checks limits", async () => {
    const p = paddock();
    const id = await agent(p);
    const image = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3]);
    const result = await attach(
      {
        baseUrl: server().baseUrl,
        token: (scope) =>
          mint(p, id, {
            author: { id: "usr_react" },
            grants: ["sessions:manage"],
            session: "sessionId" in scope ? scope.sessionId : null,
          }),
      },
      id,
      image,
    );
    expect(result.first).toMatchObject({
      message: {
        attachments: [
          {
            name: "pixel.png",
            path: `/home/user/workspace/.paddock/attachments/${result.firstId}/pixel.png`,
            mediaType: "image/png",
            size: image.byteLength,
            sha256: createHash("sha256").update(image).digest("hex"),
          },
        ],
      },
      deliveries: [expect.stringMatching(/^(native|path|unavailable)$/)],
    });
    expect(result.thumbnail).toEqual(image);
    const resends = result.sends.filter((s) => s.messageId === result.retriedId);
    expect(resends.length).toBeGreaterThanOrEqual(2);
    expect(resends.map((s) => s.idempotencyKey)).toEqual(resends.map(() => null));
    const inputs = (await p.session(result.sessionId).history()).turns
      .flatMap((t) => t.items)
      .filter((i) => i.id === result.retriedId);
    expect(inputs).toHaveLength(1);
    expect(inputs[0]).toMatchObject({
      message: { attachments: [{ name: "notes.txt", mediaType: "text/plain", size: 5 }] },
    });
    expect(result).toMatchObject({
      limit: "too_many",
      limitSendable: false,
      refused: { state: "failed", status: 400 },
    });
  });
});
