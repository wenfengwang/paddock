// SPDX-License-Identifier: AGPL-3.0-only

declare module "react-native-get-random-values";
declare module "expo/fetch" {
  export const fetch: typeof globalThis.fetch;
}
declare module "react-native" {
  export const AppState: {
    addEventListener(
      type: "change",
      listener: (state: "active" | "background" | "inactive" | "unknown" | "extension") => void,
    ): { remove(): void };
  };
}
