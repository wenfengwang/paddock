// SPDX-License-Identifier: Apache-2.0

import { expect, test, type Page } from "@playwright/test";
import { open } from "./page";

test.beforeEach(async ({ page }) => {
  await open(page);
  await page.evaluate(() => window.harness.snapshot(1, 3));
});

function sends(page: Page): Promise<string[]> {
  return page.evaluate(() => window.harness.sends);
}

function enter(page: Page, init: { isComposing?: boolean; keyCode?: number }): Promise<boolean> {
  return page.locator("#input").evaluate((el, o) => {
    const event = new KeyboardEvent("keydown", {
      key: "Enter",
      code: "Enter",
      bubbles: true,
      cancelable: true,
      isComposing: o.isComposing ?? false,
    });
    if (o.keyCode !== undefined) Object.defineProperty(event, "keyCode", { value: o.keyCode });
    el.dispatchEvent(event);
    return event.defaultPrevented;
  }, init);
}

test("Enter sends, clears the input and keeps the focus", async ({ page }) => {
  const input = page.locator("#input");
  await input.click();
  await page.keyboard.type("hello there");
  await page.keyboard.press("Enter");
  await expect.poll(() => sends(page)).toEqual(["hello there"]);
  await expect(input).toHaveValue("");
  await expect(input).toBeFocused();
});

test("Shift+Enter breaks the line and does not send", async ({ page }) => {
  const input = page.locator("#input");
  await input.click();
  await page.keyboard.type("one");
  await page.keyboard.press("Shift+Enter");
  await page.keyboard.type("two");
  await expect(input).toHaveValue("one\ntwo");
  expect(await sends(page)).toEqual([]);
});

test("Enter with nothing to send inserts no line break", async ({ page }) => {
  const input = page.locator("#input");
  await input.click();
  await page.keyboard.press("Enter");
  await expect(input).toHaveValue("");
  await page.keyboard.type("   ");
  await page.keyboard.press("Enter");
  await expect(input).toHaveValue("   ");
  expect(await sends(page)).toEqual([]);
});

test("an Enter while an input method composes never sends", async ({ page }) => {
  await page.locator("#input").fill("にほんご");
  expect(await enter(page, { isComposing: true })).toBe(false);
  expect(await enter(page, { keyCode: 229 })).toBe(false);
  expect(await sends(page)).toEqual([]);
  await expect(page.locator("#input")).toHaveValue("にほんご");
  expect(await enter(page, {})).toBe(true);
  await expect.poll(() => sends(page)).toEqual(["にほんご"]);
});

test("focus() focuses the input inside the click that called it", async ({ page }) => {
  await page.locator("#focus").click();
  expect(await page.evaluate(() => window.harness.focusedInClick)).toBe(true);
  await expect(page.locator("#input")).toBeFocused();
});

test("pasted files become attachments; pasted text goes into the input", async ({ page }) => {
  const prevented = await page.locator("#input").evaluate((el) => {
    const data = new DataTransfer();
    data.items.add(new File(["png"], "shot.png", { type: "image/png" }));
    const event = new Event("paste", { bubbles: true, cancelable: true });
    Object.defineProperty(event, "clipboardData", { value: data });
    el.dispatchEvent(event);
    return event.defaultPrevented;
  });
  expect(prevented).toBe(true);
  await expect(page.locator("#attachments")).toHaveText("1");
  expect(await page.evaluate(() => window.harness.attachments)).toEqual(["shot.png"]);

  const textPrevented = await page.locator("#input").evaluate((el) => {
    const data = new DataTransfer();
    data.setData("text/plain", "words");
    const event = new Event("paste", { bubbles: true, cancelable: true });
    Object.defineProperty(event, "clipboardData", { value: data });
    el.dispatchEvent(event);
    return event.defaultPrevented;
  });
  expect(textPrevented).toBe(false);
  await expect(page.locator("#attachments")).toHaveText("1");
});

test("dropped files become attachments", async ({ page }) => {
  const result = await page.locator("#input").evaluate((el) => {
    const data = new DataTransfer();
    data.items.add(new File(["a"], "a.txt", { type: "text/plain" }));
    data.items.add(new File(["b"], "b.txt", { type: "text/plain" }));
    const over = new Event("dragover", { bubbles: true, cancelable: true });
    Object.defineProperty(over, "dataTransfer", { value: data });
    el.dispatchEvent(over);
    const drop = new Event("drop", { bubbles: true, cancelable: true });
    Object.defineProperty(drop, "dataTransfer", { value: data });
    el.dispatchEvent(drop);
    return { over: over.defaultPrevented, drop: drop.defaultPrevented };
  });
  expect(result).toEqual({ over: true, drop: true });
  await expect.poll(() => page.evaluate(() => window.harness.attachments)).toEqual(["a.txt", "b.txt"]);
});
