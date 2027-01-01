// SPDX-License-Identifier: Apache-2.0

import { describe, expect, expectTypeOf, it } from "vitest";
import * as sdk from "../src/index.js";
import type {
  AttachmentInput,
  Attachments,
  Cursor,
  Event,
  EventType,
  Message,
  Position,
  UnknownKind,
} from "../src/index.js";

describe("exports", () => {
  it("has the id helpers", () => {
    expect(typeof sdk.newMessageId).toBe("function");
    expect(typeof sdk.newAgentId).toBe("function");
    expect(sdk.messageIdFrom("thread_7f3/msg_1")).toBe("msg_1x1x86t6ynhsz0v5nd661z6c89");
  });

  it("knows the events of commits and of the inbox", () => {
    expectTypeOf<"agent.commit.accepted">().toMatchTypeOf<EventType>();
    expectTypeOf<"agent.inbox.received">().toMatchTypeOf<EventType>();
  });

  it("exposes model blocks independently of their turn's stop reasons", () => {
    type Stopped = Extract<Event, { type: "session.model_message.stopped" }>;
    expectTypeOf<Stopped>().toEqualTypeOf<sdk.SessionModelMessageStoppedEvent>();
    expectTypeOf<Stopped["data"]>().toEqualTypeOf<sdk.SessionModelMessageStoppedData>();
    expectTypeOf<Stopped["data"]>().toEqualTypeOf<{ modelMessageId: string; stopReason: string }>();
    expectTypeOf<"session.model.message_stopped">().not.toMatchTypeOf<EventType>();
    expectTypeOf<Message>().not.toHaveProperty("modelMessageId");
    expectTypeOf<Message>().not.toHaveProperty("blockIndex");
    type Logged = sdk.MessageCreatedData | sdk.MessagePartialData;
    expectTypeOf<Logged["modelMessageId"]>().toEqualTypeOf<string | null>();
    expectTypeOf<Logged["blockIndex"]>().toEqualTypeOf<number | null>();
    type Shown = sdk.MessageItem | sdk.ItemResult;
    expectTypeOf<Shown["modelMessageId"]>().toEqualTypeOf<string | undefined>();
    expectTypeOf<Shown["blockIndex"]>().toEqualTypeOf<number | undefined>();
    expectTypeOf<sdk.Turn["modelMessageStops"]>().toEqualTypeOf<Record<string, string>>();
    expectTypeOf<sdk.TurnHead["modelMessageStops"]>().toEqualTypeOf<Record<string, string>>();
  });

  it("has the opaque Cursor and the comparable Position as strings, and no other cursor type", () => {
    expectTypeOf<Cursor>().toEqualTypeOf<string>();
    expectTypeOf<Position>().toEqualTypeOf<string>();
    expectTypeOf<typeof sdk>().not.toHaveProperty("ViewCursor");
  });

  it("takes an event and a message of a kind it does not know", () => {
    const kind = "hologram.projected" as UnknownKind;
    const event: Event = {
      type: kind,
      agentId: "agt_1",
      sessionId: null,
      threadId: null,
      turnId: null,
      actor: { kind: "system", id: null, name: null },
      cause: null,
      occurredAt: "2026-12-08T10:00:00.000Z",
      recordedAt: "2026-12-08T10:00:00.000Z",
      data: {},
    } as Event;
    const message: Message = { id: "msg_1", kind, replyTo: null, metadata: {} };
    expectTypeOf(event.type).toMatchTypeOf<string>();
    expectTypeOf<Extract<Event, { type: UnknownKind }>>().not.toBeNever();
    expectTypeOf<Extract<Message, { kind: UnknownKind }>>().not.toBeNever();
    expect(message.kind).toBe(kind);
    expect(event.type).toBe(kind);
  });

  it("drops the narrowing helpers and their aliases", () => {
    for (const name of ["isEvent", "isMessage"]) expect(Object.keys(sdk)).not.toContain(name);
  });

  it("has the attachment input types", () => {
    expectTypeOf<AttachmentInput>().toHaveProperty("name");
    expectTypeOf<AttachmentInput>().toHaveProperty("data");
    expectTypeOf<Attachments>().toEqualTypeOf<Array<File | AttachmentInput>>();
  });

  it("has every type of the contract, and none that only the server SDK's methods take", () => {
    expectTypeOf<sdk.Project>().toHaveProperty("id");
    expectTypeOf<sdk.CreateClientTokenRequest>().toHaveProperty("grants");
    expectTypeOf<sdk.SandboxProvider>().toHaveProperty("kind");
    // @ts-expect-error server only
    expectTypeOf<sdk.ProjectSessionListParams>().not.toBeNever();
    // @ts-expect-error server only
    expectTypeOf<sdk.AuthorOption>().not.toBeNever();
    // @ts-expect-error server only
    expectTypeOf<sdk.ProjectUsageQuery>().not.toBeNever();
  });
});
