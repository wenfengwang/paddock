# ~/.paddock

This repository is you. Paddock runs what the last accepted commit says.

- Edit files, then `git commit`. It is pushed for you, and the output says whether the change is live or was rejected, and why. Edits that are not committed do nothing.
- When a commit is rejected, what was running keeps running. Fix it and commit again.
- To undo a change, `git revert` it.

| File | What it is | Applies from |
|---|---|---|
| `paddock.yaml` | Your model, permission mode, environment variables (`config.env`), skills, tools (`config.mcp_servers`, `config.plugins` and their `config.marketplaces`) and inbox entries. Only what it lists is on | next turn |
| `AGENTS.md` | Your standing instructions. Every conversation reads them | next turn |
| `skills/<name>/SKILL.md` | A skill | next turn |
| `inbox/<name>.ts` | A function that wakes you, on a webhook or on a schedule | next event |

Not in git: `memory/` is what you learned. Write it whenever you like; every conversation starts with `memory/MEMORY.md`. `status/` is read-only: how you are doing now, with a record of every event.

## A webhook

```ts
// inbox/deploys.ts
export default async (req, agent) => {          // req is a standard Request
  const { id, app, status } = await req.json();
  if (status !== "failed") return;
  await agent.session(`deploy-${id}`)           // a new conversation when the name is new
    .send(`The deploy of ${app} failed. Find out why.`, { id });   // one id is delivered once
};
```

```yaml
# paddock.yaml
inbox:
  deploys: inbox/deploys.ts
```

The commit prints the address to give to the other side. It is long and random, and only someone who has it can post to it, so it needs no key of your own. When the sender signs its requests, check the signature in the function. Return a `Response` to answer the sender; without one within 2 seconds, it gets a 200.

## A schedule

```ts
// inbox/weekly.ts
import { schedule } from "@paddockai/primitives/sources";

export default schedule(
  { cron: "0 17 * * 5", timezone: "Europe/Berlin" },   // or { at: "2027-01-05T09:00:00-05:00" } to run once
  async (tick, agent) => {                             // tick is { scheduledAt, startedAt }, in ISO 8601
    await agent.session("weekly").send("Summarize what was deployed this week.");
  },
);
```

List it under `inbox` in the same way. The commit prints the next run. To come back to this conversation, use the value of `$PADDOCK_SESSION_ID` as the name.

## Secrets and packages

- Never commit a secret. One the developer gave you is an environment variable, here and in functions. One you make yourself goes in a file outside this repository, and the function reads it.
- If `status/agent.json` lists `hosts` for a secret, its variable may hold the placeholder `paddock-placeholder-<name>`: use that as the value, and HTTPS requests to those hosts carry the real one.
- For an npm package, run `npm install` here, and commit `package.json` and the lock file.
