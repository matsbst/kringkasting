# Build stage: runs natively on the build machine and cross-compiles, so
# multi-arch images need no emulation. Tailwind's standalone CLI builds the
# stylesheet; no Node needed.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
# libstdc++/libgcc: runtime for the Tailwind CLI (musl build)
RUN apk add --no-cache curl libstdc++ libgcc
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN ./tools/build-css.sh \
  && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
     go build -trimpath -ldflags="-s -w" -o /out/kringkasting ./cmd/kringkasting

# Runtime: small Alpine base. curl stays because existing compose.yaml
# files run `curl` as their healthcheck; sqlite is for backups
# (`sqlite3 … ".backup …"`); su-exec drops root after fixing data ownership.
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache ca-certificates curl sqlite su-exec tzdata \
  # same user and ids as the previous cloudron/base image, so existing
  # data volumes stay readable
  && addgroup -g 1000 cloudron \
  && adduser -D -H -u 1000 -G cloudron cloudron \
  && mkdir -p /app/code /app/data

ARG GIT_REVISION=dev
ENV APP_BUILD_ID=${GIT_REVISION}
# soft memory ceiling: the garbage collector works harder near it instead
# of growing the process (Cloudron's limit is 384 MiB); override if needed
ENV GOMEMLIMIT=256MiB

COPY --from=build /out/kringkasting /app/code/kringkasting
COPY start.sh /app/code/start.sh

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/app/code/kringkasting", "healthcheck"]

EXPOSE 8000
CMD ["/app/code/start.sh"]
