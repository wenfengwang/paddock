// SPDX-License-Identifier: Apache-2.0

import { describe, expectTypeOf, it } from "vitest";
import type {
  Actor,
  AgentWatchFrame,
  E2BProviderConfig,
  ErrorType,
  HarnessError,
  InterruptedReason,
  Item,
  LiveFacts,
  LiveMCPServer,
  LivePlugin,
  LiveSkill,
  MCPServerConfig,
  MCPServerInput,
  Marker,
  Message,
  PluginConfig,
  SandboxProvider,
  SessionConfigAppliedData,
  SessionConfigUpdatedData,
  SessionErrorRaisedData,
  SessionQuestionAskedData,
  SessionWatchFrame,
  SkillConfig,
  Turn,
  TurnStats,
} from "../src/index.js";

describe("one meaning per name", () => {
  it("keeps the live types apart from the config types", () => {
    expectTypeOf<LiveSkill>().not.toEqualTypeOf<SkillConfig>();
    expectTypeOf<LivePlugin>().not.toEqualTypeOf<PluginConfig>();
    expectTypeOf<LiveMCPServer>().not.toEqualTypeOf<MCPServerConfig>();
    expectTypeOf<LiveSkill>().toHaveProperty("scope");
    expectTypeOf<SkillConfig>().not.toHaveProperty("scope");
    expectTypeOf<NonNullable<LiveFacts["skills"]>[number]>().toEqualTypeOf<LiveSkill>();
  });

  it("tells the members of a union apart by kind, and an event of the log by its type", () => {
    expectTypeOf<Message>().toHaveProperty("kind");
    expectTypeOf<Marker>().toHaveProperty("type");
    expectTypeOf<SessionWatchFrame>().toHaveProperty("kind");
    expectTypeOf<AgentWatchFrame>().toHaveProperty("kind");
    expectTypeOf<Actor>().toHaveProperty("kind");
    expectTypeOf<MCPServerInput["kind"]>().toEqualTypeOf<"stdio" | "http">();
    expectTypeOf<MCPServerInput>().not.toHaveProperty("transport");
    expectTypeOf<MCPServerConfig["kind"]>().toEqualTypeOf<"stdio" | "http">();
    expectTypeOf<LiveMCPServer["kind"]>().toEqualTypeOf<"stdio" | "http" | null>();
    expectTypeOf<Actor>().not.toHaveProperty("type");
    expectTypeOf<HarnessError["type"]>().toEqualTypeOf<ErrorType>();
    expectTypeOf<SessionErrorRaisedData["type"]>().toEqualTypeOf<ErrorType>();
    expectTypeOf<ErrorType>().toEqualTypeOf<
      "model_unavailable" | "rate_limited" | "auth_failed" | "context_too_long" | "harness_failed"
    >();
    expectTypeOf<InterruptedReason>().toEqualTypeOf<
      "daemon_restart" | "daemon_crash" | "daemon_update" | "daemon_hung" | "cold_boot" | "sandbox_lost"
    >();
  });

  it("narrows an item by its message's kind or by its event's type", () => {
    const item = {} as Item;
    if (item.message) {
      expectTypeOf(item.data).toEqualTypeOf<undefined>();
      if (item.message.kind === "assistant.tool_call") expectTypeOf(item.message.rawName).toEqualTypeOf<string>();
    } else {
      expectTypeOf(item.message).toEqualTypeOf<undefined>();
      if (item.type === "session.question.asked") expectTypeOf(item.data).toEqualTypeOf<SessionQuestionAskedData>();
    }
  });

  it("narrows a sandbox provider by its kind", () => {
    const provider = {} as SandboxProvider;
    if (provider.kind === "e2b") expectTypeOf(provider.config).toEqualTypeOf<E2BProviderConfig>();
  });

  it("names a turn's stats and the commit a session took over", () => {
    expectTypeOf<Turn["stats"]>().toEqualTypeOf<TurnStats | null>();
    expectTypeOf<Turn>().not.toHaveProperty("summary");
    expectTypeOf<keyof SessionConfigUpdatedData>().toEqualTypeOf<"from" | "to">();
    expectTypeOf<SessionConfigAppliedData>().toHaveProperty("commit");
    expectTypeOf<SessionConfigAppliedData>().not.toHaveProperty("generation");
  });
});
