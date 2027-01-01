# Contributing to Paddock

Thanks for your interest in Paddock. Bug reports, fixes, docs improvements, and new features are all welcome.

## Before you start

- **First contribution?** Pick an issue labeled [good first issue](https://github.com/wenfengwang/paddock/issues?q=is%3Aissue%20is%3Aopen%20label%3A%22good%20first%20issue%22): each one is small and says where the cause is. Comment on it that you are taking it.
- **Bugs.** Open an issue with the bug report template. Include the versions (`paddock --version`, SDK versions), the harness, and the smallest steps that reproduce it.
- **Features and larger changes.** Open an issue first to agree on the approach. Behavior is owned by the specs in [design/spec/](design/spec/); a change in behavior updates its design and the docs in [docs/](docs/) in the same pull request.
- **Security issues.** Do not open a public issue; follow [SECURITY.md](SECURITY.md).

## Development

Read [AGENTS.md](AGENTS.md) for the repository's rules and layout, and the `AGENTS.md` nearest to every directory you touch. In short:

| Area | Check |
|---|---|
| Go (root, `agentsdk/`, `sdk/go/paddock/`) | `gofmt -l .`, `go vet ./...`, `make test` |
| JavaScript (`sdk/js/`) | `pnpm install`, `pnpm -r build`, `pnpm -r test`, `pnpm -r lint`, `pnpm format:check` |
| Generated code (`api/`) | `make gen` after changing the wire contracts; `make gen-check` must pass |
| License headers | `make spdx` to add them, `make spdx-check` to verify |

New behavior ships with tests, and a bug fix ships with a regression test. Tests never call a model API.

## Pull requests

- Keep each pull request to one coherent change, and keep the tree building at every commit.
- Write commit messages as [Conventional Commits](https://www.conventionalcommits.org): `type(scope): message`, with types such as `feat`, `fix`, `refactor`, `docs`, `test`, `ci`, and `chore`.
- Everything in the repository is written in English.
- CI must pass before review.

## Licensing of contributions

Paddock is licensed in two parts (see [LICENSE](LICENSE)): `sdk/`, `agentsdk/`, `harness/`, `examples/`, and the core contract in `api/proto/paddock/` under Apache-2.0, and everything else under AGPL-3.0. Every source file carries an `SPDX-License-Identifier` header that matches its directory; CI checks it.

Before we can merge your first pull request, you must sign the [Contributor License Agreement](CLA.md). The CLA check on the pull request tells you how: comment

> I have read the CLA Document and I hereby sign the CLA

once, and it covers all your later contributions. If you contribute on behalf of an employer, the employer also accepts the entity agreement in [CLA.md](CLA.md).

## Code of conduct

Everyone taking part in the project follows the [Code of Conduct](CODE_OF_CONDUCT.md).
