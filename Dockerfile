# valkey-pg image: the CLI (add, status, remove, fit) and the proxy (serve).
# Build natively on each platform: cgo compiles libpg_query, and the glibc of
# the bookworm build stage matches the distroless debian12 runtime.

FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/valkey-pg ./cmd/valkey-pg

FROM gcr.io/distroless/cc-debian12:nonroot@sha256:9dac0a79194e45a7da0158a9c6da57b217585af0786db3845d1f0ec1a0dd182f
LABEL org.opencontainers.image.source="https://github.com/meet-bhagdev/valkey-pg" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="valkey-pg: a Postgres wire-protocol proxy that answers repeated SELECTs from Valkey, plus the CLI that adds it to a PostgreSQL primary on AWS"
COPY --from=build /out/valkey-pg /usr/local/bin/valkey-pg
# Without HOME the AWS SDK doesn't find ~/.aws. With it, a read-only mount
# at /home/nonroot/.aws gives the CLI the operator's profiles.
ENV HOME=/home/nonroot
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/valkey-pg"]
