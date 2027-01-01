// SPDX-License-Identifier: Apache-2.0

import { Paddock } from "@paddockai/server";
import { expect, test, type Page, type Route } from "@playwright/test";

test("the starter streams a reply, shows tool calls and a subagent, answers a question, stops a turn, and keeps a draft across sessions", async ({
  page,
}) => {
  await page.goto(`${process.env.PADDOCK_STARTER_URL}/agent/new`);
  const message = page.getByRole("textbox", { name: "Message" });
  const conversation = page.getByRole("log", { name: "Conversation" });

  await message.fill("stream");
  await message.press("Enter");
  await page.waitForURL(/\/agent\/ses_/);
  await expect
    .poll(
      async () => {
        const text = await conversation.innerText();
        return text.includes("one") && !text.includes("six");
      },
      { intervals: [50] },
    )
    .toBe(true);
  await expect(conversation.getByText("one two three four five six")).toBeVisible();
  await expect(conversation.locator("section[data-turn]").last()).toHaveAttribute("aria-busy", "false");
  await expect(page.getByRole("navigation", { name: "Conversations" }).getByRole("link")).toHaveCount(2);

  await message.fill("work");
  await message.press("Enter");
  await expect(conversation.getByText("echo: work")).toBeVisible();
  const turn = conversation.locator("section[data-turn]").filter({ hasText: "echo: work" });
  await expect(turn).toHaveAttribute("aria-busy", "false");
  const summary = turn.getByRole("button", { name: "1 command", exact: true });
  await expect(summary).toBeVisible();
  await expect(turn.getByText("Ran ls")).toHaveCount(0);
  const subagent = turn.locator("[data-subagent]");
  await expect(subagent.getByText("Read the README", { exact: true })).toBeVisible();
  await expect(subagent.getByText("Done")).toBeVisible();
  await expect(turn.getByText("Plan · 1 of 2 done")).toBeVisible();
  await expect(page.getByRole("region", { name: "Current plan" })).toHaveCount(0);
  await summary.click();
  await expect(turn.getByText("Ran ls")).toBeVisible();
  await subagent.getByRole("button", { name: "Steps" }).click();
  await expect(subagent.getByText("The README says hello.")).toBeVisible();
  const childSummary = subagent.getByRole("button", { name: "1 command", exact: true });
  await expect(childSummary).toBeVisible();
  await childSummary.click();
  await expect(subagent.getByText("Ran cat README.md")).toBeVisible();

  await message.fill("ask");
  await message.press("Enter");
  const question = page.getByRole("form", { name: "Question" });
  await expect(question.getByText("Which database?")).toBeVisible();
  await question.getByRole("radio", { name: "Postgres" }).click();
  await question.getByRole("button", { name: "Answer" }).click();
  await expect(question).toHaveCount(0);
  await expect(conversation.getByText(/answered .*pg/)).toBeVisible();
  await expect(conversation.getByText("Which database? · Postgres")).toBeVisible();

  await message.fill("plan");
  await message.press("Enter");
  const stop = page.getByRole("button", { name: "Stop" });
  await expect(stop).toBeEnabled();
  const currentPlan = page.getByRole("region", { name: "Current plan" });
  await expect(currentPlan.getByText("Current plan · 1 of 2 done")).toBeVisible();
  await stop.click();
  await expect(conversation.getByText("Stopped", { exact: true })).toBeVisible();
  await expect(stop).toBeDisabled();
  await expect(currentPlan).toHaveCount(0);

  await message.fill("cut");
  await message.press("Enter");
  await expect(conversation.getByText("half a reply")).toBeVisible();
  await expect(stop).toBeEnabled();
  await stop.click();
  const cut = conversation.locator("section[data-turn]").last();
  await expect(cut.getByRole("button", { name: "Unfinished reply" })).toBeVisible();
  await expect(cut.getByRole("button", { name: "Unfinished thinking" })).toBeVisible();
  await expect(cut.getByText("half a reply")).toBeHidden();
  await cut.getByRole("button", { name: "Unfinished reply" }).click();
  await expect(cut.getByText("half a reply")).toBeVisible();

  const sessionUrl = page.url();
  const conversations = page.getByRole("navigation", { name: "Conversations" });
  await message.fill("a draft to keep");
  await conversations.getByRole("link", { name: "New conversation" }).click();
  await page.waitForURL(/\/agent\/new$/);
  await expect(message).toHaveValue("");
  await conversations.getByRole("link").nth(1).click();
  await page.waitForURL(sessionUrl);
  await expect(message).toHaveValue("a draft to keep");
});

test("a commit is one line in the conversation, also once the session has taken it over", async ({ page }) => {
  await page.goto(`${process.env.PADDOCK_STARTER_URL}/agent/new`);
  const message = page.getByRole("textbox", { name: "Message" });
  const conversation = page.getByRole("log", { name: "Conversation" });
  const say = async (text: string) => {
    await message.fill(text);
    await message.press("Enter");
    await expect(conversation.getByText(`echo: ${text}`)).toBeVisible();
    await expect(conversation.locator("section[data-turn]").last()).toHaveAttribute("aria-busy", "false");
  };
  await say("before");
  const settings = conversation.getByText("Settings changed");
  const before = await settings.count();

  await new Paddock().agent(process.env.PADDOCK_AGENT_ID!).commits.create({
    message: "Note what the owner likes\n\nShort answers, in Spanish.",
    files: { "notes/owner.md": "Short answers, in Spanish.\n" },
  });
  const line = conversation.getByRole("button", { name: "changed the agent" });
  await expect(line).toHaveText("The developer changed the agent: Note what the owner likes");
  await say("after");
  await expect(line).toHaveCount(1);
  await expect(settings).toHaveCount(before);
  await line.click();
  await expect(conversation.getByText("Short answers, in Spanish.")).toBeVisible();
});

test("a failed turn shows its error once", async ({ page }) => {
  const { session } = await new Paddock().agent(process.env.PADDOCK_AGENT_ID!).sessions.create({
    config: { model: "does-not-start" },
    message: { text: "hello" },
  });
  await page.goto(`${process.env.PADDOCK_STARTER_URL}/agent/${session.id}`);
  const turn = page.getByRole("log", { name: "Conversation" }).locator("section[data-turn]");
  await expect(turn).toHaveAttribute("aria-busy", "false");
  await expect(turn.getByRole("alert")).toHaveCount(1);
});

async function failCreate(page: Page, reach: boolean): Promise<{ sessionId: string | null }> {
  const reached: { sessionId: string | null } = { sessionId: null };
  await page.route(/\/v1\/agents\/[^/]+\/sessions$/, async (route: Route) => {
    if (route.request().method() !== "POST") return route.fallback();
    let headers: Record<string, string> = { "access-control-allow-origin": route.request().headers()["origin"] ?? "*" };
    if (reach) {
      const res = await route.fetch();
      headers = res.headers();
      reached.sessionId = ((await res.json()) as { session: { id: string } }).session.id;
    }
    await route.fulfill({
      status: 409,
      headers: { ...headers, "content-type": "application/json" },
      body: JSON.stringify({ error: { code: "conflict", message: "injected failure", retryable: false } }),
    });
  });
  return reached;
}

test("a failed first message shows retry and discard, retries into one session, and reports pending", async ({
  page,
}) => {
  await page.goto(`${process.env.PADDOCK_STARTER_URL}/agent/pending`);
  const message = page.getByRole("textbox", { name: "Message" });
  const changes = page.getByRole("status", { name: "Pending changes" });
  const created = page.getByRole("status", { name: "Created session" });
  await expect(message).toBeVisible();

  await failCreate(page, false);
  await message.fill("discard me");
  await message.press("Enter");
  await expect(page.getByText("injected failure")).toBeVisible();
  await expect(page.getByText("discard me", { exact: true })).toBeVisible();
  await expect(changes).toHaveText("true");
  await page.getByRole("button", { name: "Discard" }).click();
  await expect(page.getByText("discard me", { exact: true })).toHaveCount(0);
  await expect(page.getByText("injected failure")).toHaveCount(0);
  await expect(changes).toHaveText("true,false");
  await expect(created).toHaveText("");

  await page.unrouteAll({ behavior: "wait" });
  const first = await failCreate(page, true);
  await message.fill("retry me");
  await message.press("Enter");
  await expect(page.getByText("injected failure")).toBeVisible();
  await expect(changes).toHaveText("true,false,true");
  await expect(created).toHaveText("");
  await page.unrouteAll({ behavior: "wait" });
  await page.getByRole("button", { name: "Retry" }).click();
  await expect(created).toHaveText(/^ses_/);
  await expect(changes).toHaveText("true,false,true,false");
  expect(first.sessionId).toMatch(/^ses_/);
  await expect(created).toHaveText(first.sessionId ?? "");

  await page.goto(`${process.env.PADDOCK_STARTER_URL}/agent/${await created.innerText()}`);
  const conversation = page.getByRole("log", { name: "Conversation" });
  await expect(conversation.getByText("retry me", { exact: true })).toHaveCount(1);
  await expect(conversation.getByText("echo: retry me")).toBeVisible();
});
