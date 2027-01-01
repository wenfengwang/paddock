.PHONY: gen gen-check spdx spdx-check test docs-check test-integration test-sdk-integration test-server-smoke e2e e2e-local e2e-matrix cli-release

gen:
	scripts/gen.sh

gen-check:
	scripts/gen.sh --check

spdx:
	go run ./scripts/spdx

spdx-check:
	go run ./scripts/spdx -check

test:
	go test ./...
	go -C agentsdk test ./...
	go -C harness test ./...
	go -C sdk/go/paddock test ./...

MINT := pnpm dlx mint@4.3.69

docs-check:
	cd docs && $(MINT) validate
	cd docs && $(MINT) broken-links --check-anchors
	go test ./docs/...
	cd sdk/js && pnpm install --frozen-lockfile --silent && pnpm build
	node docs/test/check-ts.mjs

test-integration:
	go test -tags integration -count=1 ./...

test-sdk-integration:
	scripts/sdk-integration.sh go cli

test-server-smoke:
	scripts/server-smoke.sh

e2e:
	go test -tags e2e -count=1 -v -timeout 45m ./e2e/

e2e-local:
	scripts/e2e-local.sh

e2e-matrix:
	scripts/e2e-matrix.sh

cli-release:
	scripts/build-cli-release.sh $(if $(CLI_VERSION),--version $(CLI_VERSION))
