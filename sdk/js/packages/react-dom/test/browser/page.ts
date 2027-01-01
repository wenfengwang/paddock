// SPDX-License-Identifier: Apache-2.0

import { buildSync } from "esbuild";
import { join } from "node:path";
import { expect, type Page } from "@playwright/test";

export interface AppOptions {
  react?: 18 | 19;
  strict?: boolean;
  layout?: "inside" | "wrapped" | "outside";
  widgets?: boolean;
}

const bundles = new Map<number, string>();

function app(react: 18 | 19): string {
  let bundle = bundles.get(react);
  if (bundle === undefined) {
    const alias: Record<string, string> = react === 18 ? { react: "react-18", "react-dom": "react-dom-18" } : {};
    bundle = buildSync({
      entryPoints: [join(import.meta.dirname, "app.ts")],
      absWorkingDir: join(import.meta.dirname, "..", ".."),
      bundle: true,
      write: false,
      format: "iife",
      target: "es2022",
      define: { "process.env.NODE_ENV": '"development"' },
      alias,
    }).outputFiles[0]!.text;
    bundles.set(react, bundle);
  }
  return bundle;
}

declare global {
  interface Window {
    harness: Harness;
  }
}

export interface Harness {
  historyCalls: number;
  sends: string[];
  attachments: string[];
  focusedInClick: boolean;
  snapshot(from: number, to: number, session?: string, threads?: Record<string, [number, number]>): void;
  addTurn(lines?: number, session?: string, thread?: string): void;
  grow(n: number, lines: number, session?: string, thread?: string): void;
  holdHistory(n: number): void;
  release(): void;
  show(session: string, thread?: string): void;
}

export async function open(page: Page, options: AppOptions = {}): Promise<void> {
  await page.setContent('<!doctype html><html><body style="margin:0"><div id="root"></div></body></html>');
  await page.evaluate((o) => Object.assign(window, { appOptions: o }), options);
  await page.addScriptTag({ content: app(options.react ?? 19) });
  await page.waitForFunction(() => "harness" in window);
}

export interface ScrollState {
  top: number;
  fromBottom: number;
  following: boolean;
}

export function scrollState(page: Page): Promise<ScrollState> {
  return page.locator("#viewport").evaluate((el) => ({
    top: el.scrollTop,
    fromBottom: el.scrollHeight - el.clientHeight - el.scrollTop,
    following: el.getAttribute("data-following") === "true",
  }));
}

export async function atBottom(page: Page): Promise<void> {
  await expect.poll(async () => (await scrollState(page)).fromBottom).toBeLessThanOrEqual(1);
}

export async function following(page: Page, value: boolean): Promise<void> {
  await expect(page.locator("#viewport")).toHaveAttribute("data-following", String(value));
}

export function frame(page: Page): Promise<void> {
  return page.evaluate(() => new Promise<void>((r) => requestAnimationFrame(() => requestAnimationFrame(() => r()))));
}

export async function settled(page: Page): Promise<void> {
  await page.locator("#viewport").evaluate(
    (el) =>
      new Promise<void>((resolve) => {
        let last = el.scrollTop;
        let still = 0;
        const check = () => {
          still = el.scrollTop === last ? still + 1 : 0;
          last = el.scrollTop;
          if (still >= 10) resolve();
          else requestAnimationFrame(check);
        };
        requestAnimationFrame(check);
      }),
  );
}
