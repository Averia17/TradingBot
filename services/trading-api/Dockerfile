ARG GO_IMAGE=golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
FROM ${GO_IMAGE} AS source
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal

FROM source AS api-build
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -o /out/trading-api ./cmd/trading-api

FROM source AS tools-build
RUN --mount=type=cache,target=/root/.cache/go-build \
    mkdir /out && go build -mod=readonly -trimpath -o /out/ \
    ./cmd/trading-api ./cmd/accounts ./cmd/paper ./cmd/paper-check ./cmd/paper-memory ./cmd/paper-nav ./cmd/paper-quote-pin \
    ./cmd/paper-thesis-outcome ./cmd/paper-shadow-outcome ./cmd/research-replay-export \
    ./cmd/research-budget ./cmd/research-usage-export ./cmd/research-schedule-coverage

FROM busybox:latest@sha256:a46257e06c82ad85242d0d38077d0a52d9896389ca60a1a59d3463db586e5fa4 AS runtime
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/trading-api"]

FROM runtime AS trading-api-prod
COPY --from=api-build /out/trading-api /usr/local/bin/trading-api

FROM runtime
COPY --from=tools-build /out/ /usr/local/bin/
