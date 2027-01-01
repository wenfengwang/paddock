// SPDX-License-Identifier: Apache-2.0

import { defineConfig } from "vitest/config";

export default defineConfig({
  test: {
    globalSetup: ["./test/setup.ts"],
    include: ["test/**/*.test.ts"],
    testTimeout: 180_000,
    fileParallelism: false,
    hookTimeout: 600_000,
  },
});
