# The fixture's project image, built by the machine from this directory. The recommended pattern:
# the machine passes its own base image (pitlane-base: Debian, bash, git) as PITLANE_BASE, so the
# build never pulls a base from a registry.
ARG PITLANE_BASE=pitlane-base
FROM ${PITLANE_BASE}
COPY image-note.txt /etc/e2e-image-note
