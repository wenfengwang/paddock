// SPDX-License-Identifier: Apache-2.0

import {
  type AuthorOption,
  Exec,
  agentConfig,
  type AgentConfigWriteOptions,
  type ConfigHandle,
  type Transport,
} from "@paddockai/wire";
import { AgentServerRoutes, Inbox, Secrets } from "@paddockai/wire/server";
import { Commits, Definition } from "./commits";
import { Events } from "./events";

/** An agent handle of the server SDK: local, it sends no request when made and holds no data of the agent. */
export class AgentHandle extends AgentServerRoutes {
  /** The commits of the agent's directory: the versions of its instructions, skills, config and inbox entries. */
  readonly commits: Commits;
  /** The files of the agent's live version. */
  readonly definition: Definition;
  /** The agent's inbox entries and their events. */
  readonly inbox: Inbox;
  readonly exec: Exec;
  readonly secrets: Secrets;
  /**
   * The agent's config, which its paddock.yaml holds: a write is a commit that changes the file. It clears the
   * sessions' own values only with resetSessions.
   */
  readonly config: ConfigHandle<AgentConfigWriteOptions & AuthorOption>;
  /** The agent's raw event log. */
  readonly events: Events;

  constructor(id: string, transport: Transport) {
    super(id, transport);
    this.commits = new Commits(transport, this.at("commits"));
    this.definition = new Definition(transport, this.at("definition"));
    this.inbox = new Inbox(transport, this.at("inbox"));
    this.exec = new Exec(transport, this.at("exec"));
    this.secrets = new Secrets(transport, this.at("secrets"));
    this.config = agentConfig<AgentConfigWriteOptions & AuthorOption>(transport, this.path);
    this.events = new Events(transport, this.path);
  }
}
