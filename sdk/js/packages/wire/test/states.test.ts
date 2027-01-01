// SPDX-License-Identifier: Apache-2.0

import { describe, expectTypeOf, it } from "vitest";
import type {
  ErrorType,
  InterruptedReason,
  KilledReason,
  PlanItem,
  SessionSummary,
  Task,
  Thread,
  Turn,
  TurnHead,
  UnknownReason,
} from "../src/index.js";

type LastTurn = NonNullable<SessionSummary["lastTurn"]>;

describe("a state's reason", () => {
  it("narrows by state on a turn", () => {
    for (const t of [{} as Turn, {} as TurnHead, {} as LastTurn]) {
      if (t.state === "killed") expectTypeOf(t.reason).toEqualTypeOf<KilledReason>();
      if (t.state === "unknown") expectTypeOf(t.reason).toEqualTypeOf<UnknownReason>();
      if (t.state === "failed") expectTypeOf(t.reason).toEqualTypeOf<ErrorType>();
      if (t.state === "interrupted") expectTypeOf(t.reason).toEqualTypeOf<InterruptedReason>();
      if (t.state === "running" || t.state === "completed" || t.state === "stopped") {
        expectTypeOf(t.reason).toEqualTypeOf<null>();
      }
    }
  });

  it("narrows by state on a thread and a task", () => {
    for (const o of [{} as Thread, {} as Task]) {
      if (o.state === "killed") expectTypeOf(o.reason).toEqualTypeOf<KilledReason>();
      if (o.state === "unknown") expectTypeOf(o.reason).toEqualTypeOf<UnknownReason>();
      if (o.state === "running" || o.state === "completed") expectTypeOf(o.reason).toEqualTypeOf<null>();
    }
  });
});

describe("a plan item's status", () => {
  it("is an enum, so a switch over it is exhaustive", () => {
    const mark = (status: PlanItem["status"]): string => {
      switch (status) {
        case "pending":
          return " ";
        case "in_progress":
          return ">";
        case "completed":
          return "x";
      }
    };
    expectTypeOf(mark).returns.toEqualTypeOf<string>();
  });
});
