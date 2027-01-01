# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
      -o /out/ ./cmd/paddock ./cmd/paddockd

FROM node:24.22.3-trixie-slim AS node

FROM debian:trixie-20261104-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends bubblewrap ca-certificates curl git procps socat tini \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 10001 --user-group --create-home --home-dir /home/paddock --shell /bin/sh paddock \
 && install -d -o paddock -g paddock -m 0700 /var/lib/paddock \
 && ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
COPY --from=build /out/ /usr/local/bin/
COPY internal/modelcatalog/paddock-models.yaml /opt/paddock/
COPY deploy/paddock/entrypoint.sh /usr/local/bin/paddock-entrypoint
VOLUME /var/lib/paddock
EXPOSE 8080 9443
USER paddock
WORKDIR /home/paddock
ENTRYPOINT ["tini", "--", "paddock-entrypoint"]
