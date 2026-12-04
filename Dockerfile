# syntax=docker/dockerfile:1
#
# pitlane-base: a minimal Debian with git, a POSIX shell, CA certificates and the linux `pitlane`
# binary at /usr/local/bin/pitlane. Each release ships it as a docker-save tar per platform
# (pitlane-base-linux-{amd64,arm64}.tar), which machines load from their server; no registry is
# needed (it is also pushed to GHCR for anyone who wants it).
#
# It is three things at once:
#   - the helper image: the machine agent runs short-lived `pitlane helper haves|checkout|chown`
#     containers from it to fill the per-project git mirror and the job workspace volumes, and
#     probes services' tcp and http readiness from it with bash, timeout and curl;
#   - the base of project images built from the repository (ARG PITLANE_BASE / FROM ${PITLANE_BASE});
#   - a ready-made project image for scripts that need nothing beyond bash, git and curl.
#
# Any image with a POSIX shell can be a project image (`FROM node`, `FROM python`, your own…);
# see examples/images/. Project images do not need the pitlane binary.
#
#   docker build -t pitlane-base:dev --build-arg VERSION=dev .

# The builder always runs on the build machine's own platform and cross-compiles, so a multi-arch
# build never runs the Go toolchain under QEMU. The final stage only installs Debian packages.
FROM --platform=$BUILDPLATFORM golang:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# -X for a symbol that does not exist is a no-op; the version lives in internal/cli.Version.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION -X github.com/sunamity/pitlane/internal/cli.Version=$VERSION" -o /out/pitlane ./cmd/pitlane

FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends bash ca-certificates curl git procps tini \
 && rm -rf /var/lib/apt/lists/* \
 && git config --system safe.directory '*'
COPY --from=builder /out/pitlane /usr/local/bin/pitlane
LABEL org.opencontainers.image.source="https://github.com/sunamity/pitlane" \
      org.opencontainers.image.description="Pitlane helper and base project image"
# Job containers also get the runtime's own init (--init); as a subreaper tini stays quiet there.
ENV TINI_SUBREAPER=1
WORKDIR /workspace
ENTRYPOINT ["tini", "--"]
CMD ["bash"]
