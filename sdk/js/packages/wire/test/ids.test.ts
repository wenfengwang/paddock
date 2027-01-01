// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { PaddockError } from "../src/errors.js";
import { messageIdFrom, newAgentId, newMessageId } from "../src/ids.js";

const file = new URL("../../../../../api/fixtures/message-ids.json", import.meta.url);
const vectors = JSON.parse(readFileSync(file, "utf8")) as {
  vectors: { seed: string; id: string }[];
  invalid: string[];
};

describe("messageIdFrom", () => {
  it("derives every id of the shared vectors, which the file holds byte for byte", () => {
    const derived = {
      vectors: vectors.vectors.map(({ seed }) => ({ seed, id: messageIdFrom(seed) })),
      invalid: vectors.invalid,
    };
    expect(Buffer.from(JSON.stringify(derived, null, 2) + "\n", "utf8").equals(readFileSync(file))).toBe(true);
  });

  it("gives the example of spec 264 section 8.2", () => {
    expect(messageIdFrom("thread_7f3/msg_1")).toBe("msg_1x1x86t6ynhsz0v5nd661z6c89");
  });

  it("throws invalid_request(field=seed) for an empty, a longer or an ill-formed seed", () => {
    for (const seed of [...vectors.invalid, "\uD800", "a\uDC00b"]) {
      let thrown: unknown;
      try {
        messageIdFrom(seed);
      } catch (e) {
        thrown = e;
      }
      expect(PaddockError.is(thrown)).toBe(true);
      expect(thrown).toMatchObject({ status: 400, code: "invalid_request", details: { field: "seed" } });
    }
  });
});

describe("newMessageId and newAgentId", () => {
  it("mint prefixed 26-character ids, each new", () => {
    const shape = /^[0-7][0-9a-hjkmnp-tv-z]{25}$/;
    const a = newMessageId();
    const b = newMessageId();
    expect(a.slice(4)).toMatch(shape);
    expect(a.startsWith("msg_")).toBe(true);
    expect(a).not.toBe(b);
    const agent = newAgentId();
    expect(agent.startsWith("agt_")).toBe(true);
    expect(agent.slice(4)).toMatch(shape);
  });
});
