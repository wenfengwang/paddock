// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import { errorReply } from "@paddockai/wire/testing";
import type { SessionHandle as ClientSessionHandle } from "@paddockai/wire";
import {
  SessionHandle,
  type Item,
  type SessionLive,
  type SessionMessage,
  type SessionSnapshot,
  type TurnPage,
} from "../src/index.js";
import { setup } from "./helpers.js";

const receipt = { messageId: "msg_1", sessionId: "ses_1" };

function turn(id: string, items: unknown[] = []) {
  return { id, threadId: "main", state: "completed", items };
}

describe("agt.sessions", () => {
  it("keeps the message id of a create retried after a dropped response", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/agents/{agentId}/sessions", (req) => ({
      body: {
        session: { id: "ses_1" },
        created: true,
        messageId: (req.body as { message: { messageId: string } }).message.messageId,
      },
    }));
    fake.script("POST", "/agents/{agentId}/sessions", { network: true });
    const result = await paddock.agent("agt_1").sessions.create({ externalId: "chan-1", message: { text: "hi" } });
    expect(fake.requests).toHaveLength(2);
    const [a, b] = fake.requests.map((r) => r.body as { externalId: string; message: { messageId: string } });
    expect(a?.message.messageId).toMatch(/^msg_[0-9a-z]{26}$/);
    expect(b?.message.messageId).toBe(a?.message.messageId);
    expect(b?.externalId).toBe("chan-1");
    expect(result.messageId).toBe(a?.message.messageId);
  });

  it("keeps a given message id and sends no message without one", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/agents/{agentId}/sessions", () => ({ body: { session: {}, created: false, messageId: null } }));
    await paddock.agent("agt_1").sessions.create({ externalId: "k", message: { messageId: "msg_given", text: "x" } });
    await paddock.agent("agt_1").sessions.create();
    expect(fake.requests.map((r) => r.body)).toEqual([
      { externalId: "k", message: { messageId: "msg_given", text: "x" } },
      {},
    ]);
  });

  it("lists the project's sessions with agents and order", async () => {
    const { fake, paddock } = setup();
    fake.on("GET", "/projects/{projectId}/sessions", () => ({
      body: { data: [{ id: "ses_1" }], nextCursor: null },
    }));
    const page = await paddock
      .project("prj_1")
      .sessions.list({ agents: ["agt_1", "agt_2"], order: "lastActivityAt", limit: 5 });
    expect(page.data).toHaveLength(1);
    expect(fake.requests[0]?.search).toContain("agent=agt_1&agent=agt_2");
    expect(fake.requests[0]?.query).toMatchObject({ order: "lastActivityAt", limit: "5" });
  });
});

describe("ses actions", () => {
  it("mints a message id for a send and reuses it on retry, with no Idempotency-Key", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/sessions/{sessionId}/messages", () => ({ body: receipt }));
    fake.script("POST", "/sessions/{sessionId}/messages", errorReply(500, "internal"));
    await paddock.session("ses_1").send({ text: "hello", metadata: { from: "app" } });
    const [a, b] = fake.requests.map(
      (r) => r.body as { message: { messageId: string; text: string; metadata: unknown } },
    );
    expect(a?.message.messageId).toMatch(/^msg_/);
    expect(b).toEqual(a);
    expect(a?.message).toMatchObject({ text: "hello", metadata: { from: "app" } });
    expect(fake.requests.map((r) => r.headers["idempotency-key"])).toEqual([undefined, undefined]);
    await paddock.session("ses_1").send({ text: "again", messageId: "msg_mine" });
    expect(fake.requests[2]?.body).toEqual({ message: { messageId: "msg_mine", text: "again" } });
  });

  it("posts stop with a target, compact and answer to their routes, each with a message id", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/sessions/{sessionId}/stop", () => ({ body: receipt }));
    fake.on("POST", "/sessions/{sessionId}/compact", () => ({ body: receipt }));
    fake.on("POST", "/sessions/{sessionId}/questions/{questionId}/answer", () => ({ body: receipt }));
    const ses = paddock.session("ses_1");
    await ses.stop({ target: { taskId: "task_7" } });
    await ses.stop();
    await ses.compact({ messageId: "msg_c" });
    const answered = await ses.answer("evt_q", { answers: { q1: { optionIds: ["a"] } } });
    await ses.answer("evt_q", { messageId: "msg_d", dismiss: true });
    expect(answered).toEqual(receipt);
    expect(fake.requests.map((r) => [r.path, r.body, r.headers["idempotency-key"]])).toEqual([
      ["/sessions/ses_1/stop", { target: { taskId: "task_7" }, messageId: expect.stringMatching(/^msg_/) }, undefined],
      ["/sessions/ses_1/stop", { messageId: expect.stringMatching(/^msg_/) }, undefined],
      ["/sessions/ses_1/compact", { messageId: "msg_c" }, undefined],
      [
        "/sessions/ses_1/questions/evt_q/answer",
        { answers: { q1: { optionIds: ["a"] } }, messageId: expect.stringMatching(/^msg_/) },
        undefined,
      ],
      ["/sessions/ses_1/questions/evt_q/answer", { messageId: "msg_d", dismiss: true }, undefined],
    ]);
  });

  it("takes one SessionMessage for send and create, with only call options in the options bag", async () => {
    const { fake, paddock } = setup();
    fake.on("POST", "/sessions/{sessionId}/messages", () => ({ body: receipt }));
    fake.on("POST", "/agents/{agentId}/sessions", () => ({ body: { session: {}, created: true, messageId: "msg_1" } }));
    const message: SessionMessage = { messageId: "msg_same", text: "hi", metadata: { a: 1 } };
    await paddock.session("ses_1").send(message, { timeoutMs: 1_000 });
    await paddock.agent("agt_1").sessions.create({ message }, { timeoutMs: 1_000 });
    expect(fake.requests.map((r) => (r.body as { message: unknown }).message)).toEqual([message, message]);
    expect(fake.requests.map((r) => r.headers["idempotency-key"])).toEqual([undefined, undefined]);
    await paddock.agent("agt_1").sessions.create({ harness: "pi" }, { idempotencyKey: "k-create" });
    expect(fake.requests[2]!.headers["idempotency-key"]).toBe("k-create");
    const typeOnly = (ses: SessionHandle) => {
      // @ts-expect-error a create with a message is a message write and takes no idempotencyKey
      void paddock.agent("agt_1").sessions.create({ message }, { idempotencyKey: "k" });
      // @ts-expect-error a message is a SessionMessage, never a string
      void ses.send("hi");
      // @ts-expect-error attachments belong to the message, not to the options
      void ses.send({ text: "hi" }, { attachments: [] });
      // @ts-expect-error metadata belongs to the message, not to the options
      void ses.send({ text: "hi" }, { metadata: {} });
      // @ts-expect-error a message write takes no idempotencyKey
      void ses.send({ text: "hi" }, { idempotencyKey: "k" });
      // @ts-expect-error a message write takes no idempotencyKey
      void ses.answer("evt_q", { dismiss: true }, { idempotencyKey: "k" });
      // @ts-expect-error the message id field is messageId
      void ses.send({ id: "msg_1", text: "hi" });
    };
    expect(typeOnly).toBeTypeOf("function");
  });

  it("maps get, view, update and delete", async () => {
    const { fake, paddock } = setup();
    fake.on("GET", "/sessions/{sessionId}", () => ({ body: { id: "ses_1", agentId: "agt_1" } }));
    fake.on("GET", "/sessions/{sessionId}/view", () => ({ body: { id: "ses_1", turns: [], cursor: "c1" } }));
    fake.on("PATCH", "/sessions/{sessionId}", (req) => ({ body: { id: "ses_1", ...(req.body as object) } }));
    fake.on("DELETE", "/sessions/{sessionId}", () => ({ status: 204 }));
    const ses = paddock.session("ses_1");
    expect((await ses.get()).agentId).toBe("agt_1");
    expect((await ses.view({ turns: 3 })).cursor).toBe("c1");
    await ses.update({ metadata: { title: "t", old: null } });
    await expect(ses.delete()).resolves.toBeUndefined();
    expect(fake.requests.map((r) => `${r.method} ${r.path} ${JSON.stringify(r.query)}`)).toEqual([
      "GET /sessions/ses_1 {}",
      'GET /sessions/ses_1/view {"turns":"3"}',
      "PATCH /sessions/ses_1 {}",
      "DELETE /sessions/ses_1 {}",
    ]);
  });

  it("has no standalone live read: live facts are in the view and the watch", () => {
    expectTypeOf<SessionHandle>().not.toHaveProperty("live");
    expectTypeOf<ClientSessionHandle>().not.toHaveProperty("live");
    expectTypeOf<SessionSnapshot["live"]>().toEqualTypeOf<SessionLive | null>();
  });

  it("has delete on both session handles and events on the server's alone", () => {
    expectTypeOf<SessionHandle>().toHaveProperty("delete");
    expectTypeOf<ClientSessionHandle>().toHaveProperty("delete");
    expectTypeOf<ClientSessionHandle>().not.toHaveProperty("events");
  });
});

describe("ses view reads", () => {
  it("iterates history with for await across every page by cursor and nextCursor", async () => {
    const { fake, paddock } = setup();
    const pages: Record<string, TurnPage> = {
      newest: {
        turns: [turn("turn_5"), turn("turn_6")],
        items: [],
        markers: [],
        nextCursor: "tc_2",
      } as unknown as TurnPage,
      tc_2: {
        turns: [turn("turn_3"), turn("turn_4")],
        items: [],
        markers: [],
        nextCursor: "tc_1",
      } as unknown as TurnPage,
      tc_1: {
        turns: [turn("turn_1"), turn("turn_2")],
        items: [],
        markers: [],
        nextCursor: null,
      } as unknown as TurnPage,
    };
    fake.on("GET", "/sessions/{sessionId}/history", (req) => ({ body: pages[req.query.cursor ?? "newest"] }));
    const ses = paddock.session("ses_1");
    const seen: string[] = [];
    for await (const t of ses.history({ threadId: "th_1", limit: 2 })) seen.push(t.id);
    expect(seen).toEqual(["turn_5", "turn_6", "turn_3", "turn_4", "turn_1", "turn_2"]);
    expect(fake.requests.map((r) => r.query)).toEqual([
      { threadId: "th_1", limit: "2" },
      { threadId: "th_1", limit: "2", cursor: "tc_2" },
      { threadId: "th_1", limit: "2", cursor: "tc_1" },
    ]);
    const first = await ses.history({ threadId: "th_1", limit: 2, cursor: "tc_2" });
    expect(first.turns.map((t) => t.id)).toEqual(["turn_3", "turn_4"]);
    expect(first.nextCursor).toBe("tc_1");
  });

  it("pages through the session's child threads and tasks, newest first", async () => {
    const { fake, paddock } = setup();
    fake.on("GET", "/sessions/{sessionId}/threads", (req) => ({
      body: req.query.cursor
        ? { data: [{ id: "sub_1" }], nextCursor: null }
        : { data: [{ id: "sub_3" }, { id: "sub_2" }], nextCursor: "l_1" },
    }));
    fake.on("GET", "/sessions/{sessionId}/tasks", () => ({ body: { data: [{ id: "task_1" }], nextCursor: null } }));
    const ses = paddock.session("ses_1");
    const seen: string[] = [];
    for await (const th of ses.threads({ limit: 2 })) seen.push(th.id);
    expect(seen).toEqual(["sub_3", "sub_2", "sub_1"]);
    expect((await ses.tasks()).data.map((t) => t.id)).toEqual(["task_1"]);
    expect(fake.requests.map((r) => [r.path, r.query])).toEqual([
      ["/sessions/ses_1/threads", { limit: "2" }],
      ["/sessions/ses_1/threads", { limit: "2", cursor: "l_1" }],
      ["/sessions/ses_1/tasks", {}],
    ]);
  });

  it("passes an item of an unknown type through, and reads a turn, a thread and a task", async () => {
    const { fake, paddock } = setup();
    fake.on("GET", "/sessions/{sessionId}/turns/{turnId}", () => ({
      body: turn("turn_1", [{ id: "x1", type: "hologram", data: { depth: 3 } }]),
    }));
    fake.on("GET", "/sessions/{sessionId}/threads/{threadId}", () => ({ body: { id: "th_1" } }));
    fake.on("GET", "/sessions/{sessionId}/tasks/{taskId}", () => ({ body: { id: "task_1" } }));
    const ses = paddock.session("ses_1");
    const t = await ses.getTurn("turn_1");
    expect(t.items[0]).toEqual({ id: "x1", type: "hologram", data: { depth: 3 } });
    expect((await ses.getThread("th_1")).id).toBe("th_1");
    expect((await ses.getTask("task_1")).id).toBe("task_1");
    expect(fake.requests.map((r) => r.path)).toEqual([
      "/sessions/ses_1/turns/turn_1",
      "/sessions/ses_1/threads/th_1",
      "/sessions/ses_1/tasks/task_1",
    ]);
  });

  it("narrows an item by its message's kind and by its type", () => {
    function describe(item: Item): string {
      if (item.message) {
        expectTypeOf(item).toHaveProperty("result");
        const { message } = item;
        switch (message.kind) {
          case "assistant.text":
            expectTypeOf(message.text).toEqualTypeOf<string>();
            return message.text;
          default:
            return message.kind;
        }
      }
      switch (item.type) {
        case "session.error.raised":
          expectTypeOf(item.data.message).toEqualTypeOf<string>();
          return item.data.message;
        default:
          expectTypeOf(item.type).toExtend<string>();
          return item.type;
      }
    }
    expect(describe({ message: { kind: "assistant.text", text: "hi" } } as Item)).toBe("hi");
    expect(describe({ message: { kind: "user.stop" } } as Item)).toBe("user.stop");
    expect(describe({ type: "session.error.raised", data: { message: "no" } } as Item)).toBe("no");
    expect(describe({ type: "hologram", data: {} } as unknown as Item)).toBe("hologram");
  });
});
