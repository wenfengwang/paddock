// SPDX-License-Identifier: Apache-2.0

type NodeProcess = { env?: Record<string, string | undefined> };

export function env(name: string): string | undefined {
  return (globalThis as { process?: NodeProcess }).process?.env?.[name] || undefined;
}
