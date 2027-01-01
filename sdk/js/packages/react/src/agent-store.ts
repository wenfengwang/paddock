// SPDX-License-Identifier: Apache-2.0

import type { Agent, AgentSubscription, AgentUpdate } from "@paddockai/client";
import { WatchedStore } from "./watched-store";

export class AgentStore extends WatchedStore<AgentUpdate> {
  agent: Agent | null = null;

  protected watch(): AgentSubscription {
    return this.client.agent(this.id).watch();
  }

  protected reset(): void {
    this.agent = null;
  }

  protected apply(u: AgentUpdate): void {
    if (u.kind !== "snapshot" && u.kind !== "agent") return;
    if (u.kind === "snapshot") this.snapshot();
    this.agent = u.agent;
    this.changed();
  }
}
