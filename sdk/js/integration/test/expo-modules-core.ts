// SPDX-License-Identifier: Apache-2.0

declare const globalThis: { expo: { modules: Record<string, unknown> } };

export function requireNativeModule<T>(name: string): T {
  const module = globalThis.expo.modules[name];
  if (!module) throw new Error(`Cannot find native module '${name}'`);
  return module as T;
}
