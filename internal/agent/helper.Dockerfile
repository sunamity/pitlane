# The helper and base image of a development build of the agent (version "dev"): the same
# packages as the release's pitlane-base (the repository's Dockerfile), with the agent's own
# binary as /usr/local/bin/pitlane. Releases load pitlane-base from the server instead.
FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends bash ca-certificates curl git procps tini \
 && rm -rf /var/lib/apt/lists/* \
 && git config --system safe.directory '*'
COPY pitlane /usr/local/bin/pitlane
ENV TINI_SUBREAPER=1
WORKDIR /workspace
ENTRYPOINT ["tini", "--"]
CMD ["bash"]
