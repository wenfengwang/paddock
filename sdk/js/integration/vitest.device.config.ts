// SPDX-License-Identifier: Apache-2.0

import { defineConfig } from "vitest/config";

export default defineConfig({
  test: {
    globalSetup: ["./test/setup.ts"],
    include: ["rn-device/*.test.ts"],
    testTimeout: 1_800_000,
    hookTimeout: 600_000,
  },
});
