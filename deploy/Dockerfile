# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/ ./cmd/paddock ./cmd/paddock-api ./cmd/paddock-gateway ./cmd/paddock-runtime ./cmd/paddockd

FROM alpine:3.23.8
RUN apk add --no-cache git && adduser -D -H -u 10001 paddock
COPY --from=build /out/ /usr/local/bin/
USER paddock
