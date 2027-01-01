// SPDX-License-Identifier: Apache-2.0

import type { RequestOptions, WriteOptions } from "./options";
import { Routes } from "./routes";
import type { Transport } from "./transport";
import type { ConfigLayers, ConfigPatch, MCPServerInput, MarketplaceInput, PluginInput, SkillInput } from "./types";

/** The options of a write of the agent's config. */
export interface AgentConfigWriteOptions extends WriteOptions {
  /** Also clear each session's own value of the same field, or its entry of the same name; default false. */
  resetSessions?: boolean;
}

/** The entries of one list of a config, by name. */
export class ConfigEntries<S, O extends WriteOptions> {
  protected readonly change: (name: string, entry: S | { enabled: boolean } | null, o?: O) => Promise<ConfigLayers>;

  constructor(config: ConfigHandle<O>, list: keyof ConfigPatch) {
    this.change = (name, entry, o) => config.update({ [list]: { [name]: entry } }, o);
  }

  /** Adds the entry, or replaces the one of that name. */
  async set(name: string, spec: S, o?: O): Promise<ConfigLayers> {
    return await this.change(name, spec, o);
  }

  /** Removes the entry of that name. On a session, the agent's entry of the same name applies again. */
  async remove(name: string, o?: O): Promise<ConfigLayers> {
    return await this.change(name, null, o);
  }
}

/** The entries of a list whose entries can be turned on and off. */
export class ToggleableConfigEntries<S, O extends WriteOptions> extends ConfigEntries<S, O> {
  /** Turns the entry on or off; on a session, also one that only the agent has. */
  async setEnabled(name: string, enabled: boolean, o?: O): Promise<ConfigLayers> {
    return await this.change(name, { enabled }, o);
  }
}

/**
 * The agent's config (agt.config), where a write is a commit that changes the agent's paddock.yaml, or a session's own
 * (ses.config), which covers the agent's for that session.
 */
export class ConfigHandle<O extends WriteOptions> extends Routes {
  readonly mcpServers = new ToggleableConfigEntries<MCPServerInput, O>(this, "mcpServers");
  readonly plugins = new ToggleableConfigEntries<PluginInput, O>(this, "plugins");
  readonly skills = new ToggleableConfigEntries<SkillInput, O>(this, "skills");
  readonly marketplaces = new ConfigEntries<MarketplaceInput, O>(this, "marketplaces");
  readonly #agentLayer: boolean;

  constructor(transport: Transport, path: string, agentLayer: boolean) {
    super(transport, path);
    this.#agentLayer = agentLayer;
  }

  /** The agent's config, the session's own on a session, and the two merged. */
  async get(o?: RequestOptions): Promise<ConfigLayers> {
    return await this.transport.request({ method: "GET", path: this.path, options: o });
  }

  /**
   * Changes the fields the patch gives; null removes a value, so that on a session the agent's applies again. The
   * entries of a list are changed by name, several at once if need be, and the methods of each list change one.
   */
  async update(patch: ConfigPatch, o?: O): Promise<ConfigLayers> {
    const reset = this.#agentLayer && (o as AgentConfigWriteOptions | undefined)?.resetSessions;
    return await this.transport.request({
      method: "PATCH",
      path: this.path,
      query: reset ? { resetSessions: true } : {},
      json: patch,
      options: o,
    });
  }
}

export function agentConfig<O extends AgentConfigWriteOptions>(
  transport: Transport,
  agentPath: string,
): ConfigHandle<O> {
  return new ConfigHandle<O>(transport, `${agentPath}/config`, true);
}

export function sessionConfig<O extends WriteOptions>(transport: Transport, sessionPath: string): ConfigHandle<O> {
  return new ConfigHandle<O>(transport, `${sessionPath}/config`, false);
}
