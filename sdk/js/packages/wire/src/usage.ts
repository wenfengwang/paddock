// SPDX-License-Identifier: Apache-2.0

/** A field that usage splits by; provider splits by a provider and its scope. */
export type UsageGroup = "agent" | "session" | "provider" | "model" | "mode";

/** What a usage read asks for. Usage is kept by the minute: from and to, RFC 3339 times, are widened to whole minutes. */
export interface UsageQuery {
  /** Left out, from the first usage. */
  from?: string;
  /** Left out, until now. */
  to?: string;
  /** Cuts the period by hour or by day, both UTC. */
  bucket?: "hour" | "day";
  /** With neither bucket nor group the answer is one row, the total. */
  group?: UsageGroup[];
}

/** What a project's usage read asks for. */
export interface ProjectUsageQuery extends UsageQuery {
  /** Only these agents' usage. An empty array is refused before sending. */
  agents?: string[];
}
