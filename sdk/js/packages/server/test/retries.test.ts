// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { errorReply } from "@paddockai/wire/testing";
import { setup } from "./helpers.js";

const receipt = { messageId: "msg_1", sessionId: "ses_1" };

describe("retries", () => {
  it("retries every write except tokens.create and exec, and sends no Idempotency-Key with a message write", async () => {
    const { fake, paddock } = setup();
    const routes: [string, string, unknown][] = [
      ["POST", "/projects", { id: "prj_1" }],
      ["POST", "/projects/{projectId}/agents", { id: "agt_1" }],
      ["PATCH", "/agents/{agentId}", { id: "agt_1" }],
      ["PUT", "/agents/{agentId}/files/{path}", { path: "notes.txt" }],
      ["POST", "/agents/{agentId}/sessions", { session: { id: "ses_1" }, created: true, messageId: "msg_1" }],
      ["POST", "/sessions/{sessionId}/messages", receipt],
      ["POST", "/sessions/{sessionId}/stop", receipt],
      ["POST", "/sessions/{sessionId}/compact", receipt],
      ["POST", "/sessions/{sessionId}/questions/{questionId}/answer", receipt],
      ["PATCH", "/sessions/{sessionId}", { id: "ses_1" }],
      ["POST", "/projects/{projectId}/tokens", { token: "t" }],
      ["POST", "/agents/{agentId}/exec", { exitCode: 0 }],
    ];
    for (const [method, path, body] of routes) {
      fake.on(method, path, () => ({ body }));
      fake.script(method, path, errorReply(503, "unavailable", { retryable: true, retryAfter: "0" }));
    }
    const agt = paddock.agent("agt_1");
    const ses = paddock.session("ses_1");
    await Promise.allSettled([
      paddock.projects.create({ name: "p" }),
      paddock.project("prj_1").agents.create({}),
      agt.update({ metadata: { a: 1 } }),
      agt.files.write("notes.txt", "hi"),
      agt.sessions.create({ message: { text: "hi" } }),
      ses.send({ text: "hi" }),
      ses.stop(),
      ses.compact(),
      ses.answer("evt_q", { dismiss: true }),
      ses.update({ metadata: { a: 1 } }),
      paddock.project("prj_1").tokens.create({ agents: ["agt_1"], author: { id: "usr_1" }, grants: [] }),
      agt.exec.run({ command: ["true"] }),
    ]);
    const calls = new Map<string, { n: number; keys: (string | undefined)[] }>();
    for (const r of fake.requests) {
      const route = `${r.method} ${r.path}`;
      const c = calls.get(route) ?? { n: 0, keys: [] };
      calls.set(route, { n: c.n + 1, keys: [...c.keys, r.headers["idempotency-key"]] });
    }
    expect(Object.fromEntries([...calls].map(([route, c]) => [route, c.n]))).toEqual({
      "POST /projects": 2,
      "POST /projects/prj_1/agents": 2,
      "PATCH /agents/agt_1": 2,
      "PUT /agents/agt_1/files/notes.txt": 2,
      "POST /agents/agt_1/sessions": 2,
      "POST /sessions/ses_1/messages": 2,
      "POST /sessions/ses_1/stop": 2,
      "POST /sessions/ses_1/compact": 2,
      "POST /sessions/ses_1/questions/evt_q/answer": 2,
      "PATCH /sessions/ses_1": 2,
      "POST /projects/prj_1/tokens": 1,
      "POST /agents/agt_1/exec": 1,
    });
    for (const route of ["messages", "stop", "compact", "questions/evt_q/answer"]) {
      expect(calls.get(`POST /sessions/ses_1/${route}`)!.keys).toEqual([undefined, undefined]);
    }
    for (const route of ["POST /projects", "PATCH /agents/agt_1", "PATCH /sessions/ses_1"]) {
      const [a, b] = calls.get(route)!.keys;
      expect(a).toBeTruthy();
      expect(b).toBe(a);
    }
  });
});
