// SPDX-License-Identifier: Apache-2.0

import js from "@eslint/js";
import tseslint from "typescript-eslint";

const outsideContract = [
  "Response",
  "Request",
  "Headers",
  "ReadableStream",
  "WritableStream",
  "TransformStream",
  "Blob",
  "File",
  "FormData",
  "URL",
  "URLSearchParams",
  "structuredClone",
  "atob",
  "btoa",
  "Buffer",
];
const platformContract =
  "Not in the SDK's platform contract (design/spec/264 section 8.5): implement it in the SDK, or use the injected fetch's objects.";

export default tseslint.config(
  { ignores: ["**/dist/**", "**/node_modules/**", "packages/wire/src/gen/**"] },
  js.configs.recommended,
  ...tseslint.configs.strict,
  {
    rules: {
      "@typescript-eslint/no-unused-vars": ["error", { argsIgnorePattern: "^_" }],
    },
  },
  {
    name: "paddock/platform-contract",
    files: ["packages/wire/src/**", "packages/client/src/**", "packages/react/src/**"],
    rules: {
      "no-restricted-globals": ["error", ...outsideContract.map((name) => ({ name, message: platformContract }))],
      "no-restricted-properties": [
        "error",
        { object: "crypto", property: "randomUUID", message: platformContract },
        ...outsideContract.map((property) => ({ object: "globalThis", property, message: platformContract })),
      ],
    },
  },
  {
    files: ["**/test/**"],
    rules: { "@typescript-eslint/no-non-null-assertion": "off" },
  },
);
