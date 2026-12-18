ARG GO_IMAGE=golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
FROM ${GO_IMAGE} AS source
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal

FROM source AS jupiter-build
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -o /out/jupiter-adapter ./cmd/jupiter-adapter

FROM scratch AS jupiter-adapter
COPY --from=jupiter-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=jupiter-build /out/jupiter-adapter /jupiter-adapter
USER 65532:65532
ENTRYPOINT ["/jupiter-adapter"]

FROM source AS jupiter-autotrade-build
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -o /out/jupiter-autotrade ./cmd/jupiter-autotrade

FROM scratch AS jupiter-autotrade
COPY --from=jupiter-autotrade-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=jupiter-autotrade-build /out/jupiter-autotrade /jupiter-autotrade
USER 65532:65532
ENTRYPOINT ["/jupiter-autotrade"]

FROM source AS jupiter-reservation-bridge-build
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -o /out/jupiter-reservation-bridge ./cmd/jupiter-reservation-bridge

FROM scratch AS jupiter-reservation-bridge
COPY --from=jupiter-reservation-bridge-build /out/jupiter-reservation-bridge /jupiter-reservation-bridge
USER 65532:65532
ENTRYPOINT ["/jupiter-reservation-bridge"]

FROM source AS build
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -o /out/venue-quotes ./cmd/venue-quotes

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/venue-quotes /venue-quotes
USER 65532:65532
ENTRYPOINT ["/venue-quotes"]
