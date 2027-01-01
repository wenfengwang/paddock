// SPDX-License-Identifier: Apache-2.0

import reactHooks from "eslint-plugin-react-hooks";
import tseslint from "typescript-eslint";
import root from "../eslint.config.mjs";

export default tseslint.config(
  {
    files: ["e2e/**/*.ts", "test/**/*.ts", "playwright.config.ts"],
    extends: [root.filter((c) => c.name !== "paddock/platform-contract")],
  },
  {
    files: ["src/**/*.{ts,tsx}"],
    languageOptions: { parser: tseslint.parser },
    extends: [reactHooks.configs.flat.recommended],
    linterOptions: { reportUnusedDisableDirectives: "error" },
  },
);
