// SPDX-License-Identifier: Apache-2.0

import { defineConfig } from "tsup";
import { version } from "./package.json";

export default defineConfig({
  entry: ["src/index.ts"],
  format: ["esm", "cjs"],
  dts: true,
  noExternal: ["@paddockai/wire"],
  clean: true,
  target: "es2022",
  define: { __PADDOCK_VERSION__: JSON.stringify(version) },
});
