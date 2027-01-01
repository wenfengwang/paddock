// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import * as sdk from "../src/index.js";
import type { AttachmentInput, Attachments, Cursor, Position } from "../src/index.js";

describe("exports", () => {
  it("has the id helpers", () => {
    expect(typeof sdk.newMessageId).toBe("function");
    expect(typeof sdk.newAgentId).toBe("function");
    expect(sdk.messageIdFrom("thread_7f3/msg_1")).toBe("msg_1x1x86t6ynhsz0v5nd661z6c89");
  });

  it("has the opaque Cursor and the comparable Position as strings", () => {
    expectTypeOf<Cursor>().toEqualTypeOf<string>();
    expectTypeOf<Position>().toEqualTypeOf<string>();
  });

  it("keeps the session reads, the raw events, the id helpers and the list pages", () => {
    expectTypeOf<sdk.SessionHandle>().toHaveProperty("getThread");
    expectTypeOf<sdk.SessionHandle>().toHaveProperty("getTask");
    expectTypeOf<sdk.SessionHandle["events"]>().toHaveProperty("list");
    expectTypeOf<sdk.SessionHandle["events"]>().toHaveProperty("stream");
    expectTypeOf<sdk.List<unknown>>().toHaveProperty("pages");
    expectTypeOf<sdk.ProjectHandle["models"]>().toHaveProperty("list");
    expect(typeof sdk.messageIdFrom).toBe("function");
    expect(typeof sdk.newAgentId).toBe("function");
  });

  it("exports only Paddock as a class value, and none of the generated internals", () => {
    for (const name of [
      "AgentHandle",
      "Commits",
      "Definition",
      "Inbox",
      "ProjectAgents",
      "Secrets",
      "ProjectHandle",
      "SessionHandle",
      "Events",
      "Projects",
      "Tokens",
      "ModelProviders",
      "SandboxProviders",
      "Templates",
      "List",
      "Exec",
    ]) {
      expect(Object.keys(sdk)).not.toContain(name);
    }
    expect(typeof sdk.Paddock).toBe("function");
    expectTypeOf<sdk.AgentHandle>().toHaveProperty("exec");
    expectTypeOf<sdk.Exec>().toHaveProperty("stream");
    // @ts-expect-error not exported
    expectTypeOf<sdk.paths>().toBeUnknown();
    // @ts-expect-error not exported
    expectTypeOf<sdk.components>().toBeUnknown();
    // @ts-expect-error not exported
    expectTypeOf<sdk.operations>().toBeUnknown();
    // @ts-expect-error not exported
    expectTypeOf<sdk.webhooks>().toBeUnknown();
    expectTypeOf<sdk.InboxEntry>().toHaveProperty("name");
    expectTypeOf<sdk.AgentInboxReceivedEvent>().toHaveProperty("type");
  });

  it("has the attachment input types", () => {
    expectTypeOf<AttachmentInput>().toHaveProperty("name");
    expectTypeOf<AttachmentInput>().toHaveProperty("data");
    expectTypeOf<Attachments>().toEqualTypeOf<Array<File | AttachmentInput>>();
  });

  it("has the types of project-level routes", () => {
    expectTypeOf<sdk.UsageRows>().toHaveProperty("rows");
    expectTypeOf<sdk.Project>().toHaveProperty("id");
    expectTypeOf<sdk.CreateClientTokenRequest>().toHaveProperty("agents");
    expectTypeOf<sdk.AgentPage>().toHaveProperty("data");
    expectTypeOf<sdk.CreateAgentRequest>().toHaveProperty("config");
    expectTypeOf<sdk.ProjectSessionListParams>().toHaveProperty("agents");
  });
});
