// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it } from "vitest";
import { errorReply, takeAttachments, type FakeServer } from "@paddockai/wire/testing";
import { caught, setup } from "./helpers.js";
import type { Paddock } from "../src/index.js";

const file = "/sessions/{ownerId}/messages/{messageId}/attachments/{name}";
const a = { name: "a.png", data: new Uint8Array([1]), mediaType: "image/png" };
const writtenA = { name: "a.png", mediaType: "image/png", size: 1, sha256: "sha256 of a.png" };

describe("attachments", () => {
  let fake: FakeServer;
  let paddock: Paddock;

  beforeEach(() => {
    ({ fake, paddock } = setup());
    takeAttachments(fake);
    fake.on("POST", "/sessions/{sessionId}/messages", () => ({ body: { messageId: "msg_1", sessionId: "ses_1" } }));
    fake.on("POST", "/agents/{agentId}/sessions", () => ({
      body: { session: { id: "ses_1" }, created: true, messageId: "msg_x" },
    }));
  });

  it("writes a message's files under its id, then sends the message that names them", async () => {
    await paddock.session("ses_1").send({
      text: "look",
      attachments: [
        { ...a, data: new Uint8Array([1, 2, 3]) },
        { name: "notes ü.txt", data: new Blob(["hi"], { type: "text/plain" }) },
        { name: "raw.bin", data: new Uint8Array([9]) },
      ],
    });
    const message = (fake.requests.at(-1)?.body as { message: { messageId: string } }).message;
    expect(message.messageId).toMatch(/^msg_/);
    const at = `/sessions/ses_1/messages/${message.messageId}/attachments`;
    expect(fake.requests.map((r) => [r.method, r.path, r.headers["content-type"]])).toEqual([
      ["PUT", `${at}/a.png`, "image/png"],
      ["PUT", `${at}/notes ü.txt`, "text/plain"],
      ["PUT", `${at}/raw.bin`, "application/octet-stream"],
      ["POST", "/sessions/ses_1/messages", "application/json"],
    ]);
    expect(fake.requests.slice(0, 3).map((r) => Array.from(r.body as Uint8Array))).toEqual([
      [1, 2, 3],
      [104, 105],
      [9],
    ]);
    expect(message).toEqual({
      messageId: message.messageId,
      text: "look",
      attachments: [
        { ...writtenA, size: 3 },
        { name: "notes ü.txt", mediaType: "text/plain", size: 2, sha256: "sha256 of notes ü.txt" },
        { name: "raw.bin", mediaType: "application/octet-stream", size: 1, sha256: "sha256 of raw.bin" },
      ],
    });
  });

  it("repeats only the request that failed", async () => {
    fake.script("PUT", file, errorReply(500, "internal"));
    fake.script("POST", "/sessions/{sessionId}/messages", { network: true });
    await paddock.session("ses_1").send({ text: "look", attachments: [a] });
    const [first, second, sent, resent, ...rest] = fake.requests;
    expect([first?.method, second?.method, sent?.method, resent?.method, rest.length]).toEqual([
      "PUT",
      "PUT",
      "POST",
      "POST",
      0,
    ]);
    expect([second?.path, second?.body]).toEqual([first?.path, first?.body]);
    expect(resent?.body).toEqual(sent?.body);
  });

  it("sends no message when a file is refused, and says what the server said", async () => {
    fake.script("PUT", file, errorReply(413, "payload_too_large", { message: "a.png is over 20 MiB" }));
    const e = await caught(paddock.session("ses_1").send({ text: "look", attachments: [a] }));
    expect([e.status, e.message]).toEqual([413, "a.png is over 20 MiB"]);
    expect(fake.requests.map((r) => r.method)).toEqual(["PUT"]);
  });

  it("refuses before sending more than 10 files, and a name that would lead to another route", async () => {
    const ses = paddock.session("ses_1");
    const eleven = await caught(ses.send({ text: "x", attachments: Array(11).fill(a) }));
    expect([eleven.status, eleven.details.field]).toEqual([400, "attachments"]);
    for (const name of ["", ".", ".."]) {
      const e = await caught(ses.send({ text: "x", attachments: [{ ...a, name }] }));
      expect([e.status, e.details.field]).toEqual([400, "attachments"]);
      expect((await caught(ses.readAttachment("msg_1", name))).status).toBe(400);
    }
    expect(fake.requests).toHaveLength(0);
  });

  it("creates a session whose first message has files, by one author", async () => {
    const author = { id: "u_1", name: "Ann" };
    await paddock
      .agent("agt_1")
      .sessions.create({ externalId: "k", message: { messageId: "msg_x", text: "", attachments: [a] } }, { author });
    expect(fake.requests.map((r) => [r.method, r.path])).toEqual([
      ["PUT", "/agents/agt_1/messages/msg_x/attachments/a.png"],
      ["POST", "/agents/agt_1/sessions"],
    ]);
    expect(fake.requests[1]?.body).toEqual({
      externalId: "k",
      message: { messageId: "msg_x", text: "", attachments: [writtenA] },
    });
    expect(fake.requests.map((r) => r.headers["paddock-author"])).toEqual(Array(2).fill('{"id":"u_1","name":"Ann"}'));
  });

  it("reads an attachment, whole or ranged", async () => {
    fake.on("GET", "/sessions/{sessionId}/messages/{messageId}/attachments/{name}", (req) =>
      req.headers.range
        ? new Response(new Uint8Array([2]), { status: 206, headers: { "Content-Range": "bytes 1-1/3" } })
        : new Response(new Uint8Array([1, 2, 3]), { status: 200 }),
    );
    const whole = await paddock.session("ses_1").readAttachment("msg_1", "a b.png");
    expect(Array.from(whole.data)).toEqual([1, 2, 3]);
    expect(whole.range).toBeNull();
    const part = await paddock.session("ses_1").readAttachment("msg_1", "a b.png", { range: { start: 1, end: 1 } });
    expect(part).toEqual({ data: new Uint8Array([2]), size: 3, range: { start: 1, end: 1 } });
    expect(fake.requests[0]?.path).toBe("/sessions/ses_1/messages/msg_1/attachments/a b.png");
  });
});
