// SPDX-License-Identifier: Apache-2.0

import type { ClientToken } from "./types";

/**
 * What a client token's call is for: one session (client.session(id)) or a set of agents (client.agent(id)'s calls,
 * a one-element set). A client token never covers a whole project.
 */
export type TokenScope = { sessionId: string } | { agentIds: string[] };

/** What a client token allows beyond reading; sessions:manage includes everything sessions:send allows. */
export type Grant = ClientToken["grants"][number];
