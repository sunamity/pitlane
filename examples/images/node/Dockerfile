# syntax=docker/dockerfile:1
#
# A project image is any image with a POSIX shell: start FROM whatever your tests need and add the
# tools they call. Pitlane mounts the checked-out commit at /workspace and runs the project's setup
# and command with `sh`; nothing Pitlane-specific has to be installed.
#
#   docker build -t ghcr.io/example/web-app-test:2026-12 examples/images/node
#   docker push ghcr.io/example/web-app-test:2026-12      # machines pull it once and cache it
#
# For a multi-arch image (Apple silicon and x86 machines):
#   docker buildx build --platform linux/amd64,linux/arm64 -t <image> --push examples/images/node

ARG NODE_IMAGE=node:lts-bookworm-slim
FROM ${NODE_IMAGE}

# git: many test tools shell out to it; the job workspace is a real git checkout.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git \
 && rm -rf /var/lib/apt/lists/* \
 && git config --system safe.directory '*'

WORKDIR /workspace
