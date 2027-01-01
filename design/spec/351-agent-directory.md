# The agent directory (351)

## Contents

1. Purpose and scope
2. The directory
3. Commits
4. The live version and the working copy
5. Inbox entries
6. Events
7. `status/`
8. Notices
9. A version that does not start
10. Templates
11. Tools for one-off work
12. The developer's API
13. Fork and delete
14. How it is built
15. What the log records
16. Limits
17. Security
18. Failures
19. Left out
20. Acceptance

---

## 1. Purpose and scope

An agent is a directory. `~/.paddock` in its sandbox is a git repository that holds the agent's whole definition: its instructions, its skills, its model, and the webhooks and schedules that wake it. The agent and its developer change it the same way, with a commit. Paddock checks each commit, puts it into effect, and writes back into the directory how things stand.

The design serves six goals:

1. **The agent can change itself.** To change something for good, it edits a file and commits, and the output says at once whether the change is live.
2. **It can take any event.** A sender that makes HTTP requests posts to an address. A source that can only be read is fetched on a schedule.
3. **A new session can take over.** A session that remembers nothing does the right thing from the files and the output in front of it.
4. **A bad change heals.** A version that does not start is replaced by the last one that did, and the agent is told what went wrong when it loses a change of its own.
5. **No event is lost and no message is sent twice**, through a sleeping sandbox, a failing function or a restart.
6. **The developer stays in control.** Every change is recorded, can be reverted, and can be turned off altogether.

The agent deals with paddock in four ways:

| Way | Used for | How |
| --- | --- | --- |
| Change | Instructions, skills, model, MCP servers, webhooks, schedules | Edit files and `git commit`; the output says what is live |
| Look | How it is doing, and what happened to each event | Read the files in `~/.paddock/status/` |
| Be told | A function failed, a change of its own did not take effect or was rolled back, the template has a new version | A notice arrives in a session |
| Do | Things done once: give another session work, run an event again | Two tools |

This document owns the directory, the commit, the inbox and the routes over them. 261 owns the config type and the event catalog, 262 what the daemon does with a session, 263 the services and the link, 264 the rest of the public API, and 265 credentials.

| Term | Meaning |
| --- | --- |
| Live version | The latest commit paddock accepted. It is what runs |
| Definition | The files of a version |
| Inbox entry | A name and the function that handles its events, started by a webhook or by a schedule |
| Event | One request to an entry's address, or one run of its schedule |
| Session name | The session's external id (264 §3.3): what a function, a tool or an app calls it by |

## 2. The directory

### 2.1 Layout

```text
~/.paddock/
  in git, and in effect once committed
    paddock.yaml      the list of everything that is on
    AGENTS.md         standing instructions
    skills/release/   a skill
    inbox/github.ts   an inbox function
    package.json      npm packages the functions use, with its lock file
  not in git
    README.md         how to write all this; read-only
    status/           how things stand, and a record of every event; read-only
    memory/           what the agent learned; in effect once written
    sessions/         one directory per session
```

- **A change takes effect when it is committed, not when it is saved.** A half-written file never runs, and every version that ran has a place in the history.
- **Only what `paddock.yaml` lists is on.** A file it does not list does nothing, and a commit that adds such a file by mistake is refused (section 3.2).
- git ignores `README.md`, `status/`, `memory/`, `sessions/` and `node_modules/`, through the repository's own exclude file, and a commit that contains any of them is refused.
- `sessions/` and `memory/` lie inside the working copy, but each is a repository of its own, so `git clean -fdx` and `git stash -a` leave them alone.
- The branch is `main`. A commit on another branch stays in the working copy; its output says that paddock runs `main`.

### 2.2 `paddock.yaml`

```yaml
name: code-maintainer
harness: claude-code
instructions: AGENTS.md
config:
  model: claude-opus-5-6
  permission_mode: workspace
  skills:
    - name: release
      path: skills/release
secrets:
  - name: GITHUB_TOKEN
inbox:
  github: inbox/github.ts
  weekly: inbox/weekly.ts
```

| Field | Meaning |
| --- | --- |
| `name`, `description` | A template's name and description. Required in a template; in an agent's own directory they change nothing |
| `harness` | The harness of a session created without one: `claude-code`, `codex`, `pi` or `native`. Required in a template, and in any definition that lists an inbox entry, because a function's message can create a session. Without it, creating a session has to name one |
| `instructions` | The Markdown file with the standing instructions |
| `environment.setup` | A script that prepares a new sandbox |
| `config` | The agent's config (261 §7): `model`, `small_model`, `effort`, `speed`, `permission_mode`, `rules`, `env`, `mcp_servers`, `plugins`, `marketplaces`, `skills`, `ask_user_timeout` |
| `secrets` | The names of the secrets the agent uses. Their values are set by the developer (265 §4) and never enter the directory |
| `inbox` | The inbox entries, each a name and its function's file |

Every path is relative to the directory and stays inside it. The name of a template, an entry, a skill, an MCP server or a marketplace is 1 to 64 of `[a-z0-9-]`, not starting or ending with `-`.

The JSON Schema `internal/agentdir/paddock.schema.json` is the form of this file: its fields with their descriptions, types, defaults, limits and patterns. An editor checks a file with it and paddock reads by it, so each of them is written there once. Four keywords are paddock's own, and an editor passes over them:

| Keyword | Meaning |
| --- | --- |
| `x-is` | What the value has to be, in the words of a problem. Of a list: what stands behind each `-` |
| `x-rule` | The rule that a text breaks when it does not match `pattern` |
| `x-path` | The text is a path: of a `file` or a directory, or of a `module`, which is a function's |
| `x-twice` | No two entries of the list have the same name, and what to do about one that has |

What ties one value to another, or to paddock itself, no schema can say, and the reader checks it: a variable is set once, in `config.env` or `secrets`, and is none of paddock's own; a value of `config.env` is plain text and refers to no secret, because every secret is an environment variable of its own name already (265 §4.2); an MCP server has the fields of its `kind`, and refers to a secret, listed or not, as `${secrets.NAME}`; git takes the path.

A bare agent, created without a template, starts with a `paddock.yaml` that holds `instructions: AGENTS.md`, and an empty `AGENTS.md`.

### 2.3 What sessions share

| What | Where | How it is shared |
| --- | --- | --- |
| Instructions, skills, MCP servers, model, inbox entries | In git | Every session runs the live version, which paddock hands to its harness |
| Memory | `memory/` | Every session reads and writes the same files. Claude Code's own memory is pointed here too, so that a session does not keep one of its own; the memory a harness would otherwise keep elsewhere is off |
| The conversation, its background work, settings of this session alone | `sessions/<id>/` | One per session: the harness's home directory |

A harness home is never shared. Sessions may run different models and MCP servers, and writing those in one place would overwrite each other; and copying or deleting a session touches only its own directory.

A session may have settings of its own (261 §7.1), set through the session's config route. They cover the values of `paddock.yaml` for that session and are not in the repository.

### 2.4 The prompt

An agent changes its directory only if it knows the directory is itself. So the instructions of every session begin with this text, followed by the content of the `instructions` file and by the index `memory/MEMORY.md`:

```text
# About you

You are a Paddock agent. `~/.paddock` is you: a git repository that declares your instructions, skills and model, and the webhooks and schedules that wake you. This conversation is one of many; only what is committed there carries over to the others. When someone tells you how to work from now on, or you need a tool you do not have, edit it and commit in the same turn: a reply alone changes only this conversation. `~/.paddock/README.md` says what goes where.
```

- It answers three questions: where am I, how do I change myself, and where is the syntax. The syntax itself is in the README, which is read only when a change is made, because this text is in every request of every session.
- While self-changes are off (section 3.5), its last two sentences are replaced by ``The developer has turned off self-changes: commits there are refused, and what differs from `origin/main` has no effect.`` A refused commit stays in the working copy, so a later conversation finds files there that do not run.
- The daemon writes it as the user-level memory file of the session's own home, as 262 §6.11 says for each harness. The index is at most its first 32,768 bytes, cut back to the last full line, and is left out for a harness that loads the same index itself.
- An app that wants its own standing text puts it in the `instructions` file.

### 2.5 The README

The daemon writes `README.md` and updates it with paddock's version. The agent reads it before it makes a change. Its text:

````markdown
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
````

`PADDOCK_SESSION_ID` is in the environment of every session's harness and holds the session's id.

## 3. Commits

### 3.1 What a commit does

```mermaid
sequenceDiagram
  autonumber
  participant A as Agent
  box Sandbox
  participant D as paddockd
  end
  participant G as Gateway
  A->>D: git commit; a hook pushes it
  D->>D: load the functions it changed
  D->>G: the commit and the result of loading
  G->>G: check it; store it and make it live in one transaction
  G-->>D: live: addresses, next runs
  D-->>A: printed by git commit
  D->>D: switch to the new version
```

A push carries the branch's latest commit and everything under it. Only the latest commit is checked: an earlier one that was rejected does not have to be cleaned out of the history. A commit is accepted whole or refused whole.

`git commit`, `git revert`, a merge and a rebase all push. `git push` does the same by hand. A revert or a cherry-pick of several commits pushes once, after the last one.

### 3.2 The checks

| Check | Where | What it asks |
| --- | --- | --- |
| Functions | paddockd | The entries the commit adds or changes: bundle each one and load it once, without calling it. This finds a syntax error, an npm package that `package-lock.json` does not have, a missing default export, a schedule without a time zone |
| Switch | Gateway | Self-changes are on, for a commit the agent pushes (section 3.5) |
| Order | Gateway | The commit descends from the live version. One that does not has to be merged first |
| Form | Gateway | `paddock.yaml` has only known fields with valid values; every file it names exists; the `name` in a skill's `SKILL.md`, if it has one, is the listed name, because a harness reports the skill by it; its models are available to the agent; the limits of section 16 hold; nothing of `README.md`, `status/`, `memory/`, `sessions/` or `node_modules/` is in it; every path is UTF-8; no submodule, and no symbolic link that leaves the directory |
| Listing | Gateway | An `AGENTS.md`, a `skills/<name>/SKILL.md` or a module in `inbox/` that the commit adds does something: `paddock.yaml` names it, it is part of a listed skill, or a function imports it, directly or through a symbolic link |

The functions need the sandbox's packages and environment, so they are loaded there. Everything else is checked where the agent cannot reach.

- An entry counts as changed when its bundle differs from the live version's: its own file, a file it imports, or, when it imports packages, anything that npm reads to install them: `package.json`, `package-lock.json`, `.npmrc`, and the packages that lie in the directory. An entry that a commit leaves alone does not hold it up, whether it failed to load on the live version already or does so only now, as when npm cannot reach its registry.
- The listing check looks only at files the commit adds. Taking an entry out of `inbox` and leaving its file is how an entry is paused. The files that do something are those that a version of a template holds (section 10), so every published version makes an agent, and Paddock's own commits are not asked.
- A name under `secrets` without a value is accepted, and the output says so: only the developer can set the value.
- A one-time schedule whose moment has passed is refused when the entry is new or its moment changed (section 5.4).
- Loading may take 75 seconds, and the whole push is answered within 110 seconds after the agent asked. Claude Code gives up on a command after two minutes, and the agent would then not see the result. When npm takes longer, the entries that import packages count as failed to load, and the installation goes on.

### 3.3 The output

`git commit` prints the result. When the commit is live:

```text
Live: 63ee660
  inbox github: https://…/v1/inbox/k3f9x2…
  inbox weekly: next run 2027-01-11 09:00 America/New_York
  inbox old: closed. Listing it again within 30 days brings back its address
  inbox github: re-ran 1 failed event. 000003 ok, no message sent
  AGENTS.md: every conversation reads it from its next turn. One that runs something in the background reads it once that has ended
  model: every conversation uses claude-opus-5-6 from its next turn
  secret STRIPE_KEY: has no value yet. Only the developer can set it
```

There is one line for each thing the commit changed, and it says when the change applies (section 3.4). When the session that committed has a setting of its own that covers a changed value, the line says so: `model: … This conversation keeps claude-sonnet-5-6, set for it alone`. An address only this machine can reach is marked as such.

When it is refused, each problem has a line, and the last line is always the same:

```text
Rejected: inbox github: inbox/github.ts:3:32 Expected ")" but found "{"
Nothing changed. What was running keeps running.
```

| Case | Line |
| --- | --- |
| An error in a function | `Rejected: inbox github: inbox/github.ts:3:32 Expected ")" but found "{"` |
| Not listed | `Rejected: inbox/gh.ts is new and not listed in paddock.yaml, so it would do nothing. List it under inbox, or delete it.` |
| An unknown field | `Rejected: paddock.yaml has no field "config.modle". Fields: model, small_model, effort, …` |
| Someone else was first | `Rejected: your copy is behind: c618cfb "Customers get an answer within a day" went live after it, by the developer. Run git pull, then commit again; what you change of theirs is replaced for everybody.` |
| The live commit was amended or reset away | `Rejected: 63ee660 is live, and your history no longer has it. Run git reset --soft 63ee660, then commit again.` |
| npm cannot install the packages of a function | `Rejected: inbox github: npm ci failed: npm error code E404`, and below it the rest of what npm says |
| The packages are not there in time | `Rejected: inbox github: npm ci is still installing the packages. It goes on, so try again in a minute.` |
| Self-changes are off | `Rejected: the developer has turned off self-changes for this agent.` |

The daemon fetches what is new before it answers with a refusal, so the `git pull` that a line asks for brings it. `git reset --soft` is asked for only while the commit that the copy had is the live one. Once the developer has committed on top of it, the copy is behind: the reset would take the developer's change back.

The line of a copy that is behind says whose commit is live and what follows from replacing it, because the agent may replace what the developer wrote, but not without saying so. When the live version is not the developer's, as after a rollback, the line ends with `went live after it. Run git pull, then commit again.` A push of an older commit has nothing to replace and gets only `your copy is behind. Run git pull, then commit again.`

A commit that could not be decided on, because the gateway cannot be reached, prints `Not live yet: cannot reach Paddock. It will be pushed again when the connection is back.` The daemon pushes it once the link is up, and a rejection then reaches the agent as a notice (section 8).

A commit that is not pushed at all says so too:

| Case | Line |
| --- | --- |
| On another branch | `Not live: 63ee660 is on the branch later, and Paddock runs main. To put it into effect, git switch main, then git merge later.` |
| Not the last of a revert or a cherry-pick of several commits | `Not live yet: git revert has 2 more to go, and the last one is pushed. To stop here, run git revert --quit, then git push.` |

The text says what happened, where, and what to do next, and nothing else in it has to be known beforehand. The API returns the same text to a developer (section 12).

### 3.4 When a change applies

| Changed | Applies |
| --- | --- |
| An entry's address, a schedule's times | When the commit is accepted, also while the sandbox sleeps |
| An entry's function | From the next event. A run in progress finishes on the version it started with |
| Instructions, skills, MCP servers, plugins, model, permission mode, rules, environment variables | In each session from its next turn at the latest. What needs a restart of the harness waits until the session has no child thread or task running (261 §7.3) |
| The default harness | For sessions created from then on |
| The setup script | When the next sandbox is created. The agent can run the script itself to have it now |

### 3.5 Turning self-changes off

Each agent has one switch, `selfEdit`, on by default. Only the developer sets it, through the API, and it is kept on the server.

| | On | Off |
| --- | --- | --- |
| The agent's commits | In effect once the checks pass | Refused, with the reason |
| Reading and editing files | Possible | Possible, with no effect |
| The developer's commits | As always | As always |
| Entries already open | As always | As always |
| A failing function | The agent is told | Only logged; the developer deals with it |

There is one switch and not one per field: an agent that can change its instructions can make itself do anything, so a lock on the model or on the permission mode would only look safe. Off means that nothing the agent does reaches the live version, because the gateway refuses the push and because harnesses and functions never run from the working copy (section 4).

## 4. The live version and the working copy

The live version is on the server. `~/.paddock` is the agent's working copy of it. Harnesses and functions run from a third copy, which paddockd makes from the live version and only root can write. They never read the working copy, so nothing that is uncommitted or refused has any effect.

```mermaid
flowchart LR
  W["working copy<br/>~/.paddock"] -->|git commit| S[("live version<br/>on the server")]
  V[the developer's commits] --> S
  S -->|exported| R["what harnesses and<br/>functions run"]
  S -->|pulled| W
  R -->|how it goes| T["status/"]
```

The server keeps the definition because it has to know the entries and the next runs while the sandbox sleeps, because the developer can read and change it at any time, and because the switch of section 3.5 needs a place the agent cannot reach.

| Situation | What happens |
| --- | --- |
| The developer commits, and the working copy has no uncommitted change to the same files | The commit is pulled into the working copy. Only the files it changed are touched |
| The agent has uncommitted changes to the same file | The working copy stays as it is, and the new version runs all the same. The agent's next commit is refused as behind; `git pull` merges |
| A merge conflicts | git marks the conflict in the file, and the agent resolves it |
| A commit is pulled into the working copy while the agent runs git there | The agent's git sees the copy of before or the one of after, never a part of the commit. In between, for some milliseconds, paddockd has git's lock on the index, and a command that meets it says so |
| The agent and the developer commit at the same time | The first to arrive is live; the other is told it is behind |
| The agent moved its history back behind the live version, as with `git reset` | The live version stays. The working copy is left as it is, a push from there is refused (section 3.3), and the agent gets the notice of section 8 |
| The hooks or the settings in `.git` are gone | paddockd puts them back |
| `.git` is gone, or git cannot work with it | paddockd makes it anew from the live version, though not while a git runs in the sandbox, which can be halfway through a change. The files in the working copy stay as they are. A repository that git cannot work with goes to `.git/broken.git` of the new one, and paddockd's log has a warning with the reason. `git fetch .git/broken.git later:later` gets the agent's branch `later` back, also when a line of the settings was broken, because they are in `config.broken` there. Only the last such repository is kept, for 30 days |
| A git was killed, as when the sandbox slept or the agent was stopped, and left its lock file | paddockd removes a lock that is older than a minute, or than paddockd itself, once no git runs in the sandbox |
| The machine lost its power before the last files were on its disk | In the working copy git syncs the objects, the refs and the index (`core.fsync`, from git 2.36 on), so what the agent committed is there. An object or a ref that is empty all the same is removed like an old lock, and what came from paddockd comes again. A file of the agent's that is empty is a change that is not live (section 8) |
| paddockd was cut while it brought a version into the working copy, its first one too | Before it begins, paddockd notes the version in the copy's `.git`. At its next start it takes back what git had written of that version, then brings the live one. A file counts as git's when it is gone, holds the new content, or holds a beginning of the old or the new one. Everything else is the agent's and stays |
| The link is down when a commit is pushed | paddockd keeps the latest push and sends it when the link is back, unless `main` no longer has the commit by then |
| The sandbox is lost and a new one is created | The definition comes from the server. Sessions and memory were only in the sandbox |

`git pull` merges, and works without any setup by the agent. The agent needs no git credential.

## 5. Inbox entries

### 5.1 The function

An entry is a TypeScript or JavaScript module in the directory with a default export. The function decides whom to tell and what to say. What it ignores leaves a record and costs no model call.

```ts
export default async (req, agent) => {
  const event = req.headers.get("x-github-event");
  const { pull_request, comment, check_run } = await req.json();

  if (event === "pull_request_review_comment") {
    const pr = pull_request.number;
    await agent.session(`pr-${pr}`).send(`Answer the review comment on PR ${pr}: ${comment.body}`);
  }
  if (event === "check_run" && check_run.conclusion === "failure") {
    const pr = check_run.pull_requests[0].number;
    await agent.session(`pr-${pr}`).send(`Fix the CI of PR ${pr}: ${check_run.name}`);
  }
};
```

```ts
type Handler = (req: Request, agent: Agent) => Promise<Response | void> | Response | void;

interface Agent {
  session(nameOrId: string): { send(text: string, options?: { id?: string }): Promise<void> };
}
```

- `req` is a standard `Request`: the method, the full URL, every header the sender sent, `Authorization` included, and the unchanged bytes of the body, so that a signature can be checked. Only the headers that belong to one connection are left out.
- The function runs as a script the agent would run in its terminal with Node 22: the same user, network and environment variables, and the packages of the committed lock file. Its code is the live version's, and read-only: it keeps files of its own outside `~/.paddock`.
- It has 60 seconds. Longer work belongs in a session.
- `agent` has one action because storing something is writing a file and calling an API is `fetch`, as in any script.
- It imports files of the directory (modules, `.json`, `.md` and `.txt`), Node's own modules and npm packages. Each import names what it wants as a fixed text, because the function is bundled before it runs.
- The types come with `@paddockai/primitives`, which paddock provides to every function; it needs no entry in `package.json`.

### 5.2 Sending a message

- **Sessions.** A name is the session's external id. When the agent has no session of that name, one is created with the settings of `paddock.yaml`. A string that begins with `ses_` is the id of an existing session; one that does not exist is an error.
- **A name built from a missing value is an error.** A name that contains `undefined`, `null`, `NaN` or `[object Object]` as a word of its own fails the run, so that no `pr-undefined` is ever created.
- **A wrong call fails the run.** `session` and `send` throw for a name, a text or an option they cannot take, and the run fails even when the function catches the exception. Otherwise a message would be missing without anyone noticing.
- **Messages go out together.** `send` only notes the message. The messages of a run are sent when the function has returned, all of them, and when it throws none of them is. So running an event again repeats nothing.
- **`id` delivers once.** An entry delivers one `id` to one session once, however often it is sent, in this run or a later one.
- The text the session receives begins with where it came from, so that a session that knows nothing can find the whole request:

```text
[inbox github, event 000002: ~/.paddock/status/inbox/github/000002.json]
Answer the review comment on PR 57: this misses the empty case
```

### 5.3 Answering the sender

The function may return a `Response`. If it does so within 2 seconds of the request's arrival, the sender gets it. Otherwise the sender gets a 200 with an empty body, and the run goes on. Section 6.4 has the rules. A function that has nothing to answer returns nothing. Any other value, `null` or a plain object included, fails the run, and the error points at `Response.json(…)`.

Slack asks for three things: that its first request is answered with the `challenge` it carries, that each request's signature is checked, and an answer within 3 seconds. None of it needs a setting:

```ts
import { createHmac, timingSafeEqual } from "node:crypto";

export default async (req, agent) => {
  const text = await req.text();
  if (!signed(req, text)) return new Response("bad signature", { status: 401 });

  const { type, challenge, event, event_id } = JSON.parse(text);
  if (type === "url_verification") return new Response(challenge);
  if (event.type === "app_mention")
    await agent.session(`slack-${event.channel}`).send(event.text, { id: event_id });
};

function signed(req, text) {
  const time = req.headers.get("x-slack-request-timestamp");
  const want = "v0=" + createHmac("sha256", process.env.SLACK_SIGNING_SECRET)
    .update(`v0:${time}:${text}`).digest("hex");
  const got = req.headers.get("x-slack-signature") ?? "";
  return got.length === want.length && timingSafeEqual(Buffer.from(got), Buffer.from(want));
}
```

The example does not refuse an old timestamp, as Slack's own does: a request may run late, after the sandbox woke or after the function was fixed, and a replayed one has the same `event_id` and is not delivered again.

### 5.4 Schedules

A schedule is an inbox entry without an address. Code runs first, and calls the model only when there is something to do:

```ts
// inbox/status.ts
import { schedule } from "@paddockai/primitives/sources";

export default schedule(
  { cron: "*/10 * * * *", timezone: "UTC" },
  async (tick, agent) => {
    const res = await fetch("https://status.example.com/incidents.json");
    for (const { id, title } of await res.json())
      await agent.session("ops").send(`Look into the incident: ${title}`, { id });
  },
);
```

`tick` has `scheduledAt`, the planned time, and `startedAt`, the time the run began, both ISO 8601.

| Case | Rule |
| --- | --- |
| How a time is written | `cron`, five fields, with `timezone`, an IANA name; or `at`, one moment in ISO 8601 with its offset. A `cron` without a time zone is refused, because a default would run at the wrong hour without anyone noticing |
| After an `at` has run | The entry closes, also when the run failed. Its file and its line stay |
| The previous run has not finished | At most one run waits; a newer one takes its place |
| Runs were missed | When the service is back, only the latest one runs |
| Several runs failed in a row | After the fix, only the latest one runs again |
| An `at` that has passed | Refused when the entry is new or its moment changed. When its run failed, a fixed function still runs it |
| Daylight saving | A time that is skipped runs at the first moment after the gap. A time that comes twice runs the first time only. This is about fixed hours: a schedule whose hour is `*` keeps its pace through both changes |

### 5.5 Sources

A source is code that takes care of one platform: registering the webhook, checking signatures, leaving out repeats. `schedule` is one. It implements this interface; a plain function is a source with only `fetch`:

```ts
interface Source<State = unknown> {
  // With it, the entry runs at these times and has no address. The body fetch gets is the tick.
  schedule?: { cron: string; timezone: string } | { at: string };
  // Runs after the entry was added or changed: register with the platform.
  // With a state it is registered already: change that registration.
  open?(ctx: { url: string; state?: State }): Promise<State>;
  // Runs after the entry was taken out: unregister.
  close?(ctx: { state: State }): Promise<void>;
  // Runs once per event: check it, then call the user's function.
  fetch(req: Request, agent: Agent, ctx: { state: State }): Promise<Response | void>;
}
```

- All of it runs in the sandbox, like the function.
- `state` is what `open` returned, such as the webhook's id and its secret. paddock keeps it in the sandbox, outside the directory, and hands it back unchanged.
- `open` runs after the commit is live, because it needs the address. When it fails, the commit stays live and the output says that the entry is not connected, and why. The next commit that changes the entry, or any commit while the entry is not connected, runs it again.
- `close` runs once and is not repeated; only one that the end of paddockd or of the sandbox cuts off runs again, from its beginning. When it fails, the output says that the entry may still be registered with its platform, and why. Its `state` is kept, and the next `open` of an entry with that name gets it.
- Anyone can write one: the agent, the developer, an npm package. paddock's own have no privileges.
- `@paddockai/primitives/sources` has `schedule`. Sources for GitHub, Slack and others can be added on this interface without a change to the directory, commits or notices.

### 5.6 Addresses

- An address is `<public URL>/v1/inbox/<address>`, where `<address>` has 128 random bits. Anything after it, a path or a query, is passed on in `req.url`.
- An address belongs to the entry's name. It stays the same while the name does. Renaming an entry is how a leaked address is replaced.
- An entry taken out closes: its address answers 404, and events that wait or have failed are dropped. When the name is listed again within 30 days, it gets the same address back. What was posted in between is not made up for.

## 6. Events

### 6.1 From request to message

```mermaid
sequenceDiagram
  autonumber
  participant S as Sender
  participant G as Gateway
  box Sandbox
  participant D as paddockd
  participant N as function process
  end
  S->>G: POST …/k3f9x2
  G->>G: store the request as event 000002
  opt the sandbox sleeps
    G->>D: wake it, and wait for its link
  end
  G->>D: event 000002, on commit 63ee660
  D->>N: hand it to a process that is already up
  N-->>D: response, messages, error
  D->>D: write the record 000002.json
  D->>G: the result
  G->>G: in one transaction: event done, messages queued
  G-->>S: the function's response
  G->>D: the message goes to session pr-57
```

- **Store first, run later.** The sandbox may sleep and the function may fail. Only a stored event can be run again.
- **In the sandbox.** The agent can debug the function as it does any script; files, environment and packages are at hand.
- **One process per run, started ahead of time.** Runs do not affect each other, and a stuck one is killed. paddockd keeps one process ready, which saves most of the start time.
- **Messages go through the gateway.** A session has one queue, which the messages of users go through as well; that keeps one order, and lets "the event is done" and "the message is queued" be stored together.

### 6.2 Order

```mermaid
flowchart LR
  R([received]) --> Q[queued]
  Q --> X[running]
  X -->|returned| D([done])
  X -->|error, timeout| F[failed]
  X -->|paddockd went away| Q
  F -->|fixed, or run again| Q
  F -->|entry taken out, or expired| Z([dropped])
  Q -->|entry taken out| Z
```

1. An entry runs one event at a time, in order of arrival.
2. A failed event is set aside and does not hold up the ones behind it.
3. When a commit that changes an entry goes live, the entry first runs its failed events again, in order, and then the new ones. The commit waits up to 30 seconds for those runs and prints how they went; the rest go on in the background. An event that is waiting when its version is replaced runs on the live one. A run that has begun finishes on the version it began with, and when it fails, its event runs again as well. A commit that leaves an entry as it was changes nothing for its events: one that fails meanwhile has failed.
4. Entries do not wait for each other. An agent runs at most 4 functions at once.
5. A question (section 6.4) waits for none of them. Questions have 4 runs of their own, so that a platform that verifies an address does not wait behind long runs.

A bug usually affects one kind of event. If it held up the others, the whole entry would stand still until someone fixed it. The price is that a repaired event runs after later ones; a function that depends on order compares the times in the events.

### 6.3 Guarantees

| What | Guarantee |
| --- | --- |
| An event | It is stored before the sender gets a 200 or the function's answer, and a stored event runs, unless its entry is taken out first. A failed one waits 30 days for a fix |
| A function | Runs at least once. A run cut off by a restart of paddockd starts over |
| A message | The messages of an event are sent once: all of them or none |
| A call the function makes to someone else's API | None. A second run makes it again; an idempotency key of that API prevents a repeat |

A result is applied in the same transaction that marks the event done, and each run of an event has a number, so a late result of an earlier run is ignored.

### 6.4 HTTP

| Request | What happens |
| --- | --- |
| `POST`, `PUT`, `PATCH`, `DELETE` | An event: stored, then run |
| `GET`, `OPTIONS` | A question: run once and answered on the spot. It has a record, but it does not queue, and a failure is neither run again nor announced. One that could not run within a minute is dropped |
| `HEAD` | 200, without running anything |
| Any other method | 405 |
| The function returned a `Response` within 2 seconds | Its status, headers and body, also when the status is a 4xx or 5xx; the event is done |
| It threw, returned nothing, or took longer | 200 with an empty body |
| No such address, or a closed entry | 404 |
| The body or the headers are over the limit | 413. The request never runs, but it has a number and a record like an event, without what was too large |
| Too fast, or too many events waiting | 429 with `Retry-After` |
| The event cannot be stored, or no place for its body became free within 30 seconds (section 16) | 503, so that the sender sends it again |

- Two seconds, because Slack and Discord wait three and one is left for the network.
- An error answers 200 as well: the event is stored and runs again once the function is fixed. An error status would only make the sender repeat it, and some senders cancel a subscription after enough of them.
- `GET` and `OPTIONS` go to the function because Dropbox and Meta verify an address with a `GET` whose text has to be echoed, and Azure Event Grid with an `OPTIONS` that wants a certain header.
- A response cannot act as a page of paddock's own domain: a type a browser would render, such as HTML, SVG or XML, is sent as `text/plain`, `Set-Cookie` is removed, and a redirect counts as an error of the function.

### 6.5 Waking and sleeping

An event wakes a sleeping sandbox. When the sandbox was woken by an event and nothing else happened, it sleeps again 30 to 60 seconds after its last event: after 30 seconds it may sleep, and the gateway looks every 30. When a function sent a message, the session's work counts as usual, and the agent sleeps after its own idle time. Events do not extend the idle time of a sandbox that was awake for another reason. An agent set never to sleep never sleeps.

At least thirty seconds, because one push often brings dozens of events, and because going to sleep takes a while itself: an event that arrives meanwhile has to wait for it.

A sandbox that sleeps takes a little over a second to wake, so an answer usually still makes the 2 seconds, but not always.

## 7. `status/`

How things stand is in files. paddockd keeps them up to date, and the agent only reads them: they are its user's files, read-only, and what it does to one all the same is undone when paddockd writes the file next. paddockd never reads them back, except the records of events. The agent is good at combining `jq`, `grep` and `git log`; a tool would need one more parameter for each question. When something in a file changes, paddockd replaces the whole file, so nobody reads half of one. `agent.json` and the sessions' files change at most once a second.

```text
status/
├── agent.json                the agent
├── sessions/ses_01K….json    each session
├── inbox/github.json         each entry
└── inbox/github/000003.json  each event
```

`agent.json`: which version is live, what is available, and what has been used.

```json
{
  "live": "63ee660",
  "lastGood": "63ee660",
  "selfEdit": true,
  "template": { "name": "code-maintainer", "version": 3, "latest": 4 },
  "models": ["claude-opus-5-6", "claude-sonnet-5-6", "gpt-6.3-astra"],
  "mcpServers": [{ "name": "docs", "state": "failed", "error": "401 Unauthorized" }],
  "secrets": [{ "name": "GITHUB_TOKEN", "hosts": ["api.github.com"] }],
  "setup": { "state": "completed", "error": null },
  "usage": {
    "today": { "inputTokens": 48210, "outputTokens": 9120, "cacheReadTokens": 1904000, "cacheWriteTokens": 61200 },
    "month": { "inputTokens": 903400, "outputTokens": 187300, "cacheReadTokens": 41220000, "cacheWriteTokens": 1310000 }
  }
}
```

`lastGood` is null until a version was proven, and `template` is null for an agent without one. `models` are the ids that `config.model` takes. An MCP server is `loaded`, `failed` or `disabled`, as the harness of a session last reported it, and `unknown` until a session has run with the server's present configuration, so an old error does not hide that a fix worked. `secrets` lists the secrets that have a value, each with the hosts it is bound to, null for a plain one (265 §4.2). `setup` is the setup script's result in this sandbox, `running`, `completed` or `failed`, and null when none ran. `usage` counts the tokens of the agent's model calls since midnight and since the first of the month, both UTC (529); it is left out until the server has said it.

`sessions/<id>.json`: what a session is doing, what woke it, and how its last turn ended.

```json
{
  "id": "ses_01K…",
  "name": "pr-57",
  "harness": "claude-code",
  "model": "claude-opus-5-6",
  "state": "running",
  "wokenBy": { "inbox": "github", "event": 2 },
  "lastTurn": { "state": "interrupted", "reason": "sandbox_lost" },
  "tasks": [{ "name": "npm test", "state": "running" }]
}
```

`name` is null for a session without an external id. `model` is null while nobody chose one and the harness has not said yet which one it uses. `state` is `idle`, `running`, or `waiting` while a question waits for a person. `wokenBy` names what started the latest turn, the first message it took: `{inbox, event}`, `{session}` with the id of the one that sent it, `{user}` with the sender's id, or `{notice}` with the reason. It is null when the harness started the turn itself. `lastTurn` says how the latest turn that is over ended: `completed`, `stopped`, `failed` or `interrupted`, with the reason for the last two. It is null before the first. `tasks` are the background commands and the subagents that run now. When the session is deleted, its file goes too.

`inbox/<name>.json`: the entry as the API shows it (section 12.2).

`inbox/<name>/NNNNNN.json`: one record per event, numbered in order of arrival, six digits, so that `ls` lists them in order.

```json
{
  "number": 3,
  "status": "failed",
  "receivedAt": "2027-01-08T14:00:31Z",
  "request": {
    "method": "POST",
    "url": "https://…/v1/inbox/k3f9x2…",
    "headers": { "x-github-event": "check_run", "x-github-hook-id": "512345678" },
    "body": { "check_run": { "conclusion": "failure", "pull_requests": [] } }
  },
  "runs": [
    {
      "commit": "63ee660",
      "startedAt": "2027-01-08T14:00:32Z",
      "durationMs": 12,
      "error": "TypeError: … (reading 'number')\n    at inbox/github.ts:10:43",
      "output": "",
      "response": null,
      "messages": []
    }
  ]
}
```

| Field | Meaning |
| --- | --- |
| `status` | `queued`, `running`, `done`, `failed` or `dropped` (section 6.2) |
| `request` | The request. A JSON body is parsed, for `jq`; the unchanged bytes, which a signature needs, are beside it in `000003.body` |
| `tick` | In place of `request` for a schedule: `scheduledAt` and `startedAt` |
| `runs` | One per run: the commit, the time, the error, what it printed, the response, and the sessions its messages went to |

An error's position is in the source file, not in the bundle. The latest 1,000 records of each entry are kept, up to 200 MiB, finished ones deleted first. The records of an entry that was taken out stay for 30 days.

## 8. Notices

A notice costs a turn, so there is one only when the agent has something to do. Accepted commits, handled events and the developer's changes are in the files and in the log.

| Notice | When | To | How often |
| --- | --- | --- | --- |
| A function failed | An event failed, or an entry still does not load 2 minutes after a new sandbox first tried | The session `inbox-<entry>`, created when there is none, so that no other work is interrupted | Once per commit that changes the entry; while it is not fixed, once a day, for at most 30 days |
| A change is not live | A turn ended normally, and the directory has changes that were not committed, or a commit that was refused or left behind | The session that was running when the change was made. When there were several, the last of them to stop | Once per state of the files |
| A change of the agent's was rolled back | Section 9 | The session that made the last commit that the agent lost | Once per rollback |
| The template has a new version | The agent wakes, or is awake (section 10) | The session `template` | Once per version, and only for the latest |

```text
The inbox entry github failed on event 000003. No message was sent.
  TypeError: Cannot read properties of undefined (reading 'number')
  code    ~/.paddock/inbox/github.ts:10
  record  ~/.paddock/status/inbox/github/000003.json
Fix it and commit. The event then runs again by itself.
```

```text
The inbox entry github does not load in this sandbox, so its events fail.
  npm ci failed: npm error code ETIMEDOUT
  code    ~/.paddock/inbox/github.ts
Paddock tries again by itself. If the cause is in your files, fix it and commit. Once the entry loads, its failed events run again.
```

```text
~/.paddock has changes that are not live, so they have no effect:
  ## main
  63ee660 Answer reviews
   M inbox/github.ts
To put them into effect, commit them on main, then git push. It says what is in the way. If you are not done, ignore this.
```

The lines between are git's: the branch and the files as `git status -sb` prints them, and the title of each commit that is not live. After the history was moved back behind the live commit, a line says so as `git push` does (section 3.3). More than 20 lines are cut, with the number of the rest.

- **Whose change it is** follows from the time at which a file last changed. A session's time runs from the start of a turn until the session has neither a turn that waits nor a subagent that runs. After a turn that was stopped, failed or was interrupted there is no notice; what it left is told after the session's next turn that ends normally.
- **The state of the files** is which of them differ from the live version and how, and which commits are not live. More work in a file that was named is no new state. What was said is still known after a restart.
- A commit that waits for the link is told once the server has refused it. One that the server has made live is not told, also while its version is still on its way to the sandbox or cannot be used there. Commits of the developer's that the working copy lacks are no change of the agent's.
- A notice says what happened, where, how to look, and what to do next. The session that gets it needs to know nothing else.
- What was already said is not said again: an error from a run that a commit or `inbox_rerun` waited for is in its output.
- While self-changes are off, none of these is sent: the agent could not act on it. The log has the facts for the developer.
- A notice is a `system` message (261 §3.2) with the reason `inbox_failed`, `change_not_live`, `version_start_failed` or `template_available`.

## 9. A version that does not start

**A version does not start when the model gives no word on it in three attempts, or three minutes, and in one more after it has answered on the last good version.** An attempt starts the harness on the version, in a conversation of its own, and asks the model for one word. The first sign of the model, a piece of text, reasoning or a tool call, proves the version good. No conversation takes part in a trial, so none has a failed attempt in it.

```mermaid
sequenceDiagram
  autonumber
  participant U as User
  participant D as paddockd
  participant T as Harness on trial
  participant G as Gateway
  participant S as Harness of the session
  G->>D: d133041 is live
  loop 3 attempts
    D->>T: start on d133041, ask for one word
    T-->>D: an error, nothing from the model
  end
  U->>D: Look at today's issues
  Note over D: the message waits
  D->>T: start on 3b77ab4, the last good version, ask for one word
  T-->>D: the model replies
  D->>T: start on d133041 once more
  T-->>D: an error again, so the change was at fault
  D->>S: Look at today's issues, on 3b77ab4
  D->>G: d133041 does not start, 3b77ab4 does
  G-->>D: a new commit with the files of 3b77ab4, and a notice for the agent
  S-->>U: the model replies
```

1. The **last good version** is the latest one that was proven. A new version whose instructions, skills and config are the same as the last good one's, such as a change to a function, is good without a trial. While there is no last good version, as with a new agent, there is no trial either: a turn that cannot start fails at once, and the first sign proves the version.
2. A new version is on **trial** as soon as the sandbox has it, when it changes something for a session. An attempt has the settings of such a session: of the newest one, and rather of one with a message that waits. When the sessions use several harnesses, the attempts take turns, and each harness has at least one. The first word of any of them ends the trial. A version whose model, effort, permission mode or rules the harness refuses has not started, because what answers then runs on the old ones.
3. **A message waits for the end of the trial** when the version changes something for its session. It stays `queued`, and a stop takes it back as ever. The session takes nothing of the version over before the trial has ended: a turn that runs goes on with the settings that it has, and only a change of the session's own settings applies at once. The other sessions go on: one whose own settings cover every changed value neither waits nor says anything about the version.
4. Each failed attempt writes `agent.commit.start_failed` with its error, and nothing else of a trial is in the log. When the three minutes run out, that error ends with the last one the harness reported, also one it was still trying to get past: when the model service is down, the agent is not sent looking for a mistake in its own commit.
5. After the third failure, or three minutes, the last good version gets the same three attempts and three minutes. If the model does not reply on it either, something else is wrong, such as an expired key or an outage: nothing is rolled back, and the messages go to the live version, whose turn then says what is wrong. If it replies, the live version is tried once more, with each harness in use, for a minute at most: an outage may have ended in between, and then the change is good. If that fails too, the version was at fault: the messages go to the last good version at once, and the gateway rolls back, once the log has the failures. Either way a message waits for the attempts and for nothing else, so for one version it waits seven minutes at most. After a turn that ends without a sign of the model, the trial begins again.
6. When a newer version goes live, the trial starts over with that one, and what the attempts with the old one showed counts for nothing. The messages that wait go on waiting, now for the newer one. A sign of the model in a turn on the version ends its trial as well.
7. **A trial leaves nothing behind.** The harness has a home of its own, `.paddock/sessions/.trial`, which is deleted after each attempt, and once more when paddockd starts. It has none of paddock's tools. Its model calls count as usage of the session whose settings it has. The sandbox stays awake until the trial is over. After a new start of paddockd the trial starts over.
8. **What only a conversation shows is not found.** A version can answer the trial and fail in a session, such as one whose model takes less text than the session's conversation has. The turn ends `failed` with its error, and nothing is rolled back.
9. **Rolling back is a commit**, with the author `paddock`, that restores the files changed since the last good version. So it takes back every commit since then, not only the last one. It applies only while the version that failed is still live. What it took back is in the history.
10. **A notice is due only when the agent loses a commit of its own**, because only then has it something to repair. It goes to the session that made the last of these commits, where the agent knows what it wanted, or, when that one is deleted, to the session whose settings the last attempt had. It starts a turn when none runs:

    ```text
    [Your change d133041 "add a launch flag" did not start, so paddock went back to 3b77ab4, the last version that did]
    Error: Cannot find module '/no/such.js'
    All of 3b77ab4..d133041 is rolled back: fix it and commit again.
    See what it changed: git -C ~/.paddock log -p 3b77ab4..d133041
    ```

    This cannot run on by itself: a rollback gives one notice, and only another commit of the agent's can bring the next.

    When every commit since the last good version is the developer's, the version is tried and rolled back in the same way, without a notice: the agent could only pass the error on to the person it talks to, who may not be the developer. The developer finds it in `agent.commit.rolled_back`. When the last commit is the developer's and one below it is the agent's, the notice says so:

    ```text
    [The developer's change c0ffee1 "Use the small model" did not start, so paddock went back to 3b77ab4, the last version that did]
    Error: There's an issue with the selected model (small-1). It may not exist or you may not have access to it.
    All of 3b77ab4..c0ffee1 is rolled back, your commits in it too: commit those again, without what caused the error.
    See what it changed: git -C ~/.paddock log -p 3b77ab4..c0ffee1
    ```

    A commit is the agent's when it came from the sandbox, also one of the developer's that the agent puts back with `git cherry-pick`.

| Case | Rolled back |
| --- | --- |
| The last good version fails as well, or there is none | No. The user and the developer see the error |
| The model replies, but an MCP server, a skill or an entry is broken | No. `status/` has the error of a server or an entry |
| One harness gets no reply while another does | No. A session that works can repair it |

Every way to fail gives one kind of error, the `TurnError` of 261 §4.2: `model_unavailable`, `rate_limited`, `auth_failed`, `context_too_long` or `harness_failed`, with a message. When the harness process exits, the message ends with the last lines it printed, without any secret (265 §4.8).

## 10. Templates

**An agent made from a template begins with a copy.** The template's files are the first commit of its repository, and from then on the directory is the agent's own. A new version of the template is never merged for it. The agent is told, and decides itself whether and how to follow.

- A template is a directory with a `paddock.yaml` (264 §3.2). Its versions are numbered and never change. A version holds the files that do something: `paddock.yaml` and the files it names, the files of its skills, what its functions import, the symbolic links to all these, and `package.json` with its lock file. Publishing a version may say in a message what changed. The API lists and reads a version's files as it does those of an agent's live version (section 12.1).
- The commit of version N has the tag `template-N`. When a newer version is available, the gateway adds its files to the agent's repository as a commit on top of the previous template commit, with its own tag, outside `main`. So `git diff template-3 template-4` is what the template changed, and `git merge template-4` takes it all: git knows both sides' changes, and only the same place changed twice needs a decision.
- The gateway looks for a newer version when the agent's sandbox connects, and from time to time while it is connected. It wakes no agent for it, and the tag is in the working copy before a turn begins with the notice. An agent that slept through three versions hears of the last one:

```text
[Template support-bot has version 4. You have version 3]
Ignore issues opened by bots; add the category "question"
  inbox/github.ts        | 1 +
  skills/triage/SKILL.md | 3 ++-
Details: git -C ~/.paddock diff template-3 template-4
Whether and how to follow is up to you. You have version 4 once template-4 is in your history, as after git -C ~/.paddock merge template-4.
```

- The version an agent has is the highest `template-N` in the history of its live version.
- A change every agent has to have does not go through the template: the developer commits it to each agent (section 12).
- An agent whose self-changes are off gets no notice. Its developer brings it up to date.

Agents of one template drift apart, on purpose: they have different users and habits. Merging for them would need rules for what belongs to the template and what to the agent, and those rules would sometimes be wrong.

## 11. Tools for one-off work

The directory says how things should be, which suits what stays true. Sending a message or running an event again is done once and is over, so these are tools. They are on the `paddock` MCP server every session has (262 §6.11):

```text
session_send(name, text)
  Send a message to another of your conversations. A new one is created when the name is new.
  It does not see this conversation, so put everything it needs in text.
  To get an answer back, include the value of $PADDOCK_SESSION_ID and ask it to send with this tool.
  Returns the conversation's id. Follow it in ~/.paddock/status/sessions/<id>.json.

inbox_rerun(name, event?)
  Run the failed events of the inbox entry name again. With event, only that one, also when it is done.
  After you fix a function you do not need this: its failed events run again when the commit is live.
  Use it when the code was right and the other side was down.
```

- `session_send(name, text)` does what `agent.session(name).send(text)` does in a function, ids that begin with `ses_` included; one is called by the model and one by code. The message's actor is the sending session, and its text is delivered as it is.
- `inbox_rerun` waits up to 30 seconds and returns a line for each event, how it went. For more than ten events it returns how many succeeded and failed, and the first failure. Those that take longer go on.
- To look again later, an agent needs no tool: it writes an entry with `at` that sends to this conversation.

## 12. The developer's API

The developer and the agent change the same definition, through the same checks.

```ts
const agent = paddock.agent(agentId);

await agent.commits.create({
  message: "Answer in Spanish",
  files: { "AGENTS.md": text, "inbox/old.ts": null },   // null deletes a file
});
await agent.config.update({ model: "claude-opus-5-6" });   // a commit as well

for await (const commit of agent.commits.list()) { … }
await agent.commits.revert("d133041");

await agent.update({ selfEdit: false });
```

### 12.1 Routes

| Under `/v1/agents/{agentId}` | Request | Response | What it does |
| --- | --- | --- | --- |
| `GET /commits` | — | `AgentCommitPage` | The commits that were live, newest first |
| `GET /commits/{commit}` | — | `AgentCommitDetail` | One commit and its difference from the version before it |
| `POST /commits` | `CreateCommitRequest` | `AgentCommit` | Commit files, or revert a commit |
| `GET /definition` | — | `DefinitionFilePage` | The files of the live version, by path. A link to a file has the size of that file. A link to a directory is left out: the files there have paths of their own |
| `GET /definition/{path}` | — | the file | A file of the live version |
| `GET /inbox` | — | `InboxEntryPage` | The entries |
| `GET /inbox/{name}/events?status=` | — | `InboxEventPage` | An entry's events, newest first |
| `POST /inbox/{name}/rerun` | `RerunInboxRequest` | `InboxEventList` | Run the failed events again, or one event. The answer is what was queued |
| `PATCH` | `UpdateAgentRequest` | `Agent` | `selfEdit`, among the agent's other settings (264 §3.1) |

The reads and the config routes (264 §3.8) work while the sandbox sleeps. A commit wakes the sandbox only when it changes an entry's function or packages, because those are loaded there; the call returns when that is done.

- The routes ask for `agents.read` and `agents.write` (371). A client token has none of them, and the client SDK does not have them.
- `POST` routes take an `Idempotency-Key` (264 §5.3). A commit's body is at most 5 MiB.
- A page has `data` and `nextCursor` (264 §2.6); a list has `data` only.
- A commit may be named by at least its first 7 characters.
- A write to the config route makes one commit that changes `paddock.yaml`, and for a skill the files under `skills/<name>/`. The lines of the file that say nothing of the change stay as they are, comments among them, and a comment stays on a line that is written anew. One that changes nothing makes no commit. With `resetSessions`, the same transaction clears each session's own value of the fields that changed, with a `session.config.updated` for each.

| HTTP | `code` / `reason` | When |
| --- | --- | --- |
| 400 | `invalid_request` | The commit fails a check. `message` is the text the agent would see |
| 404 | `not_found` | No such commit, file, entry or event |
| 409 | `conflict(behind)` | `parent` is given and is not the live version |
| 409 | `conflict(revert)` | The commit cannot be reverted on its own, because a later one changed the same place |
| 409 | `conflict(sandbox_lost)` | A function has to be loaded, and the agent's sandbox is lost |
| 503 | `unavailable(sandbox)` | A function has to be loaded, and the sandbox did not come up in time. Nothing changed; retryable |

### 12.2 Types

```ts
interface CreateCommitRequest {
  message?: string;                       // required with files; a revert without one names what it reverts
  files?: Record<string, string | null>;  // path to content; null deletes. Either files or revert
  revert?: string;                        // the commit to revert
  parent?: string;                        // refuse unless this is the live version
}

interface AgentCommit {
  id: string;
  message: string;
  createdAt: string;
  author: { kind: "agent" | "developer" | "paddock"; sessionId: string | null };
  files: string[];                        // what it changed
  status: "live" | "replaced" | "rolled_back";
}

interface AgentCommitDetail extends AgentCommit {
  diff: string;                           // a unified diff, at most 1 MiB
  diffTruncated: boolean;
}

interface DefinitionFile {
  path: string;
  size: number;                           // in bytes
}

interface InboxEntry {
  name: string;
  file: string;
  status: "open" | "closed";              // closed: a one-time schedule that has run
  url: string | null;                     // null for a schedule
  nextRunAt: string | null;               // only for a schedule
  commit: string;                         // the last commit that changed it
  queuedEvents: number;
  failedEvents: number;
  error: string | null;                   // why it does not load, or is not connected
}

interface InboxEvent {
  number: number;
  status: "queued" | "running" | "done" | "failed" | "dropped";
  receivedAt: string;
  runs: number;
  commit: string | null;                  // of its latest run, as are the fields below
  durationMs: number | null;
  httpStatus: number | null;
  error: string | null;
  sessionIds: string[];
}

interface RerunInboxRequest {
  event?: number;                         // left out: every failed event
}
```

A push of several commits is one entry of the list, with the id and the message of its latest. `InboxEvent` has no request: the headers and the body are only in the sandbox's record.

`Agent` has `commit`, the live version's id; `selfEdit`; and `template`, which is null for a bare agent and else `{name, version, latest}`: the version it has (section 10) and the newest there is.

### 12.3 Creating an agent

The first commit is the template's files, or a bare agent's (section 2.2), and has the author `paddock`. `config` in the request is a second commit on top. The checks of section 3.2 apply, except that no function can be loaded before there is a sandbox. An agent whose definition lists entries therefore gets its sandbox at once, and the first connection loads the functions and reports each entry's schedule or its error. Until then an entry has an address and takes events, since only loading it shows whether it is a schedule.

## 13. Fork and delete

A **fork** (509) copies the repository with its whole history. The new agent's first commit of its own, by `paddock`, takes the entries out of `inbox`: two agents would otherwise handle the same events. The files are there, and listing one turns it on, with a new address.

**Deleting** an agent closes its entries: their addresses answer 404 at once. A webhook registered with a platform stays registered there.

## 14. How it is built

### 14.1 On the server

The gateway owns an agent's repository. Every write goes through the agent's log append (263 §2.1), in one transaction with the events of section 15.

| Table | Holds |
| --- | --- |
| `gw_agent_commits` | One row per accepted commit: agent, commit, author, message, files, status, what its `paddock.yaml` says, the message `Definition` of `paddock.link.v1`, and a digest of its instructions, its setup script and each skill, links followed: they say what differs between two versions |
| `gw_agent_skills` | The files of a skill, by the digest. They are stored when a version that has them goes live, and stay while one of the last nine versions has them |
| `gw_agent_packs` | The agent's git packs, in order. Each holds the objects an accepted commit added |
| `gw_inbox_entries` | Agent and name; address; open or closed; file, bundle digest and what it imports; schedule and next run; the last notice |
| `gw_inbox_events` | Agent, entry and number; status; run number and commit; the raw request, until the event is done; error, status, duration. An event that is done runs again with the request of its record in the sandbox |

- **The official git program does all git work** on both sides. A library that parses objects its own way could see something else than the agent's git does, and a check could be passed by.
- To read files, a gateway instance rebuilds the repository from `gw_agent_packs` into a local cache, which it can lose at any time: work that git fails on with a copy from before runs once more, on a new one. Only what loses files while it runs may fail, and its next try works. git runs there without any configuration of the host or the repository, without hooks, and with strict object checks on what it receives.
- What changes an agent's inbox reads the rows it needs under the lock on the agent's row, changes them in memory, and writes those that differ in the transaction that appends its events (`internal/platform/rows`).
- A new version is compared with the live one again inside the transaction, under a lock on the agent's row, so two commits never both win.
- The gateway parses `paddock.yaml` once, when it accepts it. The config it computes is what the API returns and what the daemon applies. The config's own routes return the files of the skills with it (264 §3.8), which are read from the rows too: only a commit, a difference, a file and a function take git.

### 14.2 In the sandbox

| Path | Owner | Holds |
| --- | --- | --- |
| `/home/user/.paddock` | user | The working copy, with `README.md` and `status/` as read-only files |
| `/var/lib/paddock/agent/<agent>.git` | root | The accepted commits, and what paddockd keeps for this agent, such as a push that could not be sent |
| `/var/lib/paddock/agent/hooks/` | root | The hook that takes a push |
| `/var/lib/paddock/agent/live/` | root | Exports of the versions in use: the live one, the last good one, and any that a run or the setup script still uses |
| `/var/lib/paddock/inbox/` | root | The `state` of each source |

- **A push stays in the sandbox.** The working copy's repository is its own `origin`: in the git namespace `live` of it, `main` is the live version, from which `git pull` reads and to which `git push` writes. After a commit, a hook in the working copy writes the commit's id to a file in `.git/paddock/`, waits for paddockd's answer in another one and prints it. A `git push` ends in a hook that does the same, git's `proc-receive`, which decides a push in git's place. Files work in every permission mode, also where a harness blocks the network.
- paddockd runs git in the working copy as `user`, never as root. What harnesses and functions run is exported from paddockd's own repository, which the agent cannot write.
- An export can be deleted at any time, because paddockd makes it again from that repository; it does so with all of them when it starts. A session gets the content of an export and no path into it. A link in an export may lead anywhere, so paddockd, which runs as root, never follows one out of it.
- npm packages are installed with `npm ci` as `user` when a file that npm reads for it changes (section 3.2) or the sandbox is new, and kept by the digest of those files. What nothing has used for an hour is removed when others are installed or another version comes into use.
- A function is bundled with esbuild, with source maps, and its npm packages left outside the bundle. The process that runs it is Node, as `user`, with the environment of the agent's terminal; its result comes back on a channel of its own, so what it prints cannot be taken for a result.
- A session's harness restarts only when something it runs with changed: a commit that touches one skill does not restart a session for the others.

### 14.3 On the link

What the daemon starts is a call of `paddock.link.v1.DaemonGateway`, beside the connection it already has (263 §5). What the gateway starts is a frame on that connection.

| Call | What it carries |
| --- | --- |
| `PushCommit` | A commit, its pack, the session that made it, and what loading its functions found. The answer is the lines of the output and the events that run again, or the reasons it was refused |
| `GetPacks` | The packs after the last one the daemon has |
| `ReportVersion` | A version is good; or it did not start and the last good one did, with the error |
| `ReportInboxEntries` | What loading the live version's functions found, and how a source's `open` or `close` went |
| `FinishInboxRun` | How a run went: response, messages, error, duration. The answer is the sessions the messages went to |
| `SendToSession`, `RerunInbox` | The tools of section 11 |

| Frame | What it carries |
| --- | --- |
| `AgentLive` | On connecting and after every change: the live and the last good version, each with its config and entries, the switch, the template's versions, and the number of the latest pack, all as they are at one moment |
| `InboxEvent` | An event to run: entry, number, run, commit, and the request or the tick |
| `InboxState` | The entries as `status/` shows them, and the events whose status changed without a run |
| `AgentUsage` | The tokens the agent has used today and this month |
| `Request` to check a commit | Load the functions of a commit the developer makes, before it is accepted |

A commit's id makes a repeated `PushCommit` harmless, and the numbers of the event and the run do so for `FinishInboxRun`. When a daemon reconnects, it names the runs it still works on or has a result for; the gateway keeps those and queues the others again.

## 15. What the log records

Every change of state is an event in the agent's log. A developer can follow them; none of them wakes the agent. The shapes are in 261 §9.

| Event | Written when |
| --- | --- |
| `agent.commit.accepted` | A commit is live: its id, message, author and files |
| `agent.commit.rejected` | A pushed commit was refused: its id and the reasons |
| `agent.commit.start_failed` | An attempt on a version failed (section 9): the session whose settings it had, the attempt, the error |
| `agent.commit.rolled_back` | A version was replaced by the last good one: from, to, the error |
| `agent.template.available` | The template has a newer version |
| `agent.setup.completed`, `agent.setup.failed` | The setup script ran in a new sandbox |
| `agent.inbox.opened`, `agent.inbox.closed` | An entry opened, or closed because it was taken out or its one run is done |
| `agent.inbox.received` | An event was stored: its number and size |
| `agent.inbox.handled`, `agent.inbox.failed` | A run ended: the commit, the duration, the status and the sessions it wrote to; or the first line of the error and its position |
| `agent.inbox.rejected` | A request was turned away over a size limit |
| `agent.inbox.dropped` | Events were given up: how many, and why |
| `agent.inbox.connect_failed` | A source's `open` or `close` failed |

A session writes `session.config.applied`, with the commit, when it takes over a version, also when its own config stays the same. No event contains an address, a header or a body.

## 16. Limits

| What | Limit | Past it |
| --- | --- | --- |
| What one commit adds; the whole directory, checked out | 25 MiB; 100 MiB and 10,000 files | The commit is refused |
| `paddock.yaml`; a skill; a function with what it imports, npm packages not counted | 256 KiB; 4 MiB; 2 MiB | The commit is refused |
| A file's path; each name in it | 1,024 bytes; 255 bytes | The commit is refused |
| Loading the functions of a commit; answering a push | 75 seconds; 110 seconds | The commit is refused; it is not live yet, and is pushed again |
| Open entries of an agent | 100 | The commit is refused |
| A request's body; its headers | 5 MiB; 64 KiB | 413 |
| Bodies that one instance of the gateway reads and stores at a time | 256 MiB. 64 MiB of them are for bodies up to 64 KiB, so that these do not wait behind large ones; a body of unknown length counts as 5 MiB | The request waits for a place, after 30 seconds 503 |
| A response's body | 1 MiB | The run fails |
| Requests to an entry | 10 per second, bursts of 100 | 429 |
| Events waiting, per agent | 1,000, and 200 MiB | 429 |
| Failed events kept, per entry | 1,000, 200 MiB, 30 days | The oldest are dropped |
| Finished events kept, per entry | 1,000 | The oldest are deleted |
| A run | 60 seconds | It is killed, and has failed |
| Functions running at once, per agent | 4, and 4 questions | The others wait |
| Messages of a run | 20, each 256 KiB | The run fails |
| What a run prints | 64 KiB | The last 64 KiB are kept |

They are constants of the code (675 §9). No entry has limits of its own.

## 17. Security

| Risk | What stands against it | What remains |
| --- | --- | --- |
| Text from outside talks the agent into changing itself | A message says which entry it came from; every change names the session that made it and can be reverted | It cannot be prevented. A change stays and reaches every session. Where that is not acceptable, self-changes are turned off |
| The agent widens its own permissions | Turning self-changes off | It is allowed by default: `permission_mode` is a default, not a limit |
| Going around the switch | The gateway checks it; harnesses run from the export only root can write | A session can change its own home directory for as long as it runs |
| A secret is committed | `paddock.yaml` takes only names; `sessions/` and the like are refused | One written into code is not recognized |
| Repository content attacks paddock | No submodules or links that leave the directory; strict object checks; git never runs as root in a directory the agent can write | — |
| An address is guessed | 128 random bits, never in a log | Whoever learns it can post to it until the entry is renamed |
| A forged event | The function checks the signature; the README says so | An entry without a check relies on its address |
| Requests that cost money | Rate and queue limits; at most a minute until sleep | A bad signature is found only by running the function |
| Sessions that keep giving each other work | The log and `status/` show what is used | There is no cap on usage |
| Phishing pages on paddock's domain | Section 6.4 | — |
| Credentials in request headers | Only in the event queue and the sandbox's record; not in the log or in any API | Every program in the sandbox can read them |

A secret that checks signatures has to be readable by the function, and so by the agent; it can only be used to forge events to the agent itself. A function sees exactly what the agent's terminal sees: a secret that is bound to hosts (265 §4) is a placeholder there too.

## 18. Failures

A commit is accepted whole or not at all. An error before an event is stored is the sender's to repeat, and an error after it is paddock's to deal with. Some senders never repeat a failed delivery, so storing an event is one database write that waits for neither the sandbox nor the function.

| What happens | What paddock does | Who learns of it |
| --- | --- | --- |
| A commit fails a check | The live version stays | The agent, in the output; if it stops there, by a notice |
| The link is down during a commit | It is pushed again later | The output says `Not live yet` |
| A new version does not start | Section 9 | The log; the agent, with the error, when it loses a commit of its own |
| A function throws or runs too long | The sender got a 200; the event is failed and runs again after a fix | The agent, by a notice |
| The turn that should fix it fails itself | The event stays failed | The agent, once a day |
| paddockd restarts during a run | The run starts over once it is back | The record shows two runs |
| The sandbox sleeps or is going to sleep | It is woken, and the event runs | — |
| The sandbox does not wake | The events wait; waking is retried with growing pauses | The log |
| A new sandbox cannot load a function of the live version, such as when npm's registry is down | It is tried again after 1 minute, then after twice as long each time, up to 1 hour, and at once when an event comes. Once it loads, its failed events run again | The entry's `error` in `status/`; the agent, by a notice |
| A gateway instance restarts | What is stored goes on; what is not is sent again by the sender | — |
| The database is down | 503 to senders; a commit is not live yet | The deployment's monitoring |
| The sandbox's disk is full | Events run; a record may be missing | The log has the result |
| The sandbox is lost and created anew | The definition, the entries and their addresses come from the server; sessions, memory and files the functions wrote are gone | The log |

## 19. Left out

Known limits:

- Sessions share one directory, so a commit can take along what another session has half finished. A half-written function fails its check; half-written instructions do not.
- A platform that only offers a long-lived connection cannot be connected this way.
- An answer that has to be made on the spot can miss the 2 seconds when the sandbox sleeps or the entry is busy. The event is handled all the same.
- Functions are TypeScript or JavaScript. They can start a program in any language.

Left out, each addable without a change to what is here: approval before a change takes effect; cloning an agent's repository from outside; sources for GitHub, Slack and others; functions outside the sandbox; delivering what an agent sends out; keeping sessions on the server.

## 20. Acceptance

| What | Passed when |
| --- | --- |
| No memory | On Claude Code, Codex and Pi, three times each: every step is a new session that gets one sentence and no hint. It adds, changes and removes an entry, changes the model, and saves a skill, on its own |
| Memory | What one session writes down, a new one uses, on all three |
| A long conversation | After two compactions, "from now on" still changes `~/.paddock` |
| Mistakes | A syntax error, a missing package, a file not listed, a change not committed, a copy that is behind, a webhook left registered: the agent corrects each from the output or a notice |
| A broken version | A wrong model, a bad launch setting, an endpoint that does not answer, a broken MCP server: rolled back, or replying all the same; never rolled back when the last good version fails too |
| A cut at every step | Killing paddockd, cutting the network and putting the sandbox to sleep between any two steps of sections 3.1 and 6.1: no half-accepted commit, no lost event, no repeated message |
| Both sides at once | The agent and the developer commit over and over at the same time, and no change is silently overwritten |
| The switch | Once off, nothing the agent does changes the live version, in running sessions either |
| Speed | Awake, 95% of requests are answered in 0.5 seconds; asleep, 95% of events have run in 2.5 seconds; 95% of commits have their result in 3 seconds |
| Real use | An agent that maintains a GitHub repository and a small personal agent run for a day without anyone stepping in |

Every release repeats a small part of this with the real harnesses. On Claude Code, Codex and Pi, an agent changes its instructions and takes a webhook, each on one request in a person's words, and a commit with a model that does not exist is rolled back (`e2e/directory_test.go`, run by `make e2e-local`).
