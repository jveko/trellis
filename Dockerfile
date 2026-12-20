# syntax=docker/dockerfile:1.10

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build

# BuildKit populates TARGETOS/TARGETARCH for the target platform. TARGETOS
# falls back to linux when the builder does not set it.
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

WORKDIR /src

# Download modules in a separate layer so source edits reuse the dependency cache.
COPY go.mod go.sum ./
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    go mod download

COPY . .

# Build only the server binary. CGO is disabled so the result is a static ELF
# suitable for the distroless nonroot base image. cmd/trellis/default.pgo is
# picked up automatically by the Go toolchain when present.
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    --mount=type=cache,id=gocache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH}" \
    go build \
      -trimpath \
      -buildvcs=false \
      -tags netgo,osusergo \
      -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
      -o /out/trellis ./cmd/trellis \
    && mkdir -p /out/data \
    && chown 65532:65532 /out/data \
    && go version -m /out/trellis >&2

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

LABEL org.opencontainers.image.title="trellis" \
      org.opencontainers.image.description="Trellis search aggregation server" \
      org.opencontainers.image.source="https://github.com/jveko/trellis" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.created="${BUILD_DATE}"

COPY --from=build --chown=65532:65532 /out/trellis /usr/local/bin/trellis
COPY --from=build --chown=65532:65532 /out/data /data

ENV TRELLIS_DB_PATH=/data/trellis.db \
    TRELLIS_ADDR=:8080

EXPOSE 8080
VOLUME ["/data"]

USER nonroot:nonroot
STOPSIGNAL SIGTERM

HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/trellis", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/trellis"]
CMD ["serve"]
