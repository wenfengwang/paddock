// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import Ajv2020, { type ValidateFunction } from "ajv/dist/2020";
import { describe, expect, it } from "vitest";
import type * as Schemas from "../src/gen/openapi.js";

const root = new URL("../../../../../", import.meta.url);
const spec = fileURLToPath(new URL("design/spec/261-core-model.md", root));
const schemaBase = "https://api.paddockai.dev/schema/v1/";

const ajv = new Ajv2020({ allowUnionTypes: true, validateFormats: false });
for (const pkg of ["paddock.core.v1", "paddock.public.v1"]) {
  const file = fileURLToPath(new URL(`api/schema/v1/${pkg}.schema.json`, root));
  ajv.addSchema(JSON.parse(readFileSync(file, "utf8")));
}

function schema<T>(pkg: string, name: string): ValidateFunction<T> {
  return ajv.compile<T>({ $ref: `${schemaBase}${pkg}.schema.json#/$defs/${name}` });
}

const core = <T>(name: string) => schema<T>("paddock.core.v1", name);
const api = <T>(name: string) => schema<T>("paddock.public.v1", name);

const isMessage = core<Schemas.Message>("Message");
const isKnownMessage = core<Schemas.KnownMessage>("KnownMessage");
const isEvent = core<Schemas.Event>("Event");
const isKnownEvent = core<Schemas.KnownEvent>("KnownEvent");

function decode<T>(valid: ValidateFunction<T>, json: string): T {
  const value: unknown = JSON.parse(json);
  if (!valid(value)) {
    throw new Error(ajv.errorsText(valid.errors));
  }
  return value;
}

function examples(): string[] {
  const doc = readFileSync(spec, "utf8");
  return [...doc.matchAll(/```json\n([\s\S]*?)```/g)].map((m) => m[1]!);
}

const compact = (example: string) => JSON.stringify(JSON.parse(example));

describe("the 261 JSON examples", () => {
  const all = examples();

  it("are seven", () => {
    expect(all).toHaveLength(7);
  });

  it("decode as their generated types and encode back byte for byte", () => {
    const message = decode(isMessage, all[0]!);
    expect(JSON.stringify(message)).toBe(compact(all[0]!));
    const known = decode(isKnownMessage, all[0]!);
    if (known.kind !== "user.text") {
      throw new Error(`kind ${known.kind}`);
    }
    expect(known.text).toBe("Fix the login bug");

    const event = decode(isEvent, all[1]!);
    expect(JSON.stringify(event)).toBe(compact(all[1]!));
    const settings = decode(isKnownEvent, all[1]!);
    if (settings.type !== "session.config.updated") {
      throw new Error(`type ${settings.type}`);
    }
    expect(settings.data.to.model).toBe("claude-opus-5-5");

    const applied = decode(core<Schemas.SessionConfigAppliedData>("SessionConfigAppliedData"), all[2]!);
    expect(applied.had).toEqual({ "mcpServers.github": null, model: "claude-sonnet-5-5" });
    expect(JSON.stringify(applied)).toBe(compact(all[2]!));

    const ended = decode(core<Schemas.SessionTurnEndedData>("SessionTurnEndedData"), all[3]!);
    expect(ended.summary?.usage.inputTokens).toBe(1200);
    expect(JSON.stringify(ended)).toBe(compact(all[3]!));

    const run = decode(core<Schemas.SessionRunEndedData>("SessionRunEndedData"), all[4]!);
    expect(run.subtype).toBe("success");
    expect(run.costUsd).toBe(0.0841);
    expect(JSON.stringify(run)).toBe(compact(all[4]!));

    const queued = decode(core<Schemas.MessageQueuedData>("MessageQueuedData"), all[5]!);
    expect(queued.message.id).toBe("msg_…");
    expect(JSON.stringify(queued)).toBe(compact(all[5]!));

    const created = decode(core<Schemas.MessageCreatedData>("MessageCreatedData"), all[6]!);
    expect(JSON.stringify(created)).toBe(compact(all[6]!));
    const call = created.message;
    if (!isKnownMessage(call) || call.kind !== "assistant.tool_call") {
      throw new Error(`kind ${call.kind}`);
    }
    expect(call.rawName).toBe("Bash");
  });

  it("accept an event type they do not know", () => {
    const raw = JSON.stringify({ ...JSON.parse(all[1]!), type: "agent.future.thing" });
    const unknown = decode(isEvent, raw);
    expect(unknown.type).toBe("agent.future.thing");
    expect(isKnownEvent(unknown)).toBe(false);
  });

  it("refuse a known type whose data is not its type's", () => {
    expect(isEvent({ ...JSON.parse(all[1]!), type: "session.turn.ended" })).toBe(false);
    expect(isMessage({ ...JSON.parse(all[0]!), kind: "assistant.tool_call" })).toBe(false);
  });
});

describe("the 264 request bodies", () => {
  it("match their generated types", () => {
    const send: Schemas.SendRequest = {
      message: { messageId: "msg_01JEXAMPLEM", text: "Fix the login bug" },
    };
    const answer: Schemas.AnswerRequest = {
      answers: { q1: { optionIds: ["a"] }, q2: { optionIds: [], text: "Ada" } },
    };
    const dismiss: Schemas.AnswerRequest = { dismiss: true };
    const config: Schemas.ConfigPatch = { model: "claude-opus-5-5", smallModel: null };
    const metadata: Schemas.UpdateMetadataRequest = { metadata: { thread: "t1" } };
    const bodies: [string, unknown][] = [
      ["SendRequest", send],
      ["AnswerRequest", answer],
      ["AnswerRequest", dismiss],
      ["ConfigPatch", config],
      ["UpdateMetadataRequest", metadata],
    ];
    for (const [name, body] of bodies) {
      const valid = api(name);
      expect(valid(body), `${name}: ${ajv.errorsText(valid.errors)}`).toBe(true);
    }
  });
});
