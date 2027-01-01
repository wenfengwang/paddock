# paddock projects and the auth plugin (371)

## Contents

1. Purpose and scope
2. Projects
3. The auth plugin
4. Assembling a deployment's api
5. Routes
6. SDKs and CLI
7. Testing

---

## 1. Purpose and scope

### 1.1 The boundary: paddock knows projects and identities, nothing of tenants

paddock is deployed in very different ways:

- one person runs `paddock server` on their own machine, and is the only one who ever calls it;
- a team runs paddock on its own infrastructure, and its few backends call it;
- a hosted service serves many tenants. Each tenant is an organization with members and roles, owns some projects, holds credentials of its own, lets third-party apps act for it, and has limits of its own on what each tenant runs.

Each of these needs its own answer to two questions: who is calling, and what may they do. The first deployment needs one secret and nothing else. The third needs a user directory, an API key store with revocation, OAuth grants to third-party apps, membership and roles, and its own limits on use. Whatever paddock built in for one of them would be wrong, or dead weight, for the others; and anything the framework stored about tenants, such as which organization owns a project, would have to be kept consistent with the hosted service's own tables, which are the truth.

So paddock draws a hard line:

- **paddock knows projects and identities, and nothing else about who is calling.** A project partitions resources: templates, agents, model providers and sandbox provider instances. An identity is what a deployment's plugin says a credential is: a stable id and a display name. paddock records the identity as the author of what it writes, and asks the plugin what it may do.
- **Everything about tenancy lives outside paddock**, in the deployment and its plugin: tenants and organizations, users, members and roles, which tenant owns which project, the credentials themselves, their creation, storage, rotation and revocation, OAuth grants to third-party apps, and any limit on what a tenant may run and why. paddock has no tables, routes, SDK calls or CLI commands for any of them.

The one credential paddock issues itself is the **client token**: a short-lived, signed token for agents of one project or one session, with grants. A deployment's backend mints it for a browser or a phone app, which must never hold the deployment's own credential.

### 1.2 What this document covers

The **auth plugin** is the interface between paddock and a deployment. It is compiled into the deployment's api binary and answers three questions: whose credential is this (`Authenticate`), may this identity perform this action here (`Allow`), and which projects may it see (`Projects`). paddock also asks `Allow` itself, with no identity, before every model call of an agent and before it starts or wakes an agent's sandbox, so a deployment may refuse either (section 3.4). paddock ships a default plugin that accepts one fixed random secret, generated per deployment, and lets its holder do everything. A deployment that needs more writes its own plugin and builds its own api with it.

This document says:

- what a project is, and when it can be deleted (section 2);
- the auth plugin: its interface, which credentials reach it, the actions, where it is called, the rules every implementation follows, the default plugin, and a hosted service's plugin as an example (section 3);
- how a deployment builds an api with its own plugin, and why only the api (section 4);
- the routes that name a project, and the routes of projects and client tokens (section 5);
- what the SDKs and the CLI do with projects and credentials (section 6).

"261", "263", "264", "265" and "395" below refer to [261-core-model.md](261-core-model.md), [263-server-and-protocol.md](263-server-and-protocol.md), [264-api-and-sdk.md](264-api-and-sdk.md), [265-security.md](265-security.md) and [395-sandbox.md](395-sandbox.md). 264 keeps the full route tables and types, 395 those of the sandbox provider instances, and 265 the format and checks of client tokens.

### 1.3 Terms

| Term                  | Meaning                                                                                                                                                                       |
| --------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Project               | The unit that holds templates, agents, model providers and sandbox provider instances. Its id is `prj_` and a ULID                                                            |
| Credential            | The bearer value of a request's `Authorization` header. Either a client token, which paddock checks itself, or a deployment credential, which the plugin checks (section 3.3) |
| Deployment credential | Any credential that is not a client token. What it looks like, who holds it and how it is revoked are the plugin's alone                                                      |
| Identity              | What the plugin's `Authenticate` returns for a deployment credential: a stable id and a display name (section 3.2)                                                            |
| Client token          | A short-lived token paddock signs, for agents of one project or one session, with grants. Minted with a deployment credential (section 5.2, 265 §5.7)                               |
| Action                | A name for what a route does, such as `agents.send` (section 3.4)                                                                                                             |
| Auth plugin           | The interface the api calls to authenticate a deployment credential and to decide what its identity may do (section 3.2)                                                      |
| Default plugin        | The plugin paddock ships, and the one `paddock-api` and `paddock server` run: one fixed secret per deployment, which may do everything (section 3.7)                          |
| Deployment's api      | An api binary a deployment builds from paddock's public package with its own plugin, in place of `paddock-api` (section 4)                                                    |

---

## 2. Projects

A project is a row of `api_projects`: an id, a name, when it was created and when it was last changed. Every template, agent, model provider and sandbox provider instance belongs to exactly one project, recorded when it is created and never changed. An agent's secrets and config belong to the agent, and so to its project. An agent's project is in the agent registry (263 §2.1), so every route under an agent or one of its sessions knows its project from the agent. Nothing in one project refers to anything in another.

A project records no owner. Which identities reach a project is the plugin's answer (section 3); a deployment that groups projects, such as by organization, keeps the grouping in its own tables.

A project is created with `POST /projects`, read with `GET /projects/{projectId}`, renamed with `PATCH /projects/{projectId}` and deleted with `DELETE /projects/{projectId}` (section 5.3).

**Only an empty project can be deleted.** A project is empty when it holds:

- no agent that is not deleted (an agent counts as deleted once its delete succeeded);
- no template, and so no template version;
- no model provider;
- no sandbox provider instance.

Secrets do not count by themselves: they belong to agents and go with them. A delete removes the project alone and nothing in it; the caller deletes each of those first. Anything else is `409 conflict(project_not_empty)`, with `details.contents` naming the kinds the project still holds, of `agents`, `templates`, `modelProviders` and `sandboxProviders`.

After an agent is deleted, its sandbox may still be on its instance, one of the instance's orphans while paddock deletes it (395 §3.10). It does not keep the project from being emptied: the instance's delete succeeds and leaves it where it is (395 §3.5).

A delete is linear with every other request: once it succeeded, every request under the project's path is `404 not_found`. A create in the project, of an agent, a template version, a model provider or a sandbox provider instance, either finishes before the delete, which then finds the project not empty, or fails after it with `404`.

---

## 3. The auth plugin

### 3.1 Why a plugin

Every public request reaches the api, directly or, for the gateway's routes, through the api's internal `Authorize` (section 3.5). The api is therefore the one place that sees every credential on every route. For a deployment credential it asks the plugin twice: who is this, and may they perform this action, in this project, on this agent. The plugin answers from the deployment's own state, and the api enforces the answer. The api decides nothing about identities or permissions itself.

One interface carries both questions because they are answered from the same state. A hosted service that looks a key up in its own table to authenticate it reads, in the same row, the organization and scope that decide what the key may do. A deployment that accepts OAuth access tokens from its sign-in provider verifies the token and reads the grant it carries. Splitting authentication from authorization across two interfaces would make every deployment implement both against one store.

### 3.2 The interface

```go
// Plugin authenticates a deployment's credentials and decides what each
// identity may do. The api calls it on every request that does not carry a
// client token, and keeps nothing of its answers. It must be safe for
// concurrent use.
type Plugin interface {
	// Authenticate returns the identity of credential, or
	// ErrUnauthenticated when the plugin does not accept it. Any other
	// error fails the request; it never accepts it.
	Authenticate(ctx context.Context, credential string) (Identity, error)
	// Allow reports whether the request's identity may perform its action.
	// A denial may carry reason, a short text for the person the refusal
	// reaches; paddock shows it only for models.use and sandboxes.run. An
	// error fails the request and never allows it, except for models.use
	// and sandboxes.run, which an error allows (section 3.6).
	Allow(ctx context.Context, req Request) (allowed bool, reason string, err error)
	// Projects returns the projects the identity may reach, for
	// GET /projects and GET /projects/{projectId}.
	Projects(ctx context.Context, id Identity) (Projects, error)
}

// ErrUnauthenticated is what Authenticate returns for a credential the
// plugin does not accept.
var ErrUnauthenticated = errors.New("unauthenticated")

// Identity is who a deployment credential belongs to. paddock records it
// as the author of the writes made with it.
type Identity struct {
	// ID is stable for as long as the identity exists, 1 to 255 bytes.
	ID string
	// Name is shown to people, at most 200 characters; it may be empty.
	Name string
}

// Request is one action an identity asks to perform.
type Request struct {
	Identity Identity
	Action   Action
	// Project is the project the action is in: the project in the path,
	// or the agent's project. For projects.create it is the id the api
	// gives the project it is about to create.
	Project string
	// Agent is the agent the action is on, or "" for an action that names
	// no agent.
	Agent string
	// Author is the id of the author the request's Paddock-Author header
	// names (264 §2.5), or "" when it carries none. Allow decides whether
	// the identity may write as that author.
	Author string
	// Details are the facts of the action, with the keys section 3.4
	// lists for it. Only models.use and sandboxes.run carry any.
	Details map[string]string
}

// Projects is the set of projects an identity may reach.
type Projects struct {
	// All means every project of the deployment, those created later
	// included; IDs is then ignored.
	All bool
	// IDs may name ids that no project has, such as a deleted project's;
	// the api lists only the projects that exist.
	IDs []string
}

// Action is what a route does (section 3.4).
type Action string
```

**Identity.** The api records an identity as the actor of what it writes: `{kind: "service", id: Identity.ID, name: Identity.Name}`, or, when the request's `Paddock-Author` header names an author, the `user` actor of that author, for whom the caller acts (264 §2.5). The id must therefore stay the same for as long as the credential's holder exists, across its rotations: a hosted service gives the id of its key, or of the OAuth grant, never the credential itself or anything derived from it. An identity whose `ID` is empty or longer than 255 bytes is a plugin error (section 3.6). paddock makes no judgment about whether an identity is a person, a program or an app acting for someone; it records the identity as given.

**Author.** A request made with a deployment credential may name an author in its `Paddock-Author` header, the person the caller acts for (264 §2.5). The api passes its id in `Request.Author` to every `Allow` of the request, so the plugin alone decides whether the identity may write as that author, as part of the same answer that decides the action. The default plugin allows any author.

**What the api has checked.** The api passes facts it has already checked: the identity is the one `Authenticate` returned for this request's credential, and when the request names an agent, the agent is in the api's registry and the request's project is the agent's project. A route under a project passes the project as the request names it, before the api looks it up (section 3.5), so the plugin may be asked about a project that does not exist. The plugin does not check these facts again.

**Creating a project.** The api gives a new project its id before it asks `projects.create`, passes it in `Request.Project`, and creates the project only on a yes; a retry that replays the create's receipt (section 5.3) asks with the receipt's id. A plugin that groups projects, such as by organization, records the new id in its own state before it answers yes, so an identity whose scope is the group reaches the project from its creation. An id it recorded for a create that then fails, and the id of a project deleted later, name no project, and `GET /projects` leaves them out.

### 3.3 Which credentials reach the plugin

Every request to the public API carries `Authorization: Bearer <credential>` (264 §2.2). paddock tells its own client tokens apart by their prefix, `pdk_at_` (265 §5.2): a client token is checked by paddock alone, by its signature, expiry, scope and grants, and never reaches the plugin. Every other credential is a deployment credential: the api passes it to `Authenticate` as it is, and the plugin alone decides whether it is valid. paddock imposes no format on it, except that it must not begin with `pdk_`, which paddock keeps for its own tokens. A request with no credential is `401 unauthenticated` and reaches no plugin.

`Authenticate` returning `ErrUnauthenticated` is `401 unauthenticated` with no `reason`, the same answer for an unknown, a malformed, an expired and a revoked deployment credential: why the plugin refused it is the plugin's to tell its users, not paddock's.

### 3.4 The actions

Each public route that takes a deployment credential performs exactly one action, except client token creation, which asks several, and `GET /projects` and `GET /projects/{projectId}`, which ask none (both below). The actions are coarse on purpose: each separates something a deployment plausibly grants apart, and nothing finer. The package of section 4.2 has a constant for each.

| Action               | Routes (264 §3, section 5 below)                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| -------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `projects.create`    | `POST /projects`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `projects.update`    | `PATCH /projects/{projectId}`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `projects.delete`    | `DELETE /projects/{projectId}`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `templates.read`     | `GET /projects/{projectId}/templates…`                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `templates.write`    | `POST /projects/{projectId}/templates/{name}/versions`, `DELETE /projects/{projectId}/templates/{name}`, `DELETE /projects/{projectId}/templates/{name}/versions/{version}`                                                                                                                                                                                                                                                                                                                                    |
| `providers.read`     | `GET /projects/{projectId}/model-providers…`, `GET /projects/{projectId}/models`                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `providers.write`    | `POST`, `PATCH` and `DELETE /projects/{projectId}/model-providers…`, the provider test                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `sandboxes.read`     | `GET /projects/{projectId}/sandbox-providers…` (395 §3.5)                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `sandboxes.write`    | `POST`, `PATCH` and `DELETE /projects/{projectId}/sandbox-providers…`                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `agents.read`        | `GET /projects/{projectId}/agents`; reading an agent, its config and its secrets' names; the agent watch; the agent's model catalog (`GET /agents/{agentId}/models`); listing and reading sessions, their live facts, their config and their views, and the session watch; reading an input's attachments (`GET /sessions/{sessionId}/messages/{messageId}/attachments/{name}`); the raw events and their stream; its commits, the files of its directory, and its inbox entries with their events (351 §12.1) |
| `agents.write`       | `POST /projects/{projectId}/agents`; changing an agent's metadata, sandbox provider instance, `idleSleepSeconds`, `selfEdit` and config, committing to its directory, reverting a commit, running events of its inbox again (351 §12.1), setting and deleting its secrets, forking it, recreating its sandbox                                                                                                                                                                                                  |
| `agents.delete`      | `DELETE /agents/{agentId}`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `agents.send`        | Creating a session, with or without a first message, and deleting one; sends, the files written for a message, stops of the turn, threads and tasks, compacts, answers and dismissals; a session's metadata and config changes                                                                                                                                                                                                                                                                                                                  |
| `agents.files.read`  | Listing and reading files; file watch                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `agents.files.write` | Writing and deleting files                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `agents.sandbox`     | Exec; opening, listing, reading, attaching to and closing terminals                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `usage.read`         | `GET /sessions/{sessionId}/usage`, `GET /agents/{agentId}/usage`, `GET /projects/{projectId}/usage` (529 §6)                                                                                                                                                                                                                                                                                                                                                                                                   |
| `models.use`         | No route: paddock asks it before it forwards each model request of an agent (below)                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `sandboxes.run`      | No route: paddock asks it before it starts or wakes an agent's sandbox (below)                                                                                                                                                                                                                                                                                                                                                                                                                                 |

**Actions paddock asks itself.** A deployment may refuse to let an agent call a model or run its sandbox, for reasons of its own that paddock does not know. paddock asks two actions for this, each with an empty `Request.Identity`, the agent in `Request.Agent`, its project in `Request.Project`, no author, and the facts of the action in `Request.Details`, whose keys are the contract below. The plugin alone decides; paddock decides nothing about whether to ask, and asks whatever the provider.

| Action          | Asked                                                                                                                                                                       | `Request.Details`                                                                                                                                                                                                                                                                                    |
| --------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `models.use`    | By the model endpoint (675 §6), before it forwards each model request an agent's harness sends, whatever its model provider | `provider`: the model provider's name; `scope`: `deployment` for a provider of the deployment's file, `project` for one of the agent's project (675 §5.1); `model`: the model id the request names; `mode`: the requested service mode (675 §6.4), `fast` for native fast requests, `""` otherwise           |
| `sandboxes.run` | By the runtime, before it creates and starts a new sandbox of the agent or wakes its sleeping one, whatever its provider instance                                          | `provider`: the sandbox provider instance, a project instance's `sbp_` id or a deployment instance's name; `scope`: `deployment` or `project`; `vcpus` and `memoryGiB`: the size of the sandbox's last run as its provider reported it, decimal numbers, `""` when it reported none, as for a sandbox not created yet                                                     |

Every other action carries no `Details`.

- **A refused model request** is answered `403` with the vendor's error body, type `permission_error`, the plugin's reason as its message (or "the deployment refused this model call" when it gave none) and `X-Should-Retry: false`, and is not forwarded. The harness reports it as an error of the turn, `auth_failed` with that message (261 §4.2). A model request is never refused part way: the question comes before the request is forwarded.
- **A refused start or wake** starts nothing: the sandbox stays `sleeping`, or not created, and the runtime appends `agent.sandbox.failed` with reason `refused` and the plugin's reason (or "the deployment refused to start the sandbox"), which every session's view shows as a marker with transition `failed` and reason `refused` (264 §4.1). The runtime does not try again by itself; the next wake asked for (a message, an inbox event, a commit whose functions have to be loaded, a file operation, an exec or a PTY) asks again. A file operation, an exec or a PTY whose wake is refused fails with `403 forbidden(sandbox_refused)`, whose message is the plugin's reason (264 §2.7). Messages and inbox events queued meanwhile wait for the next wake. Recreating a lost sandbox is a start too: a refused recreate creates nothing, leaves the sandbox lost, appends `agent.sandbox.refused` and fails with the same `403 forbidden(sandbox_refused)`.
- **A sandbox that is awake is never asked about** and never stopped by a denial: its exec, files, terminals and the session reads all keep working, and so does every other route of the agent. Rotating a sandbox's run, resuming one its provider paused at its run's end while awake, and rebooting one are not starts.
- **No answer is kept.** The model endpoint asks `models.use` before every model request, which waits for the answer, and the runtime `sandboxes.run` at every start and wake. A changed answer counts from the next question on.
- **The default plugin** allows both.

An action on one agent, or on a session of it, is asked with that agent in `Request.Agent`. An action under a project that names no agent, such as `POST /projects/{projectId}/agents` or `GET /projects/{projectId}/agents`, is asked with `Request.Agent` empty.

`agents.send`, `agents.files.read`, `agents.files.write`, `agents.sandbox` and `usage.read` are what a client token's grants can carry (264 §3.9), so a deployment can give an identity exactly what a token can hold. A client token asks no action: its reads, each covered agent's model catalog among them, need no grant, except usage reads, which need `usage:read`; its session deletes need `sessions:manage` (264 §3.9).

**Client token creation**, `POST /projects/{projectId}/tokens`, asks, for each agent the token is to cover, `agents.read` on that agent, and then the action of each grant the token is to hold on that agent. A token narrowed to a session is asked about the session's agent. Every question names its agent:

| Grant             | The identity's action |
| ----------------- | --------------------- |
| `sessions:send`   | `agents.send`         |
| `sessions:manage` | `agents.send`         |
| `files:read`      | `agents.files.read`   |
| `files:write`     | `agents.files.write`  |
| `terminal`        | `agents.sandbox`      |
| `usage:read`      | `usage.read`          |

The token is created only when every answer is yes, so a token never holds more than the identity that minted it may do when it is minted. The agents asked of are the ones the request names, in the path's project, before paddock checks that they belong to it; a token narrowed to a session is asked of its session's agent, or of the project when the project has no such session. Only an identity the plugin allows learns that an agent or a session is not the project's (`400 invalid_request`); any other identity gets `404 not_found` whether it exists or not.

**`GET /projects` and `GET /projects/{projectId}`** perform no action. Every identity may call them. The list returns the projects that exist among the plugin's `Projects` for the identity, so an id there that no project has, such as a deleted project's, is left out; a get of a project outside that set is `403 forbidden`, and of one inside it that does not exist `404 not_found` (section 5.3).

**A new route** gets one of these actions, or a new action when none of them fits. A plugin denies an action it does not know (section 3.6), so a new action is closed until the deployment allows it.

### 3.5 Where it is called

**Actions paddock asks itself.** `models.use` and `sandboxes.run` are asked through the api's internal `AllowUse` (263 §2.3), which the model endpoint and the runtime call with the action, the agent and the details: the api finds the agent's project and asks `Allow`, and answers a plugin error as `UNAVAILABLE`, so the caller allows that request, logs it and keeps no answer. In `paddock server` the model endpoint runs in the api's process and calls the same.

**In the api.** For a request with a deployment credential, the api calls `Authenticate` first. On an identity, it finds the request's project: the path's `{projectId}` for a route under a project or a project route, the agent's project from the registry for a route under an agent, and the id it gives the new project for `POST /projects` (section 3.2). It then calls `Allow` once, or once per action for token creation (section 3.4), with the author the request names, and carries the request out only when every answer is yes. `GET /projects` and `GET /projects/{projectId}` call `Projects` instead of `Allow`. A request with a client token calls no plugin: the token's scope and grants decide, as 264 §3.9 says.

**For the gateway's routes.** The gateway serves sessions, sends, stops, questions, the session view, the agent and session watches, the raw events and their stream, and an agent's commits, directory and inbox (264 §1.2). It checks no credential itself. It sends the headers that name the caller, the route and what the path names to the api's internal `Authorize` (263 §2.3). Of a session it names the agent too, which only the gateway knows, and of a project's session list the agents that it is narrowed to:

```proto
// AuthorizeRequest is a request to a route of the public API.
message AuthorizeRequest {
  string route = 1; // the full name of its method, such as paddock.public.v1.Sessions.GetSession
  string authorization = 2; // its Authorization header
  repeated string author = 3; // its Paddock-Author headers
  string project_id = 4; // what its path names
  string agent_id = 5; // what its path names, or the agent of the session
  string session_id = 6; // what its path names
  // AgentIds are the agents of the project that the request asks for alone,
  // at most 100. The action is then asked on each of them, not on the
  // project, and one out of the caller's reach is not found.
  repeated string agent_ids = 7;
}

// AuthorizeResponse is who sends a request that may be carried out.
message AuthorizeResponse {
  paddock.core.v1.Actor actor = 1; // whom its writes are recorded with
  string project_id = 2; // the project of what the path names
  optional ClientToken token = 3; // unset for a deployment credential

  // ClientToken is what still binds the holder of a client token.
  message ClientToken {
    string session_id = 1; // the one session it is narrowed to; empty for a token of whole agents
    int64 expires_at = 2; // seconds since 1970
  }
}
```

The api decides as it does for a route of its own, with the same code. The contract says what each route needs: its action, and the grant a client token has to hold (264 §3.9). With a deployment credential, the api calls the plugin's `Authenticate`, finds the agent's project, and calls `Allow` with the identity, the action, the project, the agent and the author. On the project session list it asks on the project or on each filtered agent (264 §3.3). The gateway records the actor of the answer with what it writes (section 3.2).

With a client token the api asks the plugin nothing: the token's scope and grants decide. On a route that no grant opens, such as every route of a project, the answer is `403 forbidden` before the project or an agent is looked up, and says that a client token does not reach it.

A refusal reaches the gateway as a gRPC status that holds the public API's error (264 §2.7), and the client gets it as the api made it: `401`, `403`, `404`, `400`, or `503 unavailable` with reason `authorization` when the plugin cannot decide. The gateway gives the last one too when it cannot reach the api.

A request to an inbox entry's address, `/inbox/{address}`, takes no credential and calls no plugin: the address is its own secret, and the entry's function checks what the sender signs (351 §5).

**What a denial looks like.** A route under a project, and the project routes, ask `Allow` before they look anything up, so `403 forbidden` there says nothing about whether the project exists. A route under an agent or a session must look the agent up to find its project. A denial there is `404 not_found` when the identity may not read the agent either (`agents.read`), and `403 forbidden` otherwise. An identity therefore learns nothing about the ids in projects it cannot read.

**What is not there.** A request the plugin allows still needs what it names to exist. An allowed request under a project, and an allowed `GET`, `PATCH` or `DELETE /projects/{projectId}`, answer `404 not_found` when the project does not exist. A gateway route under a session that does not exist authenticates the credential, calls no `Allow`, and answers `404 not_found`. `DELETE /agents/{agentId}` asks `agents.delete` even when the agent is already deleted, because its registry entry keeps the agent's project: an allowed retry with the same `Idempotency-Key` replays the first answer while the delete's receipt is kept (264 §5.3), and any other allowed request answers `404 not_found`.

### 3.6 Rules for implementations

1. **paddock caches nothing.** The api calls `Authenticate` on every request with a deployment credential, and `Allow` or `Projects` as section 3.5 says, and keeps nothing of any answer beyond the request; nor does the model endpoint keep an answer to `models.use` (section 3.4). A plugin that caches does so in its own process, under its own policy.
2. **The plugin owns revocation.** paddock stores no credential and cannot revoke one. A credential is refused from the first request on which the plugin's `Authenticate` refuses it, and an identity loses an action from the first request on which `Allow` says no. How quickly that follows a change, such as a revoked key or a person removed from an organization, is the plugin's to decide and to state to its users.
3. **A plugin error denies, except for `models.use` and `sandboxes.run`.** When the plugin cannot decide, such as when its database is unreachable, it returns an error, from any of the three methods. The api then refuses the request with `503 unavailable` and reason `authorization`, and does nothing. An identity with an invalid `ID`, or with a `Name` longer than 200 characters, is such an error. For `models.use` and `sandboxes.run` an error, and a question that cannot reach the api, allow, and the asker logs it: an agent's work never stops because the plugin cannot answer.
4. **Deny what it does not know.** An action the implementation does not know is denied, and so is a project its own state does not cover.
5. **Answer from the deployment's own state.** The plugin reads its own tables, the memory of its own process, or a service the deployment uses for identity, such as its sign-in provider. It never calls paddock's public API, which would call the plugin again.
6. **A reason is short and for people.** A denial's reason is shown as it is to whoever the refusal reaches, up to 500 characters; a longer one is cut there. It is shown only for `models.use` and `sandboxes.run`; every other denial is `403 forbidden` or `404 not_found` as section 3.5 says, with no reason.

Two limits follow from where the decision is made, and an implementation cannot change them:

- **Long-lived requests are decided when they open.** A watch, the raw event stream, a terminal attach, a file watch and a streamed exec are authenticated and authorized when they start, and a later revocation or change does not end them. A client reconnects through the plugin again.
- **Tokens keep their grants.** A client token is checked by its scope and grants, not by the plugin. A token minted before its minter's credential was revoked, or before the identity lost an action, keeps working until it expires, at most 24 hours (265 §5.7), or until its agent is deleted. A deployment bounds this by the lifetimes it mints.

### 3.7 The default plugin

The default plugin accepts exactly one credential: the **deployment secret**, a fixed random string generated once per deployment. A request that carries it is the identity `{ID: "deployment", Name: "deployment"}`; any other credential is `ErrUnauthenticated`. `Allow` is yes for every action of section 3.4, `models.use` and `sandboxes.run` included, in any project, and `Projects` is every project of the deployment (`All: true`). An action it does not know is still denied. It compares the credential in constant time and reads nothing on a request.

The secret is one value, not a list. It is 32 random bytes, written in base64url without padding: 43 characters, none of them a prefix paddock keeps. `paddock-api` reads it from `keys.deployment_secret` of the deployment's file (675 §3.3) and refuses to start without it, or with a value shorter than 32 characters.

- **In a cluster** the secret is in the deployment's file, which is a Kubernetes Secret (675 §2.5). Whoever reads that Secret holds full access to the deployment, as whoever holds `keys.token` already does.
- **The local server**, `paddock server start`, generates the secret on its first start into its starter file, mode `0600` (675 §7.1), prints it once, and writes it to the server credentials file (264 §9.4), so the CLI with `--local` sends it by itself and a server SDK is given it as its credential. Later starts reuse it.
- **Rotation** is a new value: set it in the file and restart the api. The old value is refused from the restart on. Client tokens minted with the old value keep their grants until they expire (section 3.6).

The default plugin suits a deployment whose every caller is trusted with everything: one person's `paddock server`, or a team's own infrastructure whose backends share the secret. A deployment that must tell callers apart, revoke one of them, or give one less than everything writes its own plugin (section 4).

`paddock server start` also creates one project, the local project, and saves it in the server credentials file as the default (264 §9.4).

### 3.8 Example: a hosted service

A hosted service with organizations, members and third-party apps keeps all of them in its own tables and implements a plugin over them. paddock knows none of it.

**Its own keys.** The service issues keys of its own format, stores their hashes, their organization, their scope and their last use, and revokes them, all in its own database and console. Its `Authenticate` looks the key up by its hash and returns `{ID: <the key's id>, Name: <the key's name>}`; a revoked or unknown key is `ErrUnauthenticated`, from the next request on. A key's scope is the organization, which reaches every project the organization owns, those created later included, or one project of it.

**Third-party apps.** A person grants an app access to their organization through the service's OAuth sign-in. The app then calls paddock with the OAuth access token. `Authenticate` verifies the token with the sign-in provider, finds the grant it carries, and returns the grant's id as the identity's id and the app's name as its name. Revoking the grant in the service's console refuses the token from the next request on.

**What each identity may do.** `Projects` returns the organization's projects, or the one project. `Allow` is yes only for a project in that set, and only for the actions the service lets that identity take there, such as by the role of the member who created the key or approved the grant. When `Allow` says yes to `projects.create`, it records the new project's id (section 3.2) as the organization's before it answers, so every organization-wide identity reaches the project at once. A one-project key is never allowed `projects.create`. A deleted project's row may stay in the service's tables: `GET /projects` lists only projects that exist.

**Limits of its own.** The service limits its tenants in its plugin and its own services: `Allow` may refuse `agents.write` to an organization that may hold no more agents, or `models.use` and `sandboxes.run` to one whose agents may not run now, with a reason the person sees. paddock enforces the answer and keeps no count of its own.

---

## 4. Assembling a deployment's api

### 4.1 Only the api

The plugin runs in the api, and only there: the gateway's routes reach it through `Authorize` (section 3.5), and the runtime serves no public route. A deployment with its own plugin therefore builds its own api binary, and runs paddock's gateway and runtime images unchanged. Its api is built from the same paddock release as those images, because the three services speak the internal API, `paddock.svc.v1`, of one release.

The plugin is compiled into the binary. It reads the deployment's state with its own connections, and the api calls it in process, with no network call between them.

### 4.2 The public package

Everything of the api is in `internal/`, which Go lets no other module import. One package outside it, `github.com/wenfengwang/paddock/apiserver`, holds the whole surface a deployment's binary needs: the types of section 3.2 with the action constants, the default plugin, and a constructor driven by configuration. The api's own packages and its database code stay internal. A plugin may also receive a reader for the deployment's recorded provider usage (529 §7). The deployment's `go.mod` replaces two modules with the directories of the release it builds from: `github.com/wenfengwang/paddock` with the repository and `go.paddockai.dev/agentsdk`, which holds the core types, with its `agentsdk/`.

```go
// DefaultPlugin returns the plugin of section 3.7 for secret.
func DefaultPlugin(secret string) (Plugin, error)

// Config is everything the api needs to run. Each field is the value of
// the key of the deployment's paddock-server.yaml named beside it (675 §3.3).
type Config struct {
	HTTPAddr         string   // api.listen.http
	InternalAddr     string   // api.listen.grpc
	DatabaseURL      string   // database.url
	TokenKeys        []string // keys.token
	EncryptionKey    string   // keys.encryption
	GatewayAddr      string   // gateway.internal_addr
	RuntimeAddr      string   // runtime.internal_addr
	DeploymentSecret string   // keys.deployment_secret; only DefaultPlugin uses it
	LogLevel         string   // deployment.log_level
	// ModelProviders and SandboxProviders are the deployment's providers,
	// as the file lists them (675 §5.2, §5.3).
	ModelProviders   []ModelProvider   // models.providers
	SandboxProviders []SandboxProvider // sandbox.providers
	// Log is slog.Default() when nil.
	Log *slog.Logger
	// Plugin is required.
	Plugin Plugin
}

// LoadConfig reads the deployment's file at path and checks it against
// its schema, reporting every problem at once (675 §4).
func LoadConfig(path string) (Config, error)

// Run runs the api until ctx ends: it migrates the api's tables and
// serves the public routes and the internal API.
func Run(ctx context.Context, cfg Config) error
```

`cmd/paddock-api` is built on the same package: it loads the file named by `--config` and sets `Plugin` to `DefaultPlugin` of `DeploymentSecret`. A deployment's binary loads the same file, sets its own plugin, and is a drop-in replacement for the `paddock-api` image; it needs no `keys.deployment_secret`. Whatever its plugin needs of its own it reads from its own configuration, never from paddock's file (675 §9). A deployment's `main` is a few lines:

```go
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	configPath := flag.String("config", "/etc/paddock/paddock-server.yaml", "")
	authPath := flag.String("auth-config", "/etc/myauth/config.yaml", "")
	flag.Parse()
	cfg, err := apiserver.LoadConfig(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	cfg.Plugin = myauth.New(*authPath)
	if err := apiserver.Run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}
```

A deployment's operators reach it with whatever credential its own plugin accepts. paddock has no command that works on credentials: it stores none.

---

## 5. Routes

### 5.1 Routes under a project

A route that creates or lists something of a project names the project in its path. The project is then visible in every log line, in the idempotency key's scope (264 §5.3) and in the plugin's request, and an identity that reaches several projects needs no default.

| Operation                      | Method and path                                                    |
| ------------------------------ | ------------------------------------------------------------------ |
| Create an agent                | `POST /projects/{projectId}/agents`                                |
| List the project's agents      | `GET /projects/{projectId}/agents`                                 |
| Create a template version      | `POST /projects/{projectId}/templates/{name}/versions`             |
| List templates, get a template | `GET /projects/{projectId}/templates`, `…/templates/{name}`        |
| Delete a template              | `DELETE /projects/{projectId}/templates/{name}`                    |
| List versions, get a version   | `GET /projects/{projectId}/templates/{name}/versions[/{version}]`  |
| Delete a version               | `DELETE /projects/{projectId}/templates/{name}/versions/{version}` |
| The model catalog              | `GET /projects/{projectId}/models`                                 |
| The model providers            | `/projects/{projectId}/model-providers…` (264 §3.2)                |
| The sandbox provider instances | `/projects/{projectId}/sandbox-providers…` (395 §3.5)              |
| List the project's sessions    | `GET /projects/{projectId}/sessions?agent=`                        |
| Read the project's usage       | `GET /projects/{projectId}/usage` (529 §6.4)                       |
| Create a client token          | `POST /projects/{projectId}/tokens`                                |

Requests, responses and the rest of each route are those of 264 §3.1, §3.2, §3.3, §3.9 and §4.4, and of 395 §3.5 for the sandbox provider instances. An identity that reaches several projects names one on every such request; there is no default project on the server.

Routes under an agent or a session, `/agents/{agentId}/…` and `/sessions/{sessionId}/…`, need no project in the path: the agent's project is known from the agent. The list and watch of one agent's sessions are agent routes. A project session list names the project even when filtered to one agent.

### 5.2 Client tokens

A browser or a phone app must not hold a deployment credential, so the deployment's backend mints a client token for it with `POST /projects/{projectId}/tokens`, through the server SDK's `paddock.project(projectId).tokens.create({agents, author, grants, ttlSeconds?})` or `({session, author, grants, ttlSeconds?})`. The token covers, with `agents`, those agents of the project, 1 to 100, or, with `session`, that one session, whose agent paddock finds; the request gives exactly one of them. A token never covers the whole project: the client serves an app's end users, and the project's own data, its session list across agents, its model catalog and its usage, is read by the deployment's backend with its deployment credential. Its `author`, `{id, name?}`, is the person the token's writes are recorded with, as a `user` actor (264 §2.5); the create itself takes no `Paddock-Author` header, which is `400 invalid_request` there (264 §3.9); a request with a client token that also carries a `Paddock-Author` header is `400 invalid_request`. The format, lifetime and checks of a token, and what each grant allows, are 264 §3.9 and 265 §5.7. paddock signs and checks client tokens itself; the plugin decides only whether the minting identity may mint them (section 3.4). A client token reaches none of the routes of sections 5.1 and 5.3, nor token creation: those are `403 forbidden` to it. It reads an agent's sessions and model catalog through the agent's own routes, `GET /agents/{agentId}/sessions`, `GET /agents/{agentId}/sessions/watch` and `GET /agents/{agentId}/models` (264 §3.2, §3.3).

### 5.3 Projects

| Operation                    | Method and path                | Request  | Response        | Action            |
| ---------------------------- | ------------------------------ | -------- | --------------- | ----------------- |
| Create a project             | `POST /projects`               | `{name}` | `Project`       | `projects.create` |
| List the identity's projects | `GET /projects`                | —        | `ProjectPage`   | none              |
| Get a project                | `GET /projects/{projectId}`    | —        | `Project`       | none              |
| Rename a project             | `PATCH /projects/{projectId}`  | `{name}` | `Project`       | `projects.update` |
| Delete an empty project      | `DELETE /projects/{projectId}` | —        | 204             | `projects.delete` |

- `Project` is `{id, name, createdAt, updatedAt}`. A name is 1 to 200 characters; another length is `400 invalid_request` with `details.field` `name`. A rename changes only the name. `GET /projects` lists the projects that exist among the plugin's `Projects` for the calling identity, newest first; with the default plugin, that is every project. A delete succeeds only on an empty project (section 2).
- **Receipts.** Creating, renaming and deleting a project store a receipt (264 §5.3): a retry with the same `Idempotency-Key` within 24 hours gets the same answer.
- Only a deployment credential reaches these routes; a client token is `403 forbidden` there.

paddock has no routes for credentials, identities, users, organizations or members (section 1.1).

---

## 6. SDKs and CLI

### 6.1 SDKs

A server SDK is given the deployment credential, an opaque string it sends as `Authorization: Bearer <credential>` on every request, and calls every route of section 5 and 264 §3 that takes one. No SDK has calls for credentials or identities.

- **The project is a handle.** A server SDK takes no project option. The routes of section 5.1 are reached through a project handle, `paddock.project(projectId)`, which sends no request by itself; calls under an agent or a session are reached through `paddock.agent(agentId)` and `paddock.session(sessionId)` and take no project (264 §8.2).
- **`paddock.projects`** has `create`, `list`, `get`, `update` and `delete`, over the routes of section 5.3. `update` is the rename, `PATCH /projects/{projectId}` with the name only; there is no other rename call. `list` returns `GET /projects`, for a client that lets a person choose.
- **Client tokens** are minted through the project handle, `paddock.project(projectId).tokens.create(…)` (section 5.2). A client SDK is given a callback that returns client tokens, never a deployment credential (264 §8.3).

### 6.2 CLI

- **The credential.** The client credentials file (264 §9.4) holds the base URL, the deployment credential and a default project. `PADDOCK_CREDENTIAL` overrides the file's credential. The CLI sends it as it is and knows nothing of its format.
- **The default project.** An identity carries no project, so the default project is the CLI's own choice. A command of section 5.1 uses the first of `--project`, `PADDOCK_PROJECT` and the default; with none, it fails with a message that names `paddock projects use` and `--project`. Commands under an agent or a session take no project.
- **`paddock projects list`** prints `GET /projects`, marking the default. **`paddock projects use <projectId>`** sets the default, after checking that the list holds it. **`paddock projects get|create|rename|delete`** call the other project routes.
- **`paddock auth login --url <login-url>`** runs the device flow against the login URL a deployment serves, given with `--url` or `PADDOCK_LOGIN_URL` and required: the CLI knows no deployment's URL. The flow is a generic contract that returns `{credential, baseUrl}` (264 §9.4), and the CLI saves both: the credential, which reaches whatever that deployment's plugin allows, and the API base URL it is used against. The login URL is the only URL the person gives. A deployment with no login URL, such as one that runs the default plugin, gives the CLI its credential in `PADDOCK_CREDENTIAL` and its base URL in `PADDOCK_BASE_URL`. The CLI checks a new login's credential with `GET /projects`: when that lists exactly one project, it becomes the default; otherwise the CLI prints the list and leaves the default unset until `paddock projects use`.
- **The local server.** `paddock server start` saves the deployment secret and the local project in the server credentials, so `--local` commands need neither a credential nor `--project`.
- The CLI has no commands for credentials or identities.

---

## 7. Testing

- **The default plugin.** The deployment secret authenticates as `{ID: "deployment", Name: "deployment"}`; any other credential, one character off, empty, or a value of another deployment, is `401 unauthenticated` with no `reason`. Every action of section 3.4, in any project and with any author, is allowed; an unknown action is denied; `Projects` is every project (`All: true`). `paddock-api` refuses to start without `keys.deployment_secret` or with one shorter than 32 characters.
- **Which credentials reach the plugin.** A recording plugin sees every credential that does not begin with `pdk_at_`, as it was sent, and none that does; a client token is checked by paddock alone; a request with no credential is `401` and calls no plugin.
- **Every route asks its action.** A recording plugin sees, for each public route of the api and the gateway called with a deployment credential, one `Authenticate` and then exactly the action of section 3.4 with the right identity, project and agent; a test fails when a route other than `GET /projects` and `GET /projects/{projectId}` has no action. Those two call `Projects` and no `Allow`. `POST /projects` passes the id of the project it then creates, and a replay of its receipt passes the receipt's id. Token creation asks `agents.read` and each grant's action on the agent, and a token is refused when one is denied. A request with a client token and a request to an inbox address call no plugin.
- **Nothing is cached.** A recording plugin that refuses a credential, or stops allowing an action, after it accepted it, sees the next request refused with `401` or `403`; a watch opened before the change keeps running, and its reconnect is refused.
- **Actions paddock asks itself.** A recording plugin sees `models.use` before every model request, through the model endpoint of a hosted deployment and of `paddock server`, for a deployment's provider and a project's alike, with an empty identity, the agent and its project, and exactly the keys `provider`, `scope`, `model` and `mode`; a plugin that denies one provider refuses that provider's requests with `403` and its reason, and the other providers' pass; a plugin that changes its answer has it followed by the next model request; a plugin error or an unreachable api allows and is logged. It sees `sandboxes.run` before every create and wake, with exactly the keys `provider`, `scope`, `vcpus` and `memoryGiB`; a denial starts and wakes nothing, appends `agent.sandbox.failed` with reason `refused` and the plugin's reason, and fails a file operation, an exec or a PTY with `403 forbidden(sandbox_refused)` and the reason; an awake sandbox is not asked about, keeps running, and its exec, files and session reads keep working; a plugin error allows. The default plugin allows both.
- **Plugin errors deny.** An error from `Authenticate`, `Allow` or `Projects`, and an identity with an empty or oversized `ID` or an oversized `Name`, are `503` with reason `authorization` from the api and the gateway alike, and nothing is written.
- **The actor and the author.** A write with a deployment credential records `{kind: "service", id, name}` of the identity, through the api and through the gateway, or the `user` actor its `Paddock-Author` header names. A recording plugin sees that author's id in `Request.Author` of every `Allow` of the write, through the api and the gateway, and `""` when it names none; a plugin that denies the author refuses the write with `403` and nothing is written.
- **Scope is the plugin's.** Under a recording plugin that allows one identity one project, the identity's requests in that project succeed and its requests in another are `403`, and `GET /projects` lists that project only.
- **Denials.** A denied route under a project, or a denied project route, is `403` whether what it names exists or not; a denied route under an agent or a session is `404` when `agents.read` is denied too, and `403` otherwise, from the api and from the gateway alike.
- **Projects.** Create, rename and delete replay their receipt on a retry with the same `Idempotency-Key`; a name of 0 or 201 characters is `400`; a get outside `Projects(identity)` is `403`, inside it but missing `404`; `GET /projects` leaves out an id of `Projects(identity)` that no project has. A delete is `409 conflict(project_not_empty)` while the project holds an agent that is not deleted, a template, a model provider or a sandbox provider instance, with each kind in `details.contents`, and succeeds once each is deleted. A create racing a delete either makes the delete `409` or fails with `404`. A deleted agent's sandbox still on an instance leaves the project's delete `409 conflict(project_not_empty)` with `sandboxProviders` in `details.contents` until the instance is deleted, which succeeds. An allowed `GET`, `PATCH` or `DELETE` of a missing project is `404`. A client token on `POST`, `GET`, `PATCH` and `DELETE /projects…` and on `POST /projects/{projectId}/tokens` is `403 forbidden` and calls no plugin.
- **Template deletes.** `DELETE /projects/{projectId}/templates/{name}` and `…/versions/{version}` ask `templates.write`, and are `403` when only `templates.read` is allowed.
- **No credential surface.** The api serves no route for credentials or identities and its schema stores no credential; no SDK call and no CLI command works on credentials.
- **A hosted-style plugin.** Under a test plugin that authenticates two credentials of its own, scopes the first to an organization's projects and records the id of each project create it allows as the organization's, and scopes the second to one project: the first identity's `POST /projects` succeeds and the new project is in its `GET /projects` at once; the second's `POST /projects` is `403`; once the plugin revokes the first credential, its next request is `401`; once the first identity deletes a project, its `GET /projects` no longer lists it, though `Projects` still names it.
- **The public package.** A module outside the repository builds a `main` on `apiserver` with a plugin of its own, runs it against the in-process gateway and runtime, and sees its plugin's answers on the api's routes and the gateway's.
- **The local server.** The first `paddock server start` generates a secret, prints it and writes it to the server credentials; a second start reuses it; `--local` commands and a server SDK given it reach the local project.
- **SDKs and CLI.** The project handle sends nothing until a call. A project delete whose first attempt gets no answer is sent again with the same `Idempotency-Key` and resolves as success; a `404` on a first attempt is an error. The CLI's project order, option, environment and credentials file; `PADDOCK_CREDENTIAL` over the file; a login that requires `--url` or `PADDOCK_LOGIN_URL`, saves the base URL the deployment returns, and checks the credential with `GET /projects` against it; `projects use` refusing a project the identity does not reach; a login whose credential reaches one project sets it as the default, and one that reaches several sets none.
