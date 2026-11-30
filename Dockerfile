# syntax=docker/dockerfile:1

# Vyom container image: a static, cgo-free binary on distroless, running as
# a non-root user. Multi-arch builds cross-compile on the build machine, so
# no CPU emulation is needed:
#   docker buildx build --platform linux/amd64,linux/arm64 -t vyom .
#
# Base images are pinned by digest; bump them deliberately.

FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
ARG TARGETOS
ARG TARGETARCH
# Stamped into `vyom version`; the release workflow sets them.
ARG VERSION=""
ARG COMMIT=""
ARG DATE=""
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -tags nodynamic -trimpath \
      -ldflags "-s -w \
        -X github.com/kaushalacts/vyom/internal/version.Version=${VERSION} \
        -X github.com/kaushalacts/vyom/internal/version.Commit=${COMMIT} \
        -X github.com/kaushalacts/vyom/internal/version.Date=${DATE}" \
      -o /out/vyom ./cmd/vyom \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
LABEL org.opencontainers.image.title="Vyom" \
      org.opencontainers.image.description="CDN media observability and optimization" \
      org.opencontainers.image.source="https://github.com/kaushalacts/Vyom" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /out/vyom /vyom
COPY LICENSE /LICENSE
COPY --from=build --chown=65532:65532 /out/data /data
WORKDIR /data
# The database lives on the /data volume. The server must listen on all
# interfaces inside a container, so server.auth stays "token" (Vyom refuses
# "none" on a non-loopback address).
ENV VYOM_DB_PATH=/data/vyom.db \
    VYOM_SERVER_HOST=0.0.0.0 \
    VYOM_SERVER_PORT=8080
VOLUME ["/data"]
EXPOSE 8080
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["/vyom", "healthcheck"]
ENTRYPOINT ["/vyom"]
CMD ["serve"]
