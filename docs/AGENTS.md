# docs/ — The Documentation Site

paddock's user-facing documentation at docs.paddockai.dev: a [Mintlify](https://mintlify.com) site of MDX pages configured by [docs.json](docs.json), deployed by Mintlify. The specs under [design/spec/](../design/spec/) are the contract; these pages explain the built product to developers and must never contradict them. Repository-wide rules stay in [the root instructions](../AGENTS.md).

## Where to Look

| Need | Start here |
|---|---|
| Navigation, tabs, theme, and the API reference's endpoints | [docs.json](docs.json) |
| The Documentation tab: get started, build an agent, build an app, harnesses and models, sandbox, run Paddock, patterns, reference | [index.mdx](index.mdx), [quickstart.mdx](quickstart.mdx), [concepts.mdx](concepts.mdx), [react-quickstart.mdx](react-quickstart.mdx), [guides/](guides/), [patterns/](patterns/), [harnesses/](harnesses/), [platform/](platform/) |
| The Frontend SDK tab: the client and the React hooks | [frontend-sdk/](frontend-sdk/) |
| The Server SDK tab, by API area | [server-sdk/](server-sdk/) |
| The API reference: its introduction and the page on inbox addresses, which are not part of the API | [api-reference/](api-reference/) |
| The checks of every code sample | [test/](test/) |

## Rules

- **Docs match the designs and the code.** Every statement matches the owning design and the code, and nothing a design's Status names as not built is documented as available. The root rule that a user-facing change updates these pages in the same change applies.
- **One source for the API.** `api-reference/openapi.json` is generated: `scripts/gen.sh` bundles the generated `api/openapi/paddock.v1.yaml` into it, and `scripts/gen.sh --check` fails on drift. Never edit it; change `api/` and run the generator. An operation shows in the reference only when `docs.json` lists it as `"METHOD /path"`; list a new public operation there. Every summary and description in `api/` shows on the site, so it reads as user documentation: no design references such as `264 §3.2` and no internals; `go test ./docs/...` fails on a design reference in the generated copy.
- **Samples are real.** Every code sample uses the SDKs' exact names, signatures, and fields, and the checks under [test/](test/) type-check it: TypeScript and TSX against the built declarations of the JavaScript packages, Go against the SDK's sources.
- **Handwritten SDK pages.** The pages under `frontend-sdk/` and `server-sdk/` are written by hand, never generated from Go doc, TypeDoc, or docstrings.
- **Mintlify config.** Keep `docs.json` to the schema at `https://mintlify.com/docs.json` (`mint validate` rejects unknown keys); a new page goes into `navigation` or it is hidden. The theme is Mintlify's default; its colors, logo (`logo/`), and favicon are the website's. Files that are not pages are listed in `.mintignore`.

## Writing

- **One owner for each fact.** A guide says what to do and why; the reference page of a field, command, hook, limit or call owns its details, and other pages link there.
- **The reader has never seen Paddock.** Define a term at first use and keep to it. Lead with the task and a working sample, then what the reader needs to know; edge cases come last. Short sentences, at most four in a paragraph.
- **Nothing but the present.** No history, no design reasoning, no names of internal components unless the reader operates them.
- **Claude Code, Codex and Pi lead.** Paddock Harness is experimental: it has its own page and its place in reference tables, not in introductions.

## Code Samples

- **Complete files.** Every sample is a complete file a reader can copy and run: its header (`package main` in Go, the imports in TypeScript), every import, the client it constructs, and an entry point (`func main` in Go; top-level code in TypeScript). A name the reader supplies, such as the function that fetches a token from their backend, is declared with `declare function`. It never relies on a name declared elsewhere. The checks enforce this on every page.
- **Language tabs.** A server-side sample is one `<CodeGroup>` with TypeScript and Go tabs, in that order, fenced as `ts TypeScript` and `go Go`. A sample of what only the TypeScript SDK has, such as the handle tree, session views and watches, is one `ts` block. Text that differs by language goes in `<Tabs>` with the same two titles. Frontend samples are `ts` on `@paddockai/client`, or `tsx` on `@paddockai/react` for a React component, and a client page may show the backend route that mints its tokens as `ts` on `@paddockai/server`.
- **Functions of an agent.** A sample of an inbox function is one block titled with its path, `ts inbox/<name>.ts`, without type annotations, as an agent writes it: paddock runs functions without checking their types. The checks read its default export as a `Handler` of `@paddockai/primitives/sources`. Where [design/spec/351](../design/spec/351-agent-directory.md) section 5 has the same function, the sample is its code word for word.
- **No comments.** Samples carry no comments; what a reader needs goes in the text around them.
- **Placeholders.** Samples use made-up IDs, tokens, and repositories (`acme/web`, `agt_01h455vb4pex5vsknk084sn02q`), never real ones or credentials.

## Page Templates

- **Server SDK page** (`server-sdk/<area>/<page>.mdx`): one or two sentences on what the operation is for; `## Example` with the TypeScript and Go tabs; `## Parameters` and `## Result`, tables of what goes in and what comes back, per language in `<Tabs>` where the spelling differs; `## API reference`, links to the matching endpoints (`/api-reference/<operation-id>` in kebab case, as the sidebar shows them).
- **Unwritten sections** carry a `{/* Writer: ... */}` note saying what goes there; a finished page has none.

## Running

Requires Node.js 22 or later, pnpm, and Go. `make docs-check` from the repository root runs every check of the site: `mint validate` (schema, OpenAPI, and a strict build), `mint broken-links --check-anchors` (every internal link and anchor), and the type checks of the Go and TypeScript samples against the SDKs (`go test ./docs/...`, which also builds the CLI and checks every command row of `platform/cli.mdx` against that command's `--help`, and the paths for a reverse proxy in `platform/server-configuration.mdx` against the routes of the services; and `node docs/test/check-ts.mjs` after `pnpm build` in `sdk/js`). The Makefile pins the Mintlify CLI's version in `MINT`; use the same one to preview from this directory:

```sh
pnpm dlx mint@4.3.69 dev   # http://localhost:3000, reloads on every save
```
