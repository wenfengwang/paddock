// SPDX-License-Identifier: Apache-2.0

import { expect, test, type Page } from "@playwright/test";
import { atBottom, following, frame, open, scrollState, settled, type AppOptions } from "./page";

async function wheelUp(page: Page, dy = 300): Promise<void> {
  await page.locator("#viewport").hover();
  await page.mouse.wheel(0, -dy);
  await expect.poll(async () => (await scrollState(page)).fromBottom).toBeGreaterThan(64);
  await settled(page);
}

async function firstVisible(page: Page): Promise<{ id: string; offset: number }> {
  return page.locator("#viewport").evaluate((viewport) => {
    const top = viewport.getBoundingClientRect().top;
    const rows = Array.from(viewport.querySelectorAll("[data-entry]"));
    const row = rows.find((r) => r.getBoundingClientRect().bottom > top) as HTMLElement;
    return { id: row.dataset.entry as string, offset: row.getBoundingClientRect().top - top };
  });
}

async function offsetOf(page: Page, id: string): Promise<number> {
  return page.locator("#viewport").evaluate((viewport, entry) => {
    const row = viewport.querySelector(`[data-entry="${entry}"]`) as HTMLElement;
    return row.getBoundingClientRect().top - viewport.getBoundingClientRect().top;
  }, id);
}

async function wheelToTop(page: Page): Promise<void> {
  await page.locator("#viewport").hover();
  for (let i = 0; i < 20 && (await scrollState(page)).top > 64; i++) await page.mouse.wheel(0, -600);
}

interface Keys {
  key: string;
  ctrlKey?: boolean;
  metaKey?: boolean;
  altKey?: boolean;
  shiftKey?: boolean;
}

async function keydown(page: Page, selector: string, init: Keys): Promise<void> {
  await page
    .locator(selector)
    .evaluate(
      (el, i) => el.dispatchEvent(new KeyboardEvent("keydown", { bubbles: true, cancelable: true, ...i })),
      init,
    );
}

const pageUpKeys: [string, Keys][] = [
  ["PageUp", { key: "PageUp" }],
  ["Home", { key: "Home" }],
  ["Ctrl+Home", { key: "Home", ctrlKey: true }],
  ["Shift+Space", { key: " ", shiftKey: true }],
];

const appleArrowKeys: [string, Keys][] = [
  ["Cmd+ArrowUp", { key: "ArrowUp", metaKey: true }],
  ["Option+ArrowUp", { key: "ArrowUp", altKey: true }],
];

async function platform(page: Page, value: string): Promise<void> {
  await page.evaluate((v) => Object.defineProperty(navigator, "platform", { value: v, configurable: true }), value);
}

test.describe("with the load-earlier button as the content's first child", () => {
  test.beforeEach(async ({ page }) => {
    await open(page);
  });

  test("starts at the bottom once the timeline has content, and follows growth", async ({ page }) => {
    await expect(page.locator("#viewport")).toHaveAttribute("role", "log");
    await expect(page.locator("#viewport")).toHaveAttribute("tabindex", "0");
    await expect(page.locator("#viewport")).toHaveAttribute("aria-relevant", "additions");
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await following(page, true);
    expect((await scrollState(page)).top).toBeGreaterThan(0);

    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);

    await page.evaluate(() => window.harness.grow(31, 40));
    await expect(page.getByText("turn 31 line 40")).toBeVisible();
    await atBottom(page);
    await following(page, true);
  });

  test("stops following when the user scrolls up, without moving what they read", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await wheelUp(page);
    await following(page, false);
    const before = await firstVisible(page);
    const top = (await scrollState(page)).top;

    await page.evaluate(() => window.harness.addTurn(10));
    await page.evaluate(() => window.harness.grow(30, 30));
    await expect(page.getByText("turn 30 line 30")).toBeAttached();
    await frame(page);
    expect((await scrollState(page)).top).toBeCloseTo(top, 0);
    expect(await offsetOf(page, before.id)).toBeCloseTo(before.offset, 0);
    await following(page, false);
  });

  test("leaves on keyboard scrolling and resumes on End", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.locator("#viewport").focus();
    await page.keyboard.press("PageUp");
    await following(page, false);
    await expect.poll(async () => (await scrollState(page)).fromBottom).toBeGreaterThan(64);

    await page.keyboard.press("End");
    await following(page, true);
    await atBottom(page);
    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
  });

  for (const [name, init] of pageUpKeys) {
    test(`${name} on the timeline leaves before the view moves`, async ({ page }) => {
      await page.evaluate(() => window.harness.snapshot(1, 30));
      await atBottom(page);
      const top = (await scrollState(page)).top;
      await keydown(page, "#viewport", init);
      await following(page, false);
      expect((await scrollState(page)).top).toBe(top);
    });
  }

  for (const [name, init] of appleArrowKeys) {
    test(`${name} on the timeline leaves before the view moves on macOS`, async ({ page }) => {
      await platform(page, "MacIntel");
      await page.evaluate(() => window.harness.snapshot(1, 30));
      await atBottom(page);
      const top = (await scrollState(page)).top;
      await keydown(page, "#viewport", init);
      await following(page, false);
      expect((await scrollState(page)).top).toBe(top);
    });

    test(`${name} on the timeline keeps following on other platforms`, async ({ page }) => {
      await platform(page, "Win32");
      await page.evaluate(() => window.harness.snapshot(1, 30));
      await atBottom(page);
      await keydown(page, "#viewport", init);
      await frame(page);
      await following(page, true);
    });
  }

  test("Home on a row inside the timeline keeps following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await keydown(page, '[data-entry="t30"]', { key: "Home" });
    await frame(page);
    await following(page, true);
    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
  });

  test("Ctrl+Alt+PageUp on the timeline keeps following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await keydown(page, "#viewport", { key: "PageUp", ctrlKey: true, altKey: true });
    await frame(page);
    await following(page, true);
    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
  });

  test("Home typed in the composer keeps following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.locator("#input").fill("hello");
    await page.locator("#input").press("Home");
    await frame(page);
    await following(page, true);
    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
  });

  test("resumes when the user scrolls back to the bottom", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await wheelUp(page);
    await following(page, false);
    await page.mouse.wheel(0, 2000);
    await following(page, true);
    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
  });

  test("scrollToBottom resumes following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await wheelUp(page);
    await following(page, false);
    await page.locator("#bottom").click();
    await following(page, true);
    await atBottom(page);
  });

  test("a send from the composer resumes following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await wheelUp(page);
    await following(page, false);
    await page.locator("#input").fill("hello");
    await page.locator("#input").press("Enter");
    await following(page, true);
    await atBottom(page);
    expect(await page.evaluate(() => window.harness.sends)).toEqual(["hello"]);
  });

  test("a small scroll up that stays near the bottom keeps following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.locator("#viewport").hover();
    await page.mouse.wheel(0, -30);
    await expect.poll(async () => (await scrollState(page)).fromBottom).toBeGreaterThan(1);
    await settled(page);
    expect((await scrollState(page)).fromBottom).toBeLessThanOrEqual(64);
    await following(page, true);
    await page.waitForTimeout(400);

    await page.evaluate(() => window.harness.grow(30, 40));
    await expect(page.getByText("turn 30 line 40")).toBeVisible();
    await atBottom(page);
    await following(page, true);
  });

  test("ArrowUp on the timeline near the bottom keeps following while it grows", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.locator("#viewport").focus();
    await page.keyboard.press("ArrowUp");
    await expect.poll(async () => (await scrollState(page)).fromBottom).toBeGreaterThan(1);
    await settled(page);
    expect((await scrollState(page)).fromBottom).toBeLessThanOrEqual(64);
    await following(page, true);
    await page.waitForTimeout(400);

    await page.evaluate(() => window.harness.addTurn(10));
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
    await following(page, true);
  });

  test("content that arrives right after a small scroll up keeps following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.locator("#viewport").hover();
    await page.mouse.wheel(0, -30);
    await page.evaluate(() => window.harness.grow(30, 40));
    await expect(page.getByText("turn 30 line 40")).toBeAttached();
    await atBottom(page);
    await following(page, true);
  });

  test("content that arrives right after ArrowUp near the bottom keeps following", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.locator("#viewport").focus();
    await page.keyboard.press("ArrowUp");
    await page.evaluate(() => window.harness.addTurn(10));
    await expect(page.locator('[data-entry="t31"]')).toBeAttached();
    await atBottom(page);
    await following(page, true);
  });

  test("a little content right after a nudge up still ends at the bottom", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.locator("#viewport").hover();
    await page.mouse.wheel(0, -5);
    await page.evaluate(() => window.harness.grow(30, 4));
    await expect(page.getByText("turn 30 line 4")).toBeAttached();
    await atBottom(page);
    await following(page, true);
  });

  loadTests();
});

test.describe("with the load-earlier button wrapped in the content's first child", () => {
  test.beforeEach(async ({ page }) => {
    await open(page, { layout: "wrapped" });
  });
  loadTests();
});

test.describe("with the load-earlier button outside the content", () => {
  test.beforeEach(async ({ page }) => {
    await open(page, { layout: "outside" });
  });
  loadTests();
});

function loadTests(): void {
  test(`growth inside the first entry does not move it while reading at the top`, async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await expect(page.locator("#load")).toBeHidden();
    await wheelToTop(page);
    await page.mouse.wheel(0, -600);
    await expect.poll(async () => (await scrollState(page)).top).toBe(0);
    await settled(page);
    await following(page, false);
    const before = await offsetOf(page, "t1");

    await page.evaluate(() => window.harness.grow(1, 20));
    await expect(page.getByText("turn 1 line 20")).toBeVisible();
    await frame(page);
    expect(await offsetOf(page, "t1")).toBeCloseTo(before, 0);
    expect((await scrollState(page)).top).toBe(0);
  });

  test(`loads earlier turns near the top and keeps the reading position`, async ({ page }) => {
    await page.evaluate(() => {
      window.harness.holdHistory(10);
      window.harness.snapshot(21, 40);
    });
    await atBottom(page);
    await expect(page.locator("#load")).toBeVisible();
    await wheelToTop(page);
    await expect.poll(() => page.evaluate(() => window.harness.historyCalls)).toBe(1);
    await settled(page);
    await expect(page.locator("#load")).toBeDisabled();
    await expect(page.locator("#load")).toHaveAttribute("aria-busy", "true");
    await page.mouse.wheel(0, -100);
    await frame(page);
    expect(await page.evaluate(() => window.harness.historyCalls)).toBe(1);

    const before = await firstVisible(page);
    await page.evaluate(() => window.harness.release());
    await expect(page.locator('[data-entry="t11"]')).toBeAttached();
    await frame(page);
    expect(await offsetOf(page, before.id)).toBeCloseTo(before.offset, 0);
    expect((await scrollState(page)).top).toBeGreaterThan(64);
    await expect(page.locator("#load")).toBeEnabled();
    await following(page, false);
  });

  test(`the load-earlier button loads, keeps the position, and hides when there is no more`, async ({ page }) => {
    await page.evaluate(() => {
      window.harness.holdHistory(10);
      window.harness.snapshot(11, 40);
    });
    await atBottom(page);
    await wheelUp(page, 500);
    const before = await firstVisible(page);
    await page.locator("#load").evaluate((b: HTMLButtonElement) => b.click());
    await expect.poll(() => page.evaluate(() => window.harness.historyCalls)).toBe(1);
    await page.evaluate(() => window.harness.release());
    await expect(page.locator('[data-entry="t1"]')).toBeAttached();
    await frame(page);
    expect(await offsetOf(page, before.id)).toBeCloseTo(before.offset, 0);
    await expect(page.locator("#load")).toBeHidden();
  });
}

for (const react of [18, 19] as const) {
  test(`under StrictMode on React ${react} it still follows growth inside an item`, async ({ page }) => {
    await open(page, { react, strict: true });
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await page.evaluate(() => window.harness.grow(30, 40));
    await expect(page.getByText("turn 30 line 40")).toBeVisible();
    await atBottom(page);
    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
    await following(page, true);
  });
}

test.describe("switching what the timeline shows without a remount", () => {
  test.beforeEach(async ({ page }) => {
    await open(page);
  });

  test("a new session starts at its bottom and follows, and so does the session switched back to", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
    await wheelUp(page);
    await following(page, false);

    await page.evaluate(() => {
      window.harness.show("ses_2");
      window.harness.snapshot(1, 30, "ses_2");
    });
    await expect(page.getByText("ses_2 turn 30 line 3")).toBeVisible();
    await following(page, true);
    await atBottom(page);
    await page.evaluate(() => window.harness.grow(30, 40, "ses_2"));
    await expect(page.getByText("ses_2 turn 30 line 40")).toBeVisible();
    await atBottom(page);

    await wheelUp(page);
    await following(page, false);
    await page.evaluate(() => window.harness.show("ses_1"));
    await expect(page.locator('[data-entry="t30"]')).toBeVisible();
    await following(page, true);
    await atBottom(page);
  });

  test("a child thread starts at its bottom and follows its own growth", async ({ page }) => {
    await page.evaluate(() => window.harness.snapshot(1, 30, "ses_1", { th_1: [1, 30] }));
    await atBottom(page);
    await wheelUp(page);
    await following(page, false);

    await page.evaluate(() => window.harness.show("ses_1", "th_1"));
    await expect(page.getByText("th_1 turn 30 line 3")).toBeVisible();
    await following(page, true);
    await atBottom(page);
    await page.evaluate(() => window.harness.addTurn(3, "ses_1", "th_1"));
    await expect(page.locator('[data-entry="th_1-t31"]')).toBeVisible();
    await atBottom(page);
    await page.evaluate(() => window.harness.grow(31, 40, "ses_1", "th_1"));
    await expect(page.getByText("th_1 turn 31 line 40")).toBeVisible();
    await atBottom(page);

    await wheelUp(page);
    await following(page, false);
    await page.evaluate(() => window.harness.show("ses_1"));
    await expect(page.locator('[data-entry="t30"]')).toBeVisible();
    await following(page, true);
    await atBottom(page);
  });

  test("a child thread loads its earlier turns and keeps the reading position", async ({ page }) => {
    await page.evaluate(() => {
      window.harness.holdHistory(10);
      window.harness.snapshot(1, 10, "ses_1", { th_1: [21, 40] });
      window.harness.show("ses_1", "th_1");
    });
    await expect(page.getByText("th_1 turn 40 line 3")).toBeVisible();
    await atBottom(page);
    await wheelToTop(page);
    await expect.poll(() => page.evaluate(() => window.harness.historyCalls)).toBe(1);
    await settled(page);
    const before = await firstVisible(page);
    await page.evaluate(() => window.harness.release());
    await expect(page.locator('[data-entry="th_1-t11"]')).toBeAttached();
    await frame(page);
    expect(await offsetOf(page, before.id)).toBeCloseTo(before.offset, 0);
    await following(page, false);
  });
});

test.describe("with widgets and scroll regions inside the timeline", () => {
  const options: AppOptions = { widgets: true };

  test.beforeEach(async ({ page }) => {
    await open(page, options);
    await page.evaluate(() => window.harness.snapshot(1, 30));
    await atBottom(page);
  });

  async function focusVisibleRadio(page: Page): Promise<string> {
    return page.locator("#viewport").evaluate((viewport) => {
      const box = viewport.getBoundingClientRect();
      const radio = Array.from(viewport.querySelectorAll<HTMLElement>('[role="radio"]')).find((r) => {
        const rect = r.getBoundingClientRect();
        return rect.top >= box.top && rect.bottom <= box.bottom;
      }) as HTMLElement;
      radio.focus({ preventScroll: true });
      return radio.id;
    });
  }

  test("keys a widget handles neither leave nor jump", async ({ page }) => {
    await focusVisibleRadio(page);
    await page.keyboard.press("ArrowUp");
    await page.keyboard.press("Home");
    await frame(page);
    await following(page, true);

    await wheelUp(page);
    await following(page, false);
    const top = (await scrollState(page)).top;
    await focusVisibleRadio(page);
    await page.keyboard.press("End");
    await frame(page);
    await following(page, false);
    expect((await scrollState(page)).top).toBeCloseTo(top, 0);
  });

  test("a wheel that scrolls an inner region does not leave", async ({ page }) => {
    const code = page.locator("#code-t30");
    const start = await code.evaluate((el) => {
      el.scrollTop = el.scrollHeight;
      return el.scrollTop;
    });
    expect(start).toBeGreaterThan(0);
    await code.hover();
    await page.mouse.wheel(0, -40);
    await expect.poll(() => code.evaluate((el) => el.scrollTop)).toBeLessThan(start);
    await frame(page);
    await following(page, true);
    await page.evaluate(() => window.harness.addTurn());
    await expect(page.locator('[data-entry="t31"]')).toBeVisible();
    await atBottom(page);
  });
});
