# A project Dockerfile for `build:` (examples/projects/build.yaml): the machine builds it on top
# of its own base image (Debian with git, bash and CA certificates), passed as PITLANE_BASE, so
# the build never pulls a base from a registry. Put it in your repository, e.g. as ci/Dockerfile.
ARG PITLANE_BASE=pitlane-base
FROM ${PITLANE_BASE}
RUN apt-get update \
 && apt-get install -y --no-install-recommends make python3 python3-pip python3-venv \
 && rm -rf /var/lib/apt/lists/*
