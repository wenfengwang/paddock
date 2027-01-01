// SPDX-License-Identifier: Apache-2.0

import { webcrypto } from "node:crypto";
import { mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { createContext, runInContext, type Context } from "node:vm";
import { transformSync } from "@babel/core";
import { build, type Plugin } from "esbuild";
import { nativeModules, type NativeModules } from "./native-modules";

const require = createRequire(import.meta.url);
const expo = dirname(realpathSync(require.resolve("expo/package.json")));
const reactNative = dirname(realpathSync(require.resolve("react-native/package.json")));
const expoRequire = createRequire(join(expo, "package.json"));
const babelPresetExpoRequire = createRequire(expoRequire.resolve("babel-preset-expo/package.json"));
const reactNativeFlow = [
  [babelPresetExpoRequire.resolve("babel-plugin-syntax-hermes-parser"), { parseLangTypes: "flow" }],
  createRequire(require.resolve("@react-native/babel-preset")).resolve("@babel/plugin-transform-flow-strip-types"),
];

const reactNativeSources: Plugin = {
  name: "react-native-sources",
  setup(b) {
    b.onResolve({ filter: /[\\/]TurboModule[\\/]TurboModuleRegistry$/ }, () => ({
      path: fileURLToPath(new URL("./turbo-module-registry.ts", import.meta.url)),
    }));
    b.onResolve({ filter: /^expo-modules-core$/ }, () => ({
      path: fileURLToPath(new URL("./expo-modules-core.ts", import.meta.url)),
    }));
    b.onLoad({ filter: /[\\/]node_modules[\\/]react-native[\\/].*\.js$/ }, (args) => ({
      contents: transformSync(readFileSync(args.path, "utf8"), {
        babelrc: false,
        configFile: false,
        filename: args.path,
        sourceType: "module",
        plugins: reactNativeFlow,
      })!.code!,
      loader: "js",
    }));
  },
};

export interface BundleOptions {
  define?: Record<string, string>;
  plugins?: Plugin[];
  resolveExtensions?: string[];
}

/** Bundles an entry as an IIFE for Hermes: esbuild, then React Native's Babel preset, then esbuild again. */
export async function hermesBundle(entry: string, globalName: string, options: BundleOptions = {}): Promise<string> {
  const bundled = await build({
    entryPoints: [entry],
    bundle: true,
    write: false,
    format: "esm",
    platform: "neutral",
    mainFields: ["react-native", "module", "main"],
    ...options,
  });
  const transformed = transformSync(bundled.outputFiles[0]!.text, {
    babelrc: false,
    configFile: false,
    sourceType: "module",
    presets: [[require.resolve("@react-native/babel-preset"), { disableImportExportTransform: true }]],
  });
  const rebundled = await build({
    stdin: { contents: transformed!.code!, resolveDir: dirname(require.resolve("@babel/runtime/package.json")) },
    bundle: true,
    write: false,
    format: "iife",
    globalName,
    platform: "neutral",
  });
  return rebundled.outputFiles[0]!.text;
}

/**
 * The JavaScript an Expo 58 app runs before its own code, from the react-native and expo packages themselves: React
 * Native's setUpXHR (whatwg-fetch's fetch, Headers, Request and Response, its Blob, File, FileReader, FormData,
 * WebSocket, AbortController and AbortSignal), then what Expo's winter runtime replaces: URL, URLSearchParams,
 * DOMException, the FormData patch and fetch, which becomes expo/fetch.
 */
export async function reactNativeRuntimeSource(): Promise<string> {
  const dir = mkdtempSync(join(tmpdir(), "paddock-rn-runtime-"));
  try {
    const entry = join(dir, "react-native-runtime.js");
    const winter = join(expo, "build/winter");
    writeFileSync(
      entry,
      [
        `import ${JSON.stringify(join(reactNative, "Libraries/Core/setUpXHR.js"))};`,
        `import { installGlobal } from ${JSON.stringify(join(winter, "installGlobal.js"))};`,
        `import { installFormDataPatch } from ${JSON.stringify(join(winter, "FormData.js"))};`,
        `import * as url from ${JSON.stringify(join(winter, "url.js"))};`,
        `import { DOMException } from ${JSON.stringify(join(winter, "DOMException.js"))};`,
        `import { fetch } from ${JSON.stringify(join(winter, "fetch/index.js"))};`,
        `import RCTDeviceEventEmitter from ${JSON.stringify(join(reactNative, "Libraries/EventEmitter/RCTDeviceEventEmitter.js"))};`,
        `export function install() {`,
        `  installGlobal("URL", () => url.URL);`,
        `  installGlobal("URLSearchParams", () => url.URLSearchParams);`,
        `  installGlobal("DOMException", () => DOMException);`,
        `  installFormDataPatch(globalThis.FormData);`,
        `  if (!globalThis.Headers) throw new Error("React Native's fetch polyfill did not install Headers");`,
        `  installGlobal("fetch", () => fetch);`,
        `}`,
        `export { RCTDeviceEventEmitter };`,
      ].join("\n"),
    );
    return await hermesBundle(entry, "ReactNativeRuntime", {
      define: { __DEV__: "false", "process.env.NODE_ENV": JSON.stringify("production") },
      plugins: [reactNativeSources],
      resolveExtensions: [".ios.js", ".native.js", ".js", ".ts", ".json"],
    });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

export interface ReactNativeRuntime {
  context: Context;
  /** The global fetch, expo/fetch, as Expo 58 installs it. */
  fetch: typeof globalThis.fetch;
  Blob: typeof Blob;
  ReadableStream: typeof ReadableStream;
  /** The request bodies expo/fetch's native side was given, in order. */
  bodies: Uint8Array[];
  native: NativeModules;
  /** Runs a script bundled by hermesBundle in the runtime and returns its global. */
  load<T>(source: string, globalName: string): T;
}

/**
 * A Node vm context with the globals of an Expo 58 app on Hermes. What comes from Node: the engine's built-ins,
 * timers, TextEncoder, TextDecoder, atob and btoa, which Hermes has natively, and crypto.getRandomValues, which an app installs
 * (react-native-get-random-values or expo-crypto); crypto.randomUUID is left out. Every other web global is the
 * react-native and expo packages' own JavaScript, over native modules that are stand-ins (native-modules.ts).
 */
export function reactNativeRuntime(runtimeSource: string): ReactNativeRuntime {
  const native = nativeModules();
  const context = createContext({
    console,
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
    setImmediate,
    queueMicrotask,
    performance,
    TextEncoder,
    TextDecoder,
    atob,
    btoa,
    crypto: { getRandomValues: <T extends ArrayBufferView>(a: T) => webcrypto.getRandomValues(a as never) as T },
    nativeModuleProxy: native.modules,
    expo: { modules: native.expo },
  });
  context.global = context;
  runInContext(readFileSync(join(expo, "virtual/streams.js"), "utf8"), context);
  runInContext(runtimeSource, context);
  runInContext("ReactNativeRuntime.install()", context);
  native.connect(runInContext("ReactNativeRuntime.RCTDeviceEventEmitter", context));
  return {
    context,
    fetch: runInContext("globalThis.fetch", context),
    Blob: runInContext("globalThis.Blob", context),
    ReadableStream: runInContext("globalThis.ReadableStream", context),
    bodies: native.bodies,
    native,
    load: <T>(source: string, globalName: string) => {
      runInContext(source, context);
      return runInContext(globalName, context) as T;
    },
  };
}
