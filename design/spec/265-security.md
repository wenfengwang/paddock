# paddock security (265)

## Contents

1. Purpose and scope
2. Threat model
3. Principles
4. Agent secrets
5. Signed tokens
6. Credentials of clients
7. The agent is root in its sandbox
8. The local server
9. Inbox payloads and permission rules
10. The outbound network
11. Testing

Appendix A. What the other documents leave to this one

---

## 1. Purpose and scope

### 1.1 What this document covers

paddock runs each agent in its own sandbox. Inside the sandbox, the daemon `paddockd` drives the agent's harnesses (Claude Code, Codex, Pi or Native), and each harness runs the commands its model chooses. Outside the sandbox, three services keep the agent's log and serve clients: the **api**, the **gateway** and the **runtime**. The runtime creates each sandbox on a **provider**: E2B, InstaBox, a machine reached over SSH, or the developer's own machine under `paddock server` ([395-sandbox.md](395-sandbox.md), "395" below).

Several kinds of credential meet in this system:

- an agent's **secrets**, such as a token for a Git host, which the agent needs for its work;
- paddock's **own credentials**, with which the daemon reaches the gateway, the runtime and the model endpoint, and the runtime reaches the sandbox;
- the **deployment credentials and client tokens** that clients hold.

This document says where each credential lives, who can read it, and what each party can reach. It covers:

- the threat model (section 2) and the principles that follow from it (section 3);
- how an agent's secrets reach the sandbox, and how a host-bound secret's value is kept out of it where the provider can (section 4);
- the signed tokens: paddock's own credentials for the sandbox and the client tokens clients hold (section 5);
- the other credentials clients hold (section 6);
- what the agent can do inside its own sandbox, and how paddock stays robust against it (section 7);
- the local server (section 8);
- inbox payloads and permission rules (section 9);
- the outbound network (section 10).

Six documents divide the design:

| Document                 | Owns                                                                                                                                                               |
| ------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| 261, the core model      | Semantics and contracts: messages, turns, threads, tasks, lifecycle, configuration, human in the loop, the events, the facts on resources                          |
| 262, adapters and daemon | The mechanism inside the sandbox: the adapters, the harness processes, the daemon, `paddockd sandbox`                                                              |
| 263, server and protocol | The daemon–gateway protocol, the three services and their tables, the log's storage, the sandbox lifecycle, the inbox                                              |
| 264, API and SDKs        | What clients see: the public API, its types and their single source, the HTTP form of the log, idempotency, the answer API, the sandbox primitives' API, SDKs, CLI |
| 265, this document       | Token formats, signing keys, isolation, how secrets reach the harness, and which values of a harness's environment a client may see                                |
| 395, sandbox providers   | Provider instances, the provider interface, how each provider delivers paddock's credentials and the agent's secrets                                               |

"261", "262", "263" and "264" below refer to [261-core-model.md](261-core-model.md), [262-adapters-and-daemon.md](262-adapters-and-daemon.md), [263-server-and-protocol.md](263-server-and-protocol.md) and [264-api-and-sdk.md](264-api-and-sdk.md).

### 1.2 Terms

| Term                  | Meaning                                                                                                                                                                                                                                                                                                                                                                                                                           |
| --------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Sandbox               | The machine an agent runs on. On E2B and InstaBox it is a virtual machine (VM); on SSH, a machine a project provides for the agent. On the local runtime it is a directory and a set of processes on the developer's machine                                                                                                                                                                                                      |
| Sandbox user          | `user`, the account the harnesses and every command they run use inside the sandbox                                                                                                                                                                                                                                                                                                                                               |
| Machine provider      | E2B, InstaBox or SSH: a provider whose sandbox is a machine of its own                                                                                                                                                                                                                                                                                                                                                            |
| File provider         | InstaBox, SSH or the local runtime: a provider that injects none of paddock's credentials and host-bound secrets, and hands every value into the sandbox (395 §5.2)                                                                                                                                                                                                                                                               |
| Injected              | Said of a credential or a bound header that the provider adds to the sandbox's requests outside the sandbox, so its value never enters the sandbox. E2B injects every one, a file provider none (395 §5.2)                                                                                                                                                                                                                        |
| Local runtime         | The provider of `paddock server`, which runs agents as processes of the developer's own user                                                                                                                                                                                                                                                                                                                                      |
| Egress rule           | A rule the provider applies outside the VM to the HTTPS requests the sandbox sends to one host. It sets request headers. E2B calls these network rules                                                                                                                                                                                                                                                                            |
| Plain secret          | A secret its agent binds to no host. On every provider the sandbox has a variable of its name holding its real value                                                                                                                                                                                                                                                                                                              |
| Host-bound secret     | A secret its agent binds to hosts. Where its header is injected, the provider adds its value to the requests for those hosts, and the value never enters the sandbox; where it is not, its variable holds the value                                                                                                                                                                                                               |
| Placeholder           | Fixed text standing for one secret, which holds nothing of its value. A `${secrets.X}` reference in config resolves to it, and a host-bound secret's variable holds it when every one of its headers is injected, as on E2B                                                                                                                                                                                                       |
| Machine identity      | The credentials with which paddock's own processes in the sandbox prove which agent they belong to. On E2B they too are injected; on a file provider they are in files that only root can read, which the agent can read where it can become root and on the local runtime                                                                                                                                                        |
| Deployment credential | The credential an app's backend or the CLI sends: a string the deployment's auth plugin accepts and maps to an identity. paddock stores none and imposes no format beyond not beginning with `pdk_`. It carries no project: each request names its project, and the plugin decides which projects the identity reaches and what it may do there ([371-projects-and-auth-plugin.md](371-projects-and-auth-plugin.md), "371" below) |
| Client token          | A short-lived credential for one agent, or for one session of it, with its grants, held by a browser, an app or a watcher. An app's backend mints it with the deployment credential (264 §3.9)                                                                                                                                                                                                                                    |

---

## 2. Threat model

### 2.1 Who can reach what

Four kinds of party can act on an agent without being the owner's trusted backend. Each row says what the party can do and what bounds it.

| Party                                 | What it can do                                                                                                                                                                                                                                                                                                                                                                                                      | What bounds it                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| ------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A prompt-injected agent               | Text the agent reads, such as a web page, an issue or a file, can steer its model. The model runs commands in the sandbox, and those commands can become root (section 7). They can read every file and environment variable in the sandbox and reach any host (section 10). They can commit a change to the agent's own directory, which every session of the agent then runs with, until it is reverted (351 §17) | On a machine provider, the machine. On E2B no paddock credential and no host-bound secret's value is in the sandbox (sections 4 and 5), so there is none of them to copy out. On every provider the agent can read its plain secrets' values, which its developer chose to put in the sandbox (section 4.2). On a file provider it can also read its host-bound secrets' values, and paddock's own credentials where it can become root, each of which expires (sections 4.5 and 5.6). The agent can still use what the sandbox can use: a host-bound secret, on its bound hosts. Each of its commits is in the history with the session that made it, and an agent whose developer turned self-changes off makes none (351 §3.5) |
| A token holder                        | A browser, an app or a watcher with a client token reads the agent, its sessions and their views, but never the raw log. With grants it sends messages, creates and changes sessions, uses files, and runs commands and terminals in the sandbox (264 §3.9)                                                                                                                                                         | The token's scope, grants and expiry (section 5.7). On E2B no command in the sandbox can print a host-bound secret's value or a paddock credential, and the files and commands its grants reach hold neither. A plain secret's value is in the sandbox on every provider, and a command that prints it puts it in the session's view. On a file provider its grants reach what the agent can read (section 4.5)                                                                                                                                                                                                                                                                                                                   |
| A web page on the developer's machine | A page open in the developer's browser can send requests to the local server on `127.0.0.1`                                                                                                                                                                                                                                                                                                                         | The local server requires a credential on every request, and a browser never attaches one by itself (section 8)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| An inbound webhook                    | Anyone who knows an inbox entry's address can post to it. The entry's function decides what comes of the request, and what it passes on reaches the agent as text                                                                                                                                                                                                                                                   | The address holds 128 random bits and is in no log. The function checks a signature where the sender has one, with the request before it unchanged (351 §5.1); one that checks nothing relies on the address alone. The limits of 351 §16 bound how much a sender can send. The request's headers and body stay out of the log and the API (section 9.1)                                                                                                                                                                                                                                                                                                                                                                          |

### 2.2 Machines and local

On a machine provider, each sandbox is a machine of its own: a VM on E2B and InstaBox, a machine a project provides for one agent on SSH. The machine is the security boundary. What runs inside can reach paddock's services only as its own agent, and cannot reach other agents' sandboxes or the host. The services' internal APIs, which ask for no credential, are out of its reach (263 §2.3). Inside the VM, nothing is protected from the agent (section 7).

On the local runtime there is no VM. The agent's harness and every command it runs are processes of the developer's own user on the developer's machine. They can read what the developer can read and use what the developer is logged in to (section 8.3). The local runtime is not a security boundary.

### 2.3 Preventing theft, not misuse

A credential the agent can use is a credential a prompt-injected agent can misuse. When a secret is bound to a host, any process in the sandbox that sends a request to that host gets the secret's authority for that request. paddock does not try to tell a good request from a bad one.

On E2B, paddock guarantees that a host-bound secret's value itself never enters the sandbox. It cannot be copied out and used from elsewhere, later, or by someone else. Its use ends when the binding or the sandbox ends. Where a header is not injected, as on a file provider, the value is in the sandbox, and a prompt-injected agent can copy it out (section 4.5).

Actions whose misuse matters, such as paying, publishing or deleting, belong behind an API of the application. The agent's credential for that API lets it ask and no more. The application's backend checks the request, refuses it or asks a person, and acts with a credential that is in no sandbox (261 §8.1).

---

## 3. Principles

1. **Keep real credentials out of the sandbox where the provider can.** Everything in the sandbox can be read by the agent (section 7), so whatever must be kept from the agent is kept outside it. On E2B, neither a host-bound secret's value nor paddock's own credentials are in the sandbox's files, environment or memory. A plain secret is a value its developer chose to put in the sandbox, and it is there on every provider (section 4.2).
2. **Use the provider's mechanism; build no egress proxy.** Adding a credential to a request outside the VM needs something on the path between the VM and the internet. Where the provider owns that path, paddock uses its egress rules, and runs no egress proxy of its own.
3. **The meaning is the framework's, the delivery the provider's.** An agent binds its secrets the same way whichever provider runs it. The provider injects each header or hands its value into the sandbox, and the daemon does the rest from the same data on every provider (395 §5). Nothing is refused because of the provider. Where a value is not injected, the agent can read it, and the docs state this for each provider (section 4.5).
4. **One audience and a short life for each credential.** Each credential paddock issues is accepted by one kind of service, and each expires. A credential that leaks reaches one service for a bounded time.
5. **Defer what can be added later.** What can be added later without conflicting with this design is left out: path and method matchers on bound hosts, revoking a single client token, and an egress allowlist (261 §1.2).
6. **The local runtime is not a security boundary.** It runs agents as the developer (section 2.2). paddock states plainly what it does not protect there, and adds no partial measures.

---

## 4. Agent secrets

### 4.1 The problem

`paddock.yaml` only names the secrets an agent uses: a list of names, each with an optional description, with no value and no host (264 §9.1). What each secret is belongs to the agent and is set by its developer: its value, and optionally the hosts it is bound to, one shape `{value, hosts?}` for every secret, whether the file names it or not (264 §3.1). Creating an agent from a template takes a value for every name the template's version lists, so that an agent does not start without a secret its files count on; a create that misses one is `400 invalid_request` with `details.field` `secrets` and the missing names in `details.missing`. After that a name may be listed without a value: a commit that lists one is accepted, and its output and `status/agent.json` show the agent which names have a value (351 §3.3, §7). Any secret can be replaced or deleted at any time. No route and no command lets the agent set a value: a secret it makes itself is a file it keeps outside its directory (351 §2.5).

Values are sealed at rest by the api, and no route returns a value, whether or not it is bound to hosts. A set or a delete reaches an awake sandbox at once, and a sleeping one at its next wake (section 4.2).

The agent's own work inside the sandbox needs some of these values: a token git uses to push, or an API key a command-line tool sends. A value placed in the sandbox can be read by the agent. A command that prints it puts it into the session's events. A harness config file that holds it keeps it after the session ends. A prompt-injected agent can send it to any host.

### 4.2 Plain and host-bound secrets

Each secret reaches the sandbox in one of two forms, and which one is the developer's choice, made per secret with its `hosts`:

- **A plain secret**, without `hosts`, is an environment variable. On every provider the sandbox has a variable of the secret's name holding the real value. The agent, the harness and every command in the sandbox can read it, and a command that prints it puts it in the session's events. paddock gives it no protection beyond that of a variable the app writes itself. It is the simplest to use: any program reads it directly.
- **A host-bound secret**, with `hosts`, is bound to those hosts: the agent names, for the secret, the hosts it is for and the header it goes in. On a provider that injects headers, as E2B does, its real value never enters the sandbox.

The docs state this trade-off and recommend binding a secret to its hosts wherever possible. What follows is about host-bound secrets, up to the rules every secret follows.

The binding is the whole meaning of a host-bound secret, the same on every provider, and the runtime hands it whole, with the value and the header values built from it, to the provider (395 §5.1). For each bound header the provider does one of two things (395 §5.2):

- it **injects** the header: it adds the header with the real value to every HTTPS request the sandbox sends to the host, outside the sandbox, which never receives the value. E2B injects every header (section 4.3);
- or it hands the value into the sandbox, where the daemon sets the secret's variable to it and does the rest that section 4.5 says. InstaBox, SSH and the local runtime inject none.

A provider may inject some headers and hand in the rest. The daemon learns which from the sandbox's `secrets.json`, never from which provider runs it.

```ts
await paddock.agent(agentId).secrets.set("DEPLOY_TOKEN", {
  value: deployToken,
  hosts: [
    { host: "api.example.com" }, // Authorization: Bearer <value>
    { host: "git.example.com", auth: "basic", username: "x-access-token" }, // Authorization: Basic base64(x-access-token:<value>)
    { host: "metrics.example.com", header: "X-Api-Key" }, // X-Api-Key: <value>
  ],
});
```

Each entry of `hosts` names one host and how the header is built:

| Field      | Meaning                                                                                                     |
| ---------- | ----------------------------------------------------------------------------------------------------------- |
| `host`     | The host name the header is added for                                                                       |
| `header`   | The header's name. Default `Authorization`                                                                  |
| `auth`     | How the value is written: `bearer`, `basic` or `raw`. Default `bearer` for `Authorization`, `raw` otherwise |
| `username` | The user name of a `basic` header. Required with `basic`                                                    |

| `auth`   | Header value                       |
| -------- | ---------------------------------- |
| `bearer` | `Bearer <value>`                   |
| `basic`  | `Basic <base64 of username:value>` |
| `raw`    | `<value>`, unchanged               |

git over HTTPS uses a `basic` header. Where it is injected, the provider replaces whatever git sent under that name; where it is not, the daemon's git credential helper gives git the user name and the value for the host (section 4.5).

The rules of a secret:

- **`hosts` is left out or not empty.** An empty `hosts` is `400 invalid_request` with `details.field` `hosts`, so "not bound" has one spelling. Setting a secret again replaces its value and its `hosts` as a whole: a set without `hosts` makes a host-bound secret plain again.
- **Every secret is a variable in the sandbox.** A plain secret's variable holds its real value on every provider. A host-bound secret's variable holds its placeholder where every one of its headers is injected, and its real value where one is not (section 4.5).
- **Binding is by host only.** Every request to a bound host gets the header, whatever its path or method.
- **MCP entries may reference any secret.** A `${secrets.X}` reference in an MCP server entry's `url`, `headers`, `args` or `env` resolves in config to X's placeholder, never its value. Before the harness opens, the daemon puts the value from `secrets.json` in the placeholder's place (395 §5.3): the real value when X is plain or one of its headers is not injected, and else the placeholder itself, which the injected header replaces on the way out when the MCP server's request goes to a bound host.
- **Values are set through the agent.** At its create, and through the agent's secret routes (264 §3.1). A value is 1 byte to 16 KiB of UTF-8 without NUL.
- **Every secret reaches the sandbox the same way.** The runtime reads all of the agent's secrets and hands them, plain and host-bound, with paddock's own credentials, to the provider as one set (395 §4.5). A plain secret has no header to inject, so on every provider, E2B included, its real value is handed in: it is in `secrets.json` with no hosts, and the daemon sets its variable from there (395 §5.3). Only root can read that file, so an exec and a terminal get their variables from the daemon, through the sandbox service (262 §6.9). The set is handed over at every wake and whenever a set or a delete changes any of the agent's secrets while the sandbox is awake, so a change reaches an awake sandbox at once and a sleeping one at its next wake.

**The placeholder.** The harness, the setup script, the functions of the agent's inbox and every command see each secret as an environment variable named after the secret. When every header of a host-bound secret is injected, as on E2B, its value is a placeholder. A program that refuses to start without a key then starts, and whatever it sends in the bound header is replaced on the way out. The agent reads in `status/agent.json` which of its secrets are bound, and to which hosts (351 §7).

### 4.3 On E2B

E2B applies network rules to the HTTPS requests a sandbox sends. A rule names a host and the headers to set. E2B's egress proxy, outside the VM, terminates TLS for that host with its own certificate authority (CA), sets the headers and forwards the request. A header the sandbox set under the same name is replaced, not duplicated. Hosts without a rule are not touched, and plain HTTP gets nothing.

**Literal values in each sandbox's own rules.** E2B can take a rule's value in two ways: from an E2B Secret object, stored per E2B project and named in the rule, or written literally into the sandbox's own rule. paddock writes literals.

- E2B Secrets belong to the whole E2B project, and E2B caps how many a project holds. One project serves every agent of an instance, each with its own values, so that cap would limit them. Literals in each sandbox's rules have no project-wide cap.
- Code inside the sandbox cannot read a rule or its literal value. Rules live in E2B's control plane and egress proxy, not in the VM.
- Only a holder of the E2B API key can read a literal back, through E2B's API. The runtime holds that key, and with it can already run any command in any sandbox.

**paddock builds the header values.** E2B's rules hold plain text and offer no functions, such as base64. paddock computes each header's full value itself, `Bearer ` and the base64 of a `basic` header included, and writes the result into the rule. E2B injects every credential and every bound header, and marks each so in `secrets.json` (395 §5.3).

**When the rules are written.** E2B changes a sandbox's rules only while the sandbox runs, and each change replaces the whole rule set. So the provider writes the full set, paddock's own credentials (section 5.5) and the agent's host-bound secrets together, each time the runtime gives it that set (395 §4.5):

- at every wake, after the sandbox resumes and before the supervisor starts (step 4 of 263 §6.2);
- at every renewal of paddock's credentials while the sandbox is awake (section 5.5);
- whenever, while the sandbox is awake, a set or a delete changes any of the agent's secrets (section 4.2); the rules change only when its host-bound secrets do: a value, the hosts of one, or which secrets are bound.

Rules survive a pause. A secret that changes while the sandbox sleeps takes effect at its next wake. E2B fixes a literal value for each client connection when the connection opens: requests on a connection opened before a change keep the old value, and new connections get the new one.

**Limits.** E2B enforces these per sandbox. They apply to host-bound secrets only; a plain secret has none of them. A host-bound secret that would exceed them is refused with `400` at the agent's create and at a set, whichever provider the agent runs on, because the agent may move to another provider instance later (395 §5.6).

| Limit                 | Value                                                             |
| --------------------- | ----------------------------------------------------------------- |
| Hosts with a rule     | 10, the hosts of paddock's own credentials (section 5.5) included |
| Headers per host      | 20                                                                |
| Length of a header    | 2048 characters, after `Bearer `, `Basic ` and base64 are applied |
| Characters in a value | No CR or LF                                                       |

**The certificate authority.** E2B's egress proxy presents certificates signed by E2B's CA, which E2B installs in the sandbox's system trust store. Programs that use the system store, such as curl, git, Go programs and Python's `ssl` module, trust it. Node.js, Python's `requests` library and `httpx` use bundles of their own. So on E2B the provider adds `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE` and `SSL_CERT_FILE`, each set to the system bundle `/etc/ssl/certs/ca-certificates.crt`, to the daemon's environment (262 §6.1, 395 §7.1). The daemon and the sandbox service load that environment, and the CA variables are among the few the daemon keeps for the processes it starts (262 §6.1), so the harnesses, the setup script, the inbox functions, MCP servers and the commands of exec and PTY all have them. An image's own `ENV` lines do not reach these processes on E2B, because E2B does not apply a Dockerfile's environment to the processes it starts in a sandbox. They are added only when that file exists in the sandbox, because `SSL_CERT_FILE` and `REQUESTS_CA_BUNDLE` pointing at a missing file would break TLS to every host. An image of the agent's own must keep the system bundle at that path, as Debian, Ubuntu and Alpine do; without it, Node.js, `requests` and `httpx` cannot reach a bound host. A program that pins its own certificates cannot reach a bound host.

**Echo.** A bound host that sends a request's headers back in its response hands the real value to the sandbox. Bind only API hosts that do not reflect request headers. The docs say so; paddock does not enforce it.

### 4.4 Command-line tools

Command-line tools in the sandbox fall into three groups:

- **Tools that send a token in a request header**, such as git over HTTPS and most clients of REST APIs, use host-bound secrets. Where the header is injected, their environment holds the placeholder, and the provider puts the real value into the header. Where it is not, their environment holds the value: git gets it for a `basic` header from the daemon's credential helper, and other tools send it from the variable (section 4.5).
- **A tool that the agent or a user logs in to inside the sandbox** stores the credential it receives in the sandbox, where the agent can read it. paddock does not manage or protect logins made inside the sandbox. This does not break principle 1: paddock did not put that credential there.
- **Tools that sign each request or need refreshed OAuth tokens**, such as the command-line tools of cloud platforms, and **protocols other than HTTPS**, such as database connections and SSH, are not covered. Actions that need them belong behind an API of the application (section 2.3).

### 4.5 Values not injected

InstaBox, SSH and the local runtime cannot add a header for one sandbox only. The local runtime and an SSH machine have nothing between the agent and the internet on which paddock could add one. InstaBox's egress injection works on organization-wide secrets: a secret's value and hosts are set once for the whole organization, managing them needs a workspace administrator key, and a machine can only choose secrets by name, so it cannot give one sandbox its own value, and a secret's value differs between agents. So these providers inject nothing, and hand every value into the sandbox; another provider may do so for some headers (395 §5.2).

For a header that is not injected, the daemon does the same on every provider, from the marks in `secrets.json` (395 §5.3):

- the secret's variable holds the real value, in the environment of the harness, the setup script, the inbox functions and every command they run, and its MCP entries hold it too;
- for a `basic` header, the daemon configures a git credential helper that answers the header's `username` and the value for `https://<host>`, so git over HTTPS works as it does where the header is injected;
- for a `bearer` or `raw` header, nothing adds the header: a program sends the value from its variable itself.

The agent can read the value, and a prompt-injected agent can copy it out. A program that does not send the variable itself, other than git, gets no header. These are differences between providers that users see (395 §5.4), and the docs of each provider state them. On the local runtime the agent can read the developer's own credentials as well (section 8.3).

### 4.6 What a client sees of the environment

The `env` of the adapter's facts is the environment that the harness was started with, and for Claude Code the config's variables as it has them now (261 §6.2). Clients read it as `env` in the session's live facts (`live` in the session's snapshot and watch, 264 §3.3). What a client sees of it:

- **Every variable of it is shown**, by name and value.
- **Every secret's value is `null`.** A variable named after one of the agent's secrets keeps its name, and its value is shown as `null`, whether it is plain or host-bound. A plain secret's variable holds the real value on every provider, and a host-bound one's holds the placeholder on E2B and the real value on a file provider; the rule is the same for all of them. `live.env` therefore maps each name to a string or `null`. This only keeps the API from returning a value: programs in the sandbox still read a plain secret's value, and a host-bound one's where its header is not injected.
- **paddock's own credential variables are left out entirely.** These are the variables that carry the harness's model token: `ANTHROPIC_AUTH_TOKEN` for Claude Code, and `PADDOCK_MODEL_TOKEN` for Codex, Pi and Native; and `PADDOCK_TOOL_TOKEN`, which carries the tool server token for Codex and Native (262 §6.11). The model token is the session's token for the daemon's model forwarder (395 §6); a harness never holds the model credential itself. For model requests the adapters pass the token in the process environment, so it is in no settings file and not on a harness's command line. The same session token authenticates the local MCP server (262 §6.11). The adapters leave them out of the facts and refuse a config that sets them. For Native the adapter supplies these variables only to the session worker, excludes both from tool environments (including Bash and stdio MCP), and configures the session header and the two local endpoints. The host sees ordinary model and MCP access settings, not a platform credential scheme. The adapter is responsible for masking known platform tokens, including in searchable history (262 §4.5). This is separate from the daemon's redaction of public facts (sections 4.7 and 4.8).

### 4.7 What a client sees of MCP servers

The harness reports its MCP servers with their whole configuration, and the daemon passes that list on in three places: `session.harness.changed` (261 §9.5.14), `had` of `session.config.applied`, for each MCP server that was not as the config says (261 §9.5.4), and `mcpServers` in the session's live facts (`live` in the session's snapshot and watch, 264 §3.3). A server's `headers` and `env` carry credentials. One is the bearer token of the daemon's tool server, which every adapter puts in the `Authorization` header of the server named `paddock` (262 §6.11). Others are the values the daemon puts in a secret's placeholder's place (section 4.2), and literal values written in an agent's or session's config or in the harness's own configuration files. Anyone who can read a session can read these three places: a deployment credential through the raw events, and a client token through the session's view and its live facts. What a client sees of an MCP server there:

- **Every header and env variable is shown by name, and each value is `[redacted]`.** This holds for every server and every value, whatever its origin, so a client sees which servers and headers are set but no value.
- **In `url`, the userinfo and each query parameter value are `[redacted]`.** The scheme, host, path and query parameter names stay, so a client sees where the server is.
- **`args` and `command` are shown as the harness reports them, with each handed-in secret's value replaced by its placeholder.** They name the program the harness starts. A literal credential written into them by the harness's own configuration is shown, so such a credential belongs in `env` instead.
- **`error` has each handed-in secret's value replaced by its placeholder, and the server's header and env values replaced by `[redacted]`.**
- **What `refused` of `session.config.applied` says hides the same values:** each handed-in secret's value becomes its placeholder, and the tool server's token and every MCP header and env value, as the harness has them or as the config sets them, become `[redacted]`.
- **The harness gets the real values.** The redaction applies only to what the daemon reports. The daemon applies config and compares it with what the harness has using the values themselves.

Config as written is not redacted: the agent's config and a session's own, the files of an agent's directory, the difference a commit made, and the `config` of `session.config.applied` are shown as they were set, so a client can read a config, change it and write it back. A credential therefore belongs in an MCP entry only as a `${secrets.X}` reference (section 4.2). An agent's config shows it as the secret's placeholder, and either can be written back.

### 4.8 What a client sees of errors

The daemon redacts the message of every `session.error.raised` (261 §9.5.13), including retries, failures before the turn can start and attempts that leave input queued. It applies the same rule to failed run text, thread errors, configuration errors, and error fields kept as adapter diagnostics. It also applies it to the error of a version that does not start, wherever that is shown: `agent.commit.start_failed`, `agent.commit.rolled_back`, the agent's notice and the `agent.commit.rolled_back` marker (351 §9). Process failures report the observed exit status or signal when available, and end with the last lines the process wrote to its standard error, at most 2 KiB (262 §3.1), redacted like the rest: often nothing else says why a harness does not start.

Match every nonempty known value, even one byte, longest first in one pass. A handed-in secret becomes its placeholder. The actual model and tool tokens and MCP header and environment values, including the credential part of an authorization header, become `[redacted]`. Keep the values given to this adapter or seen in its native lists and changes, including across reconfiguration and failed queries. Do not rescan replacements. Redact before limiting the text to 4 KiB at a UTF-8 boundary. A short value can hide ordinary text. This is exact matching, not detection of unknown or transformed secrets and not a guarantee about arbitrary program output.

---

## 5. Signed tokens

### 5.1 The problem

Two kinds of party must prove which agent they act for, with a credential that expires.

paddock's own processes in the sandbox are the first:

- the daemon opens its stream to the gateway and makes its calls to it (263 §5.3);
- each harness calls the model endpoint, which holds the real key of the model provider and forwards the call (263 §2.3, `GetSandboxWelcome`).

In the other direction, the runtime calls the sandbox service, `paddockd sandbox`, for files, exec and terminals (263 §6.6), and the sandbox service must know the call comes from the runtime.

If the credentials for these were in the sandbox, the agent could read them (section 7). With them it could act as its own daemon from anywhere, or call the model endpoint at the deployment's expense, for as long as they stay valid.

Browsers and apps are the second. A browser or an app on a phone must not hold the deployment credential, because it reaches whatever the deployment's auth plugin allows its identity, often every project of a tenant. So the app's backend mints a short-lived client token for one agent, or for one session of it, with the grants it decides (264 §3.9).

All of these credentials are signed tokens of one format. Two services issue them, each with its own keys: the api issues client tokens, and the runtime issues the credentials of machine identity. Each token names one audience, and each service that checks tokens accepts only its own audience and only the keys of the one issuer it trusts.

### 5.2 The format

A signed token is `pdk_at_` followed by a JWT signed with Ed25519. The JWT header is `{"alg":"EdDSA","typ":"JWT","kid":"<key id>"}`, where `kid` is the first 8 bytes of the SHA-256 of the signing key's public key, base64url without padding. The claims:

| Claim | Meaning                                                                                              |
| ----- | ---------------------------------------------------------------------------------------------------- |
| `aud` | The token's one audience (section 5.4)                                                               |
| `sub` | The agent, for a credential of machine identity; the project, for a client token                    |
| `prj` | The project of the agent, or of the client token                                                     |
| `agt` | The agents a client token covers, 1 to 100 ids; every client token carries it                        |
| `iat` | When the token was issued                                                                            |
| `exp` | When the token expires                                                                               |
| `jti` | A client token's id                                                                                  |
| `ses` | The session, for a client token narrowed to one session, whose `agt` is that session's agent alone   |
| `aut` | A client token's author, `{id, name}`: the person whose `user` actor its writes are recorded with (264 §2.5) |
| `g`   | A client token's grants, by their names (264 §3.9)                                                   |

`jti`, `agt`, `aut` and `g` are a client token's and appear in no other. A client token without `jti`, `prj`, `agt`, `aut` or `exp` is malformed, and so is one with no agent or more than 100 agents in `agt`, one whose `g` holds an unknown grant, one with `ses` whose `agt` is not exactly one agent, and one with `ses` and `files:read`, `files:write` or `terminal`: no token narrowed to a session can hold one of these (264 §3.9). `g` holds exactly the grants the token was created with; the api applies their hierarchy when it checks a call (section 5.7), so `sessions:manage` alone allows what `sessions:send` allows.

### 5.3 Two issuers and their keys

| Issuer  | Its keys               | It signs                                                         |
| ------- | ---------------------- | ---------------------------------------------------------------- |
| api     | `keys.token`           | Client tokens, audience `api`                                    |
| runtime | `keys.runtime`         | The credentials of machine identity, one for each other audience |

Each issuer holds several keys, newest first: the Ed25519 seed of the newest key, which signs every new token, followed by the public keys of its previous keys. A verifier picks the key by the token's `kid` among the keys of the issuer it trusts. A `kid` of the other issuer's keys is unknown there, so neither issuer can sign a token the other's verifiers accept.

Both lists are keys of the deployment's `paddock-server.yaml`, newest first (675 §3.2). Only the issuer signs with its seed. The services that verify the runtime's credentials, the gateway and the model endpoint, sign nothing: they verify with the runtime's public keys, `keys.runtime_public`, or with the public keys derived from `keys.runtime`. On a cluster their files hold only `keys.runtime_public`, so only the runtime holds the runtime's seeds (675 §2.2, §3.2). The runtime writes its public keys into each sandbox at every wake for `paddockd sandbox`. A public key is not a secret. Every other key of the file is protected with the file as a whole, and the boundary that keeps it is the deployment's, not one service's (675 §8.1).

**Rotation.** To rotate, the operator puts a new seed first and replaces the previous seed with its public key, which the issuer logs when it starts. Tokens signed with an older key stay valid until they expire. Once the longest lifetime of the issuer's tokens has passed, 24 hours for client tokens and for the runtime's credentials, no token signed with the older key can still be valid, and the key is removed.

### 5.4 Audiences and lifetimes

| Audience  | Issuer  | Presented by                                                | Accepted by                  | Lifetime                             |
| --------- | ------- | ----------------------------------------------------------- | ---------------------------- | ------------------------------------ |
| `api`     | api     | A browser, an app or a watcher                              | The public API (section 6.1) | `ttlSeconds`, 60 seconds to 24 hours |
| `gateway` | runtime | The daemon's stream to the gateway and its calls (263 §5.3) | The gateway                  | 1 hour                               |
| `models`  | runtime | The daemon's model forwarder (395 §6)                       | The model endpoint           | 24 hours                             |
| `sandbox` | runtime | The runtime's calls to `paddockd sandbox` (263 §6.6)        | `paddockd sandbox`           | 1 hour                               |

A service accepts a token only when it verifies with one of its issuer's keys, names the service's own audience and has not expired. Each also checks the subject: the public API requires every agent a client token reaches to belong to `prj` and, for a token with `agt`, to be one of them; a token still verifies after one of its agents is deleted, but every route of that agent and its sessions answers it `404`, as it answers a deployment credential; the gateway requires the subject to equal `Hello.agent_id` (263 §5.4); `paddockd sandbox` requires its own agent. The gateway and the model endpoint refuse a credential whose agent is deleted, so a deleted agent's credentials, which may still be on its machine or copied out, reach nothing once the delete is done; the model endpoint answers it `401`.

The model credential lives longer than the others because the model forwarder may keep one connection to the model endpoint open for a long time, and on E2B the value of a connection is fixed when it opens (section 4.3). The runtime still issues it again at every wake and, with the gateway's, every 30 minutes while the sandbox is awake, on every provider (395 §5.5).

### 5.5 Machine identity on E2B: credentials only in egress rules

On E2B the sandbox holds no paddock credential. The runtime issues the gateway and model credentials and writes them into the sandbox's egress rules, beside the agent's host-bound secrets (section 4.3):

| Credential         | Added to every request for |
| ------------------ | -------------------------- |
| Gateway credential | The gateway's host         |
| Model credential   | The model endpoint's host  |

Each goes into the header `Authorization: Bearer <credential>`. E2B replaces the placeholder sent by the daemon, including its model forwarder (395 §6). A rule sets one value per header for its host, so the gateway and the model endpoint each have a host of their own, and no secret may be bound to one of these hosts, on any provider (395 §5.6).

**Issuing.** The runtime issues new credentials at every wake and writes them into the rules, never into the sandbox. A pause and resume breaks the daemon's connection to the gateway, and the connection the daemon opens after the wake carries the new value. While a sandbox stays awake, the runtime issues both again at half the shortest lifetime of section 5.4, 30 minutes, and rewrites the rules as one set. A connection opened earlier keeps the value it opened with (section 4.3). When the gateway refuses the daemon's credential because it expired, the daemon closes its connection and dials a new one, which carries the new value.

**The `sandbox` credential.** Here the runtime is the caller, and its request comes into the sandbox from outside, through E2B's port proxy, so no egress rule applies. For each of its calls to a sandbox, the runtime signs a credential with audience `sandbox`, the agent as subject and its project. The agent, as root, can see that credential arrive, but it is good for no other service. It takes the place of the credential that 263 §6.6 keeps on the sandbox record.

**E2B's own access token.** E2B issues an access token with every sandbox for `envd`, E2B's agent inside the VM, and `envd` refuses every process and file call without it. The runtime keeps that token in memory only. The runtime creates every sandbox with `secure: true`, so that a change of E2B's default cannot leave `envd` open.

**The provider's sandbox id.** The id names a sandbox at E2B, and knowing it gives no access without the access token above. The public API has no use for it, so the message of `agent.sandbox.lost` (261 §9.4.9) does not name it.

### 5.6 Machine identity on file providers

A file provider cannot add a header for one sandbox only (section 4.5). So it hands the gateway and model credentials into the sandbox: the framework's file delivery writes each into a file that only root can read, `/etc/paddock/credentials/<audience>`, and marks it not injected in `secrets.json`, and the daemon reads the file at every call (395 §5.3). They are the credentials of section 5.5 in every other way: one audience each, the lifetimes of section 5.4, issued again at every wake and every 30 minutes while the sandbox is awake, and refused by every service once they expire. The `sandbox` credential is as in section 5.5.

The daemon's model forwarder reads the current model credential at every request (395 §6), so a running harness need not know when the file changes.

Whether the agent can read the files depends on the provider. On InstaBox and SSH the sandbox user has passwordless `sudo` (section 7.1), so the agent can become root and read them. On the local runtime the agent runs as the developer and can read them (section 2.2). A credential copied out reaches one service, as its own agent, until it expires or the agent is deleted (section 5.4). The local server's model endpoint accepts only the model credential.

### 5.7 Client tokens

A client token is minted by the app's backend with the deployment credential, through the server SDK (264 §3.9), and signed by the api. It lives `ttlSeconds`, from 60 seconds to 24 hours, chosen when it is minted. It is checked by its own scope and grants, never by the auth plugin. A token minted before its minting credential was revoked keeps its grants until it expires (371 §3.6).

**Scope.** A token covers a set of the project's agents (`agt`) or one session (`ses`, with its agent in `agt`), never the whole project: the client serves an app's end users, who work with agents and sessions, and the project's own data (its session list across agents, its model catalog, its usage) is read by the app's backend with a deployment credential. A front end holds one client and many tokens: the SDK asks the app's backend for a token per scope it calls, a session or a set of agents, and caches and refreshes each (264 §8.3). paddock has no users of the app, so only the backend can decide whether a person may reach an agent or a session; it decides when it mints the token.

**Grants and their hierarchy.** A token holds a list of grants, which the backend chooses; the SDK never asks for one. Reading within the scope needs no grant: each agent with its sandbox's state, the agent watch, each covered agent's session list and session watch, the session resources, their live facts, their config with the agent's and the session's own part of it, and their views, and each covered agent's model catalog, its project's, which holds no secret. Every other call needs its grant, which applies to every agent the token covers, and a call without it is `403 forbidden`:

| Grant             | Allows                                                                                                                                                       | The identity's action when minted |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------ | --------------------------------- |
| `sessions:send`   | Sends, stops, compacts, and answers and dismissals of questions on a session                                                                                 | `agents.send`                     |
| `sessions:manage` | Everything `sessions:send` allows; creating a session, with or without a first message; changing a session's metadata and its own config; deleting a session | `agents.send`                     |
| `files:read`      | Listing and reading files, and file watches, anywhere in the sandbox. Not on a narrowed token                                                                | `agents.files.read`               |
| `files:write`     | Writing and deleting files, anywhere in the sandbox. Not on a narrowed token                                                                                 | `agents.files.write`              |
| `terminal`        | Terminals and exec, which run the same commands in the sandbox. Not on a narrowed token                                                                      | `agents.sandbox`                  |
| `usage:read`      | Reading usage: each covered agent's (not on a narrowed token) and each covered session's (529 §7)                                                            | `usage.read`                      |

`sessions:manage` includes `sessions:send`: a token that holds it may send, stop, compact and answer without also holding `sessions:send`. Any other grant name is refused at minting. Creating a session needs a token that is not narrowed to a session; a narrowed token's `sessions:manage` changes and deletes its own session but its create is `403`.

**A narrowed token on the agent.** A token narrowed to one session reaches its agent too, and sees there only its own session: `get` returns the agent and the agent watch delivers the agent and its markers, as for any token of the agent, and the agent's session list and session watch return only its own session. Every other session of the agent is outside its scope: reading it is `404`, as for a resource the caller cannot read, and sending to it is `403`. Creating a session, files, exec and terminals are `403` for a narrowed token whatever grants it holds. Minting asks the auth plugin, for the minting identity, for `agents.read` and each grant's action above on each agent the token covers, which for a narrowed token is the session's agent (371 §3.4), so a token never holds more than that identity may do when it is minted. A mint that asks for `files:read`, `files:write` or `terminal` with a `session` is `400 invalid_request` with `details.field` `grants` (264 §3.9). A token reads the agent's config through its session's but writes only the session's own. A token never reaches projects, their session list and watch, model catalog and usage included, nor templates, either kind of provider, secrets, the agent's config routes, its commits, the files of its directory and its inbox (351 §12.1), the agent's deletion, token minting, or the raw events and their stream; a request with it carries no `Paddock-Author` header, and its writes are recorded with its author.

**No revocation of a single token.** A client token is signed and checked by paddock alone, and cannot be revoked on its own. It is valid until it expires, and then `401 unauthenticated(expired)`. To end tokens early, delete the agent, after which every token answers `404` on its routes at once, or remove the signing key, which ends every token signed with it. A token narrowed to a deleted session stays valid until it expires: it still reads that session and its view, and its writes get the errors a deployment credential's writes to a deleted session get. An app keeps its tokens' lifetimes short and lets the SDK refresh them, which bounds how long a change of its own permissions takes to apply. Revoking one token can be added without changing the format, as a list of revoked `jti` values.

---

## 6. Credentials of clients

### 6.1 Which credential a request carries

Every request to the public API carries `Authorization: Bearer <credential>` (264 §2.2). The credential's prefix says what it is, and the api checks it accordingly:

| Prefix    | Credential              | Checked against                                                                                                                      |
| --------- | ----------------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| `pdk_at_` | A client token          | The api's keys, the audience `api`, the token's expiry, and the agent's project; a deleted agent's routes answer `404` (section 5.4) |
| any other | A deployment credential | The auth plugin's `Authenticate` (371 §3.3); one it refuses is `401 unauthenticated` with no `reason`                                |

A `pdk_at_` credential that does not parse is refused as malformed. A credential of machine identity has the prefix `pdk_at_` too; the public API refuses it, because the runtime's keys are not the api's. paddock has no users and no sign-in of its own; a deployment that has them signs its users in itself, and its auth plugin maps the credentials its callers send to identities.

What a deployment credential may do is decided by the deployment's auth plugin, which the api calls on every request with one, caching nothing, and whose answer it enforces; a plugin error refuses the request (371 §3.6). A credential carries no project; each request names its project, or reaches it through an agent or a session. The framework's default plugin accepts one secret per deployment, which may do everything (371 §3.7). A client token is decided by its own scope and grants, never by the plugin (section 5.7). The routes of projects, templates, both kinds of provider, secrets, the agent's config, commits, directory, inbox and deletion, token minting and the raw events refuse a client token with `403 forbidden`; so do the project's model catalog, session list and watch, and usage. A client token reads an agent's model catalog and sessions through the agent's routes.

### 6.2 The deployment credential

An app's backend and the CLI hold a deployment credential. Its format, and how it is issued, rotated and revoked, are the auth plugin's: the api stores no credential and keeps nothing of the plugin's answers, so a credential the plugin stops accepting is refused from the next request (371 §3.6). The default plugin accepts exactly one random secret per deployment: `keys.deployment_secret` of the deployment's file (675 §3.3), which on the local server the starter file generates (section 8.1). Whoever can read that secret has full access to the deployment, as whoever can read `keys.token` does. To rotate it, set a new value and restart the api.

### 6.3 CORS is open on every deployment

The API answers CORS with `Access-Control-Allow-Origin: *` on every deployment, the hosted API, a self-hosted gateway and api, and the local server alike (264 §2.10), so a web app on any origin, such as an app's front end or its development server, can call it. This is safe because every credential is a bearer token in the `Authorization` header. A browser never attaches a bearer by itself, as it does a cookie. A page can call the API only with a credential it was given, and a page that holds one could use it from anywhere anyway. For the same reason the API has no list of allowed origins and no credentials mode.

---

## 7. The agent is root in its sandbox

### 7.1 The situation

On E2B, InstaBox and SSH the sandbox user has passwordless `sudo`, so any command the agent runs can become root. paddock accepts this. The machine serves one agent and is the boundary, and nothing inside it is protected from the agent (section 2.2). Because no real credential is in an E2B sandbox (sections 4 and 5), being root there gains the agent nothing outside its own sandbox. On InstaBox and SSH, root can read paddock's own credentials (section 5.6), each good for one service as this agent until it expires. An SSH machine may run other things; root reaches them too (395 §7.4).

What remains is robustness. A command the agent runs by mistake must not break paddock's processes, and paddock must recover when the agent breaks them on purpose.

### 7.2 Who runs as whom

| Process                                  | Runs as |
| ---------------------------------------- | ------- |
| The supervisor, `paddockd supervise`     | root    |
| The daemon, `paddockd`                   | root    |
| The sandbox service, `paddockd sandbox`  | `user`  |
| The harnesses and every command they run | `user`  |

The runtime starts the supervisor as root (263 §6.2 step 5). The supervisor starts the sandbox service as `user`, and the daemon starts the harnesses as `user`. paddock's directories, `/opt/paddock`, `/var/lib/paddock` and `/etc/paddock`, are owned by root. A command the agent runs as `user`, such as a `pkill paddockd` or an `rm -rf` in the wrong place, can neither kill the daemon or the supervisor nor change their files. Only a deliberate `sudo` can.

### 7.3 The binary check at wake

A root process in the sandbox can replace the `paddockd` binary. At every wake and every reboot, before the supervisor starts, each provider that installs `paddockd` from releases compares the SHA-256 of the installed `paddockd` with the published hash of the release it is installed as, the version in its path `/opt/paddock/bin/<version>/paddockd`, and reinstalls that same release when they differ. If the provider cannot verify or repair that version, the check fails (395 §7).

### 7.4 Recovery from deliberate kills

A root process can kill paddock's processes on purpose. The recovery that exists for crashes covers it:

- a killed daemon or sandbox service is restarted by the supervisor (262 §6.1);
- when the supervisor is killed too, the daemon's link stays down, the gateway's hang detection asks the runtime to reboot the sandbox, and the reboot starts a new supervisor (263 §6.7).

### 7.5 No file-API rule for paddock's directories

The files API and the `files:read` and `files:write` grants cover the whole sandbox (264 §3.9). No rule hides paddock's directories from it, and none is needed:

- on E2B, paddock's directories hold no credential (section 5.5), so reading them reveals nothing secret;
- on InstaBox and SSH, `paddockd sandbox` runs every file operation as `user`, so it cannot change paddock's root-owned files, nor read the credential files, `/etc/paddock/credentials/<audience>` and `/etc/paddock/secrets.json`, which only root can read (section 5.6).

The environment of a process holds the agent's secrets as well. So the files API lists what is under `/proc`, but takes nothing there as a file, whichever path leads to it.

The local runtime is the exception. It has no root and no `user`: the sandbox is a directory on the developer's machine, and `paddockd sandbox`, like the harnesses, runs as the developer. The provider writes the credential files and `secrets.json` into that directory as the developer, and the files API is rooted at the same directory. So an agent-wide token with `files:read` reads there paddock's credentials and the value of every secret, as the agent itself can (sections 4.5 and 5.6). No file-API rule is added for this either. The local runtime is not a security boundary (sections 2.2 and 8.3): a token that reads files of a local agent reaches what that agent reaches.

---

## 8. The local server

### 8.1 Every request needs a credential

The local server, `paddock server`, serves the same API as the hosted one on `127.0.0.1`. Any process on the developer's machine can reach that address. So can any web page open in the developer's browser: a page may send requests to `http://127.0.0.1`. If the server answered requests without a credential, any page the developer visits could send turns to local agents, and those agents run as the developer.

So the local server, like the hosted API, requires a credential on every request: the local server's secret or a client token. There is no access without a credential from loopback. `paddock server start` creates the local project and, on its first start, generates the deployment secret into its starter file (675 §7.1) and prints it. It saves both in the server credentials file (264 §9.4), so the CLI with `--local` sends the secret by itself, and a server SDK is given it as its credential.

Two kinds of path carry a check of their own instead: an inbox entry's address, whose random part stands for one (351 §5.6), and the local model endpoint, which accepts only the model credential (section 5.3).

### 8.2 CORS

The local server answers CORS as every deployment does (section 6.3).

### 8.3 The local runtime's boundary

The local runtime runs every agent as the developer. An agent's harness, and every command it runs, can read what the developer can read and use what the developer is logged in to: the login keychain and the git credential helper that uses it, the SSH agent, and command-line tools the developer is logged in to. Each agent has its own home directory, but a home directory does not isolate any of these.

The local runtime does not isolate processes either. An agent's sandbox is a directory, and its harness and every command it runs are ordinary processes on the developer's machine: they see the machine's file system and the machine's paths, so `pwd` in the workspace prints the path inside the agent's directory on the machine, not `/home/user/workspace`. paddock starts each of them inside the agent's directory, and every absolute path a client names, of a file or of a working directory, is read inside it too (264 §3.6), but nothing keeps a process there: it can read and write anywhere the developer can, other agents' directories included.

The docs of the local server state this, and say: do not run an agent you do not trust on the local runtime.

---

## 9. Inbox requests and permission rules

### 9.1 What is kept of an inbox request

An inbox function gets a request as it was sent, its `Authorization` header included, because it checks the sender's signature or token itself (351 §5.1). A request to an entry can therefore hold credentials of the sender, and it is kept in two places only: in the gateway's queue until the event is done, and in the event's record in the sandbox (351 §7), which any program in the sandbox can read, as it can read the secret the signature is checked with. The log, the API and the message that reaches a session hold neither a header nor a body: `agent.inbox.received` has the event's number and size (261 §9.4.14), and of a request the message holds what the function wrote into it.

### 9.2 Permission modes and rules

The permission modes are `bypass`, `auto` and `workspace` (261 §7). `bypass` removes harness-level approval checks, not the platform's access controls or the operating system's restrictions. Native requires an explicit grant in the merged config. Its adapter cannot fall back to a standalone credential, a previous grant or a default mode (262 §4.5).

When the harness refuses the mode that a session's config names, the session starts no new turn: the turn fails with the harness's reason (261 §7.3). Without this, such a session would run without limits, because the adapters of Claude Code and Codex open every session in `bypass`. A turn that is running, and one that the harness begins by itself, go on in the mode that the harness has. Claude Code can also leave `auto` by itself, when its process starts again after a settings file has turned `auto` off. It is then in its `default` mode without the sandbox, where every permission request is denied, until the daemon next applies the config.

A template's permission rules go to a harness that supports rules as written. Two facts follow:

- **On Codex, an allow rule runs matching commands outside the sandbox.** A command that matches a Codex allow rule runs outside Codex's sandbox, in `workspace` too. So an allow rule lifts the `workspace` bound for the commands it matches.
- **Rules are the developer's responsibility.** paddock neither rewrites nor drops them. It refuses a set of rules when the harness cannot read one of them, or when a Codex rule would not do what its list says (262 §4.2, §4.3), and the session then starts no turn (261 §7.3).

The permission-modes guide states both. An agent whose self-changes are on can change its own mode and rules with a commit: for it they are a default, not a limit (351 §17).

---

## 10. The outbound network

A sandbox can reach any host on the internet, in every permission mode. There is no egress allowlist. E2B's rules that add credentials do not limit where the sandbox connects.

A prompt-injected agent can therefore send data it can read to any host. On E2B it cannot send a real credential, because none is in the sandbox (sections 4 and 5). On a file provider it can send its host-bound secrets' values (section 4.5). Sensitive actions belong behind an API of the application (section 2.3).

---

## 11. Testing

- **Host-bound secrets on E2B.** Against a real E2B sandbox, with a dummy value bound to a test host that reports the headers it receives: the value arrives from curl, git, Node.js and Python with the bundle that `REQUESTS_CA_BUNDLE` names; the value is found in none of the sandbox's files, environment variables or process command lines; a header the sandbox sets under the bound name is replaced; a host without a rule gets nothing; a value changed while the sandbox is awake reaches the next new connection; the rules are written again after a pause and a wake.
- **Limits and refusals.** A host-bound secret past each limit of section 4.3 is refused at the create and the set, and a plain secret is never checked against them; a secret bound to a host of paddock's own credentials is refused; both are refused whichever provider the agent runs on; an empty `hosts` is `400`.
- **Plain secrets.** A secret without `hosts` is a variable with the real value on every provider; an MCP entry that references it gets the real value, and one that references a bound secret on E2B gets the placeholder; a plain secret set or deleted while the sandbox is awake changes its variable for the next harness and command without a wake; a set without `hosts` of a bound secret makes its variable hold the real value and, on E2B, removes its rules.
- **Listed names.** Creating an agent from a template without a value for a name its version lists is `400` with `details.missing`; a commit that lists a name without a value is accepted; a secret is deleted whether or not its name is listed; no route returns a value.
- **Error text.** A `session.error.raised` whose text holds a handed-in secret's value, the tool server's token and an MCP header value of the session shows the secret's placeholder and `[redacted]` for the others, and keeps the rest of the text, control characters included (section 4.8). A harness that prints a secret and exits at start leaves it neither in the error of `agent.commit.start_failed` nor in the notice.
- **Signed tokens.** The public API, the gateway, the model endpoint and `paddockd sandbox` each refuse a token that has expired, names another audience, or is signed by an unknown key, the other issuer's keys included. The gateway and the model endpoint refuse a deleted agent's credential. The model credential lives 24 hours and the gateway and sandbox credentials an hour.
- **Machine identity.** A daemon whose credential expired while it was awake reconnects with the new value. An E2B sandbox holds no paddock credential after a wake. On InstaBox and SSH the credential files are readable by root only, and every service refuses a credential without an expiry.
- **Client tokens.** A token verifies after a new key is added in front; a token with an unknown `kid` is refused; a token of a deleted agent still verifies and gets `404` on every route of the agent and its sessions; a token narrowed to a session with `files:read`, `files:write` or `terminal` in `g`, and any token with an unknown grant, is malformed; a token with `sessions:manage` alone may send, stop, compact and answer; a narrowed token's create of a session, its files, exec and terminals are `403` whatever its grants; a narrowed token's agent session list and session watch return only its own session, and another session of its agent is `404` to read and `403` to send to; a mint with `files:read`, `files:write` or `terminal` and a `session` is `400`, and so is an unknown grant name, with `details.field` `grants`; a token reads its session's config, the agent's part included, and writes the session's own, and is `403` on secrets, the agent's config routes, its commits, the files of its directory, its inbox and the raw events; any token reads the model catalog of each agent it covers and is `403` on the project's model catalog, session list and watch, usage and model providers; a `sessions:manage` token deletes a session it covers and a `sessions:send` token is `403` there.
- **The local server.** A request without a credential is `401`, from loopback too; a request to an inbox address needs none, and the local model endpoint keeps its own check.
- **The deployment credential.** The api caches no plugin answer: a credential the plugin stops accepting is `401` on the next request; a plugin error refuses the request with `503` and nothing is written. The default plugin compares the secret in constant time; it accepts the deployment secret and refuses every other credential with `401`; `paddock-api` refuses to start without `keys.deployment_secret` or with one shorter than 32 characters (371 §7).
- **Root daemon.** A `pkill` run as `user` leaves the daemon and the supervisor running; a `paddockd` binary changed by root is reinstalled at the next wake.
- **`env`.** Every secret's variable, plain or host-bound, is present with value `null`; the model credential variables are absent; every other variable is shown.
- **Inbox requests.** No event of the log, no answer of the API and no message holds a header or a body of a request to an entry; the event's record in the sandbox holds both.

---

## Appendix A. What the other documents leave to this one

| Left to 265                                                               | By                       | Where in this document |
| ------------------------------------------------------------------------- | ------------------------ | ---------------------- |
| How secrets reach the harness                                             | 261 §7.2, §12            | §4                     |
| Which values of a harness's environment a client may see                  | 261 §6.2; 264 §1.2, §3.3 | §4.6                   |
| Which values an error's text hides                                        | 261 §9.5.13; 262 §6.3    | §4.8                   |
| How a secret's value is stored and reaches the harness; the secret routes | 264 §3.1                 | §4.1, §4.2             |
| The client token's format and signing                                     | 264 §3.9                 | §5.2, §5.3, §5.7       |
| How the runtime's route to `paddockd sandbox` is authenticated            | 264 §7.3                 | §5.5                   |
