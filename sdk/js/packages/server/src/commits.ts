// SPDX-License-Identifier: Apache-2.0

import {
  type AuthorOption,
  filePath,
  longTimeoutMs,
  readContent,
  type AgentCommit,
  type RequestOptions,
  type RevertCommitRequest,
  type WriteOptions,
} from "@paddockai/wire";
import { CommitsRoutes, DefinitionRoutes } from "@paddockai/wire/server";

/**
 * The commits of an agent's directory, which holds all the agent is made of. A commit that passes the checks is the
 * agent's live version at once, whether the agent made it or a developer.
 */
export class Commits extends CommitsRoutes {
  /**
   * Takes back what a commit changed, with a commit of its own. commit is an id, or at least its first 7 characters.
   * 409 conflict(revert) when a later commit changed the same place.
   */
  async revert(commit: string, req: RevertCommitRequest = {}, o?: WriteOptions & AuthorOption): Promise<AgentCommit> {
    return await this.transport.request({
      method: "POST",
      path: this.path,
      json: { ...req, revert: commit },
      timeoutMs: longTimeoutMs,
      options: o,
    });
  }
}

/** The files of an agent's live version. They can be read while the sandbox sleeps. */
export class Definition extends DefinitionRoutes {
  /** The bytes of a file, by its path in the directory, such as paddock.yaml or skills/review/SKILL.md. */
  async read(path: string, o?: RequestOptions): Promise<Uint8Array> {
    return (await readContent(this.transport, this.at(filePath(path)), undefined, o)).data;
  }
}
