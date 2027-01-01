// SPDX-License-Identifier: Apache-2.0

declare const globalThis: { nativeModuleProxy: Record<string, unknown> };

export function get<T>(name: string): T | null {
  return (globalThis.nativeModuleProxy[name] as T | undefined) ?? null;
}

export function getEnforcing<T>(name: string): T {
  const module = get<T>(name);
  if (!module) throw new Error(`TurboModuleRegistry.getEnforcing(...): '${name}' could not be found`);
  return module;
}
