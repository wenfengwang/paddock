// SPDX-License-Identifier: Apache-2.0

/** A fake agent that keeps what an inbox function sends, so that a test needs no paddock server. */

import type { Agent } from "./sources.js";

/** A message an inbox function sent. */
export interface SentMessage {
  /** The session's name or id, as the function gave it. */
  session: string;
  text: string;
  id?: string;
}

/** An Agent for tests. */
export interface FakeAgent extends Agent {
  /** The messages sent so far, in order. */
  readonly sent: SentMessage[];
}

/**
 * Makes a fake agent, to call an inbox function with.
 *
 * @example
 * const agent = fakeAgent();
 * await deploys(new Request("https://example.com", { method: "POST", body: '{"id":"7","app":"shop","status":"failed"}' }), agent);
 * expect(agent.sent).toEqual([{ session: "deploy-7", text: "The deploy of shop failed. Find out why.", id: "7" }]);
 */
export function fakeAgent(): FakeAgent {
  const sent: SentMessage[] = [];
  return {
    sent,
    session: (session) => ({
      send: async (text, options) => {
        sent.push({ session, text, ...options });
      },
    }),
  };
}
