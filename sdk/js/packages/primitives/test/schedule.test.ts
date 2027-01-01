// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest";
import { schedule, type Tick } from "../src/sources.js";
import { fakeAgent } from "../src/testing.js";

const weekly = { cron: "0 17 * * 5", timezone: "Europe/Berlin" };
const tick: Tick = { scheduledAt: "2027-01-08T16:00:00.000Z", startedAt: "2027-01-08T16:00:02.310Z" };
const request = () => new Request("schedule:weekly", { method: "POST", body: JSON.stringify(tick) });

describe("schedule", () => {
  it("is a source that calls the function with the tick", async () => {
    const source = schedule(weekly, async (tick, agent) => {
      await agent.session("weekly").send(`Planned for ${tick.scheduledAt}, begun at ${tick.startedAt}`);
    });
    expect(source).toEqual({ schedule: weekly, fetch: expect.any(Function) });
    const agent = fakeAgent();
    await source.fetch(request(), agent, { state: undefined });
    expect(agent.sent).toEqual([
      { session: "weekly", text: "Planned for 2027-01-08T16:00:00.000Z, begun at 2027-01-08T16:00:02.310Z" },
    ]);
  });

  it("fails when the function fails", async () => {
    const source = schedule(weekly, async () => {
      throw new Error("nobody is there");
    });
    await expect(source.fetch(request(), fakeAgent(), { state: undefined })).rejects.toThrow("nobody is there");
  });

  it.each([
    { cron: "*/10 * * * *", timezone: "UTC" },
    { cron: " 5/20  8-18 1,15 JAN-MAR mon ", timezone: "America/Argentina/Buenos_Aires" },
    { at: "2027-01-05T09:00:00-05:00" },
    { at: "2027-01-05T14:00Z" },
    { at: new Date(0).toISOString() },
  ])("takes %j", (when) => {
    expect(schedule(when, () => {}).schedule).toEqual(when);
  });

  const nothing = () => {};
  const usage = "schedule() takes { cron, timezone } or { at }";
  const zone = 'a cron needs a timezone, an IANA name such as "Europe/Berlin"';
  const fields = "cron must have five fields, minute, hour, day of month, month and day of week, not";
  const moment = 'at must be a moment in ISO 8601 with its offset, such as "2027-01-05T09:00:00-05:00", not';
  it.each<[string, unknown[], string]>([
    ["nothing", [], `${usage}, and then the function to run`],
    ["a cron alone", ["0 17 * * 5", nothing], `${usage}, and then the function to run`],
    ["another key", [{ every: "10m" }, nothing], `${usage}, and then the function to run`],
    ["no function", [weekly], `${usage}, and then the function to run`],
    ["the function first", [nothing, weekly], `${usage}, and then the function to run`],
    ["both", [{ ...weekly, at: "2027-01-05T14:00Z" }, nothing], `${usage}, not both`],
    ["no time zone", [{ cron: "0 17 * * 5" }, nothing], zone],
    ["an empty time zone", [{ cron: "0 17 * * 5", timezone: "" }, nothing], zone],
    ["a field for seconds", [{ ...weekly, cron: "0 0 17 * * 5" }, nothing], `${fields} "0 0 17 * * 5"`],
    ["a name for a time", [{ ...weekly, cron: "@daily" }, nothing], `${fields} "@daily"`],
    ["a number", [{ ...weekly, cron: 5 }, nothing], `${fields} 5`],
    ["a moment without its offset", [{ at: "2027-01-05T09:00:00" }, nothing], `${moment} "2027-01-05T09:00:00"`],
    ["a day", [{ at: "2027-01-05" }, nothing], `${moment} "2027-01-05"`],
    ["milliseconds", [{ at: 1799157600000 }, nothing], `${moment} 1799157600000`],
    ["a Date", [{ at: new Date(NaN) }, nothing], `${moment} Invalid Date`],
  ])("refuses %s", (_, args, sentence) => {
    expect(() => (schedule as (...args: unknown[]) => unknown)(...args)).toThrow(new Error(sentence));
  });
});
