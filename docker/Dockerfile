# syntax=docker/dockerfile:1

# ── Build stage ───────────────────────────────────────────────────────────────
# Runs on the build host and cross-compiles, so no emulation is needed.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG APP_VERSION=dev
ARG TARGETOS
ARG TARGETARCH

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -ldflags="-s -w -X main.version=${APP_VERSION}" \
    -o /manager ./cmd

# ── Final stage ───────────────────────────────────────────────────────────────
FROM alpine:3.25

ARG APP_VERSION=dev

LABEL org.opencontainers.image.title="longhorn-shepherd" \
      org.opencontainers.image.description="Kubernetes operator that keeps Longhorn replicas evenly spread across nodes" \
      org.opencontainers.image.vendor="steled" \
      org.opencontainers.image.source="https://github.com/steled/longhorn-shepherd" \
      org.opencontainers.image.version="${APP_VERSION}"

COPY --from=builder /manager /manager

USER 65532:65532

ENTRYPOINT ["/manager"]
