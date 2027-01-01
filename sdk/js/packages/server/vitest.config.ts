// SPDX-License-Identifier: Apache-2.0

import { defineConfig } from "vitest/config";
import { version } from "./package.json";

export default defineConfig({
  define: { __PADDOCK_VERSION__: JSON.stringify(version) },
});
